package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/go-zeromq/zmq4"
)

var (
	// ErrWorkerTimeout menandakan permintaan melebihi batas waktu respon worker/broker.
	ErrWorkerTimeout = errors.New("timeout waiting for worker response")
	// ErrWorkerUnavailable menandakan broker atau worker tidak dapat dijangkau.
	ErrWorkerUnavailable = errors.New("worker broker unavailable")
	// ErrPoolClosed menandakan ZMQ pool sudah ditutup saat shutdown.
	ErrPoolClosed = errors.New("zmq pool closed")
)

// WorkerClient mendefinisikan kontrak komunikasi dari HTTP handler ke Worker Pool.
type WorkerClient interface {
	Call(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error)
	Close() error
}

type pooledConn struct {
	sock   zmq4.Socket
	cancel context.CancelFunc
}

func (c *pooledConn) close() {
	if c == nil {
		return
	}
	if c.cancel != nil {
		c.cancel()
	}
	if c.sock != nil {
		_ = c.sock.Close()
	}
}

// ZMQPool mengelola pool koneksi ZeroMQ REQ ke broker.py secara concurrent-safe.
// Menggunakan lazy dialing + Lazy Pirate recovery agar socket rusak/timeout otomatis diganti.
type ZMQPool struct {
	brokerAddr     string
	poolSize       int
	requestTimeout time.Duration
	logger         *slog.Logger

	slots chan *pooledConn

	mu     sync.RWMutex
	closed bool
}

// NewZMQPool membuat pool koneksi ZeroMQ dengan kapasitas slot tetap (backpressure).
func NewZMQPool(brokerAddr string, poolSize int, requestTimeout time.Duration, logger *slog.Logger) *ZMQPool {
	if poolSize <= 0 {
		poolSize = 8
	}
	if requestTimeout <= 0 {
		requestTimeout = 10 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}

	slots := make(chan *pooledConn, poolSize)
	for i := 0; i < poolSize; i++ {
		// Pre-fill nil agar koneksi di-dial secara lazy saat pertama kali dibutuhkan
		slots <- nil
	}

	return &ZMQPool{
		brokerAddr:     brokerAddr,
		poolSize:       poolSize,
		requestTimeout: requestTimeout,
		logger:         logger,
		slots:          slots,
	}
}

func (p *ZMQPool) dial() (*pooledConn, error) {
	sockCtx, cancel := context.WithCancel(context.Background())
	sock := zmq4.NewReq(
		sockCtx,
		zmq4.WithDialerTimeout(2*time.Second),
		zmq4.WithDialerRetry(150*time.Millisecond),
		zmq4.WithDialerMaxRetries(2),
		zmq4.WithTimeout(p.requestTimeout),
	)
	if err := sock.Dial(p.brokerAddr); err != nil {
		cancel()
		_ = sock.Close()
		return nil, fmt.Errorf("%w: %v", ErrWorkerUnavailable, err)
	}
	return &pooledConn{sock: sock, cancel: cancel}, nil
}

// Call mengirimkan header JSON + frame gambar biner secara multipart ke broker.py dan menunggu balasan JSON.
func (p *ZMQPool) Call(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return nil, ErrPoolClosed
	}
	p.mu.RUnlock()

	headerBytes, err := json.Marshal(header)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request header: %w", err)
	}

	frames := make([][]byte, 0, 1+len(imageFrames))
	frames = append(frames, headerBytes)
	frames = append(frames, imageFrames...)
	msg := zmq4.NewMsgFrom(frames...)

	reqCtx, cancel := context.WithTimeout(ctx, p.requestTimeout)
	defer cancel()

	// 1. Ambil 1 slot koneksi dari pool (berfungsi juga sebagai concurrency limiter)
	var conn *pooledConn
	select {
	case c, ok := <-p.slots:
		if !ok {
			return nil, ErrPoolClosed
		}
		conn = c
	case <-reqCtx.Done():
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, ErrWorkerTimeout
		}
		return nil, reqCtx.Err()
	}

	healthy := false
	defer func() {
		if !healthy && conn != nil {
			conn.close()
			conn = nil
		}
		p.mu.RLock()
		isClosed := p.closed
		if !isClosed {
			p.slots <- conn
		} else if conn != nil {
			conn.close()
		}
		p.mu.RUnlock()
	}()

	// 2. Lazy Dial jika slot kosong; jika socket lama putus saat Send, retry dial 1x secara transparan
	reused := conn != nil
	if conn == nil {
		conn, err = p.dial()
		if err != nil {
			return nil, err
		}
	}

	if err := conn.sock.Send(msg); err != nil {
		conn.close()
		conn = nil
		if !reused {
			return nil, fmt.Errorf("%w: send failed: %v", ErrWorkerUnavailable, err)
		}
		// Koneksi idle mungkin terputus karena broker restart; coba dial ulang sekali
		p.logger.Warn("stale ZMQ socket detected on send, reconnecting", "broker", p.brokerAddr, "error", err)
		conn, err = p.dial()
		if err != nil {
			return nil, err
		}
		if err := conn.sock.Send(msg); err != nil {
			return nil, fmt.Errorf("%w: retry send failed: %v", ErrWorkerUnavailable, err)
		}
	}

	// 3. Tunggu balasan dengan guard timeout agar goroutine tidak pernah leak saat Recv blocking
	type recvResult struct {
		msg zmq4.Msg
		err error
	}
	resCh := make(chan recvResult, 1)
	go func(s zmq4.Socket) {
		m, e := s.Recv()
		resCh <- recvResult{msg: m, err: e}
	}(conn.sock)

	var reply zmq4.Msg
	select {
	case r := <-resCh:
		if r.err != nil {
			return nil, fmt.Errorf("%w: recv failed: %v", ErrWorkerUnavailable, r.err)
		}
		reply = r.msg
	case <-reqCtx.Done():
		// Lazy Pirate: tutup socket segera agar TCP Read di goroutine Recv langsung terbuka & keluar
		conn.close()
		conn = nil
		<-resCh
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, ErrWorkerTimeout
		}
		return nil, reqCtx.Err()
	}

	if len(reply.Frames) == 0 {
		return nil, fmt.Errorf("%w: empty response from worker", ErrWorkerUnavailable)
	}

	var parsed map[string]any
	if err := json.Unmarshal(reply.Bytes(), &parsed); err != nil {
		return nil, fmt.Errorf("invalid JSON response from worker: %w", err)
	}

	healthy = true
	return parsed, nil
}

// Close menutup seluruh socket aktif dalam pool saat graceful shutdown.
func (p *ZMQPool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	for i := 0; i < p.poolSize; i++ {
		select {
		case conn := <-p.slots:
			if conn != nil {
				conn.close()
			}
		default:
			// Slot sedang dipakai request in-flight; akan ditutup oleh defer Call()
		}
	}
	return nil
}
