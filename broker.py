# -*- coding: utf-8 -*-
"""broker.py: Lightweight ZeroMQ Load-Balancing Broker (ROUTER <-> DEALER) untuk multi-worker."""

import signal
import logging
import argparse
import zmq

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [%(levelname)s] [%(name)s] %(message)s",
)
logger = logging.getLogger("ZMQBroker")


class WorkerBroker:
    """
    Broker penyeimbang beban (Load Balancer) antara Controller (Frontend) dan banyak Worker (Backend).
    """

    def __init__(
        self,
        frontend_addr: str = "tcp://0.0.0.0:5556",
        backend_addr: str = "tcp://0.0.0.0:5557",
    ):
        self.frontend_addr = frontend_addr
        self.backend_addr = backend_addr
        self.running = False

        self.context = zmq.Context()
        self.frontend = self.context.socket(zmq.ROUTER)
        self.backend = self.context.socket(zmq.DEALER)

        self.frontend.bind(self.frontend_addr)
        self.backend.bind(self.backend_addr)

        logger.info(f"Frontend (Controller -> Broker) aktif di : {self.frontend_addr}")
        logger.info(f"Backend  (Broker -> Workers)    aktif di : {self.backend_addr}")

        signal.signal(signal.SIGINT, self._handle_signal)
        signal.signal(signal.SIGTERM, self._handle_signal)

    def _handle_signal(self, signum, frame):
        logger.info("Menerima sinyal stop. Menghentikan Broker...")
        self.running = False

    def start(self):
        self.running = True
        poller = zmq.Poller()
        poller.register(self.frontend, zmq.POLLIN)
        poller.register(self.backend, zmq.POLLIN)

        logger.info("ZMQ Broker berjalan dan siap mendistribusikan beban ke Worker Pool.")

        try:
            while self.running:
                try:
                    events = dict(poller.poll(timeout=500))
                except zmq.ZMQError as e:
                    if not self.running:
                        break
                    logger.error(f"Error polling ZMQ: {e}")
                    continue

                if self.frontend in events:
                    frames = self.frontend.recv_multipart()
                    self.backend.send_multipart(frames)

                if self.backend in events:
                    frames = self.backend.recv_multipart()
                    self.frontend.send_multipart(frames)
        finally:
            self._cleanup()

    def _cleanup(self):
        logger.info("Membersihkan socket Broker...")
        try:
            self.frontend.close(linger=0)
            self.backend.close(linger=0)
            self.context.term()
        except Exception as e:
            logger.warning(f"Error saat cleanup Broker: {e}")
        logger.info("ZMQ Broker telah berhenti.")


def main():
    parser = argparse.ArgumentParser(description="ZeroMQ Load-Balancing Broker untuk Worker Pool")
    parser.add_argument(
        "--frontend",
        type=str,
        default="tcp://0.0.0.0:5556",
        help="Alamat socket untuk Controller (default: tcp://0.0.0.0:5556)",
    )
    parser.add_argument(
        "--backend",
        type=str,
        default="tcp://0.0.0.0:5557",
        help="Alamat socket untuk Worker Pool (default: tcp://0.0.0.0:5557)",
    )
    args = parser.parse_args()

    broker = WorkerBroker(frontend_addr=args.frontend, backend_addr=args.backend)
    broker.start()


if __name__ == "__main__":
    main()
