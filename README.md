# Face Recognition Attendance Engine — Polyglot Microservice Architecture

![Go](https://img.shields.io/badge/Go-1.22%2B_(net%2Fhttp)-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.10%2B-3776AB?logo=python&logoColor=white)
![ONNX Runtime](https://img.shields.io/badge/ONNX_Runtime-CPU_Optimized-005CED?logo=onnx&logoColor=white)
![ZeroMQ](https://img.shields.io/badge/IPC-ZeroMQ_(ROUTER%2FDEALER)-DF0000?logo=zeromq&logoColor=white)
![SQLite WAL](https://img.shields.io/badge/Database-SQLite_WAL_Mode-003B57?logo=sqlite&logoColor=white)
![InsightFace](https://img.shields.io/badge/Models-SCRFD_500M_%2B_ArcFace_MBF-2EA44F)

A lightweight, **polyglot decoupled microservices Face Recognition AI Engine** built for mobile/edge attendance systems running on **resource-constrained CPU-only environments**—without requiring GPUs or external message brokers (such as Redis or RabbitMQ).

The system combines a **Go Edge REST API Gateway** (`8.25 MB` idle RAM, single compiled binary) with a **Python + ONNX Runtime AI Backend** linked via **ZeroMQ binary IPC**. By isolating the **API Controller**, **Load-Balancing Broker**, **Stateless Business Workers**, **SQLite WAL Persistence**, and **Singleton Inference Daemon**, neural network weights are loaded into memory **only once** while supporting concurrent check-ins reliably.

---

## Key Engineering Highlights

* **Ultra-Lightweight Go Edge Gateway (`8.25 MB` Idle RAM):** Built in pure Go (`controller/`) using the standard library `net/http` router (zero web framework bloat) and pure-Go `github.com/go-zeromq/zmq4` (no CGO). Handles edge input validation (5 MB upload cap via `MaxBytesReader`, single-file enforcement, JPEG/PNG/WebP magic-byte verification), `X-Request-ID` tracing propagation, and bounded ZeroMQ connection pooling (`14.18 MB` RSS under concurrent load in an `11 MB` binary).
* **Zero Model Duplication (~16 MB Model Footprint):** Face detection (`SCRFD-500M`) and recognition (`MobileFaceNet @ WebFace600K`) run inside a single *singleton daemon* (`server_face_engine.py`), preventing the multi-fold RAM duplication common in multi-worker Python web servers.
* **Sub-30 ms CPU Inference:** Dynamic `320x320` SCRFD detection + 5-point geometric alignment (`estimateAffinePartial2D` to a $112 \times 112$ canonical template) + 512-d $L_2$-normalized embedding extraction runs at **26.0 ms mean latency** on CPU.
* **High-Throughput ZeroMQ Binary IPC & Lazy Pirate Recovery:** Transfers raw image bytes directly over multipart ZeroMQ frames without Base64 encoding overhead. Both the Go `ZMQPool` and Python `FaceEngineClient` implement **Lazy Pirate** timeout recovery (immediately closing and recreating broken/timed-out sockets with zero goroutine leaks).
* **Horizontal Worker Scaling & SQLite WAL Sync:** Supports spawning multiple parallel `worker.py` processes behind a lightweight `ROUTER` $\leftrightarrow$ `DEALER` proxy (`broker.py`). Backed by **SQLite WAL Mode** and a **Read-Through Vector Cache** validated via `updated_at` timestamps for instant cross-worker consistency without write-lock contention.
* **Two-Layer Biometric Enrollment Safeguards:**
  * **Layer 1 (`ALREADY_ENROLLED`):** Prevents accidental or unauthorized overwrites of existing employee profiles unless an explicit `overwrite=true` flag is provided.
  * **Layer 2 (`DUPLICATE_FACE`):** Performs a **1:N** cross-user similarity check during enrollment to stop the same face from being registered under multiple employee IDs.
  * **Quality & Anti-Spam Gates:** Rejects `NO_FACE`, `MULTIPLE_FACES`, `FACE_TOO_SMALL`, and `LOW_CONFIDENCE` inputs, supports configurable `COOLDOWN` throttling, and records full audit trails in `attendance_logs`.
* **Data-Driven Threshold Calibration (`evaluation_threshold.py`):** Evaluates the full pipeline on the **LFW** benchmark (10-fold CV, EER, FMR/FNMR curves, **2,000,000 extended impostor pairs** down to $\text{FMR} = 10^{-5}$, and **Open-Set 1:N** identification simulations).

---

## System Architecture

```mermaid
flowchart LR
    EXT["📱 Mobile Client /<br/>☕ Java Middleware"]

    CTRL["🚀 Go REST Controller (controller/)<br/>net/http :8080 — 8.25 MB RSS<br/>Edge Validation + ZMQ Pool"]

    subgraph ZMQ_Q["⚖️ Load-Balancing Broker (broker.py)"]
        FE["Frontend<br/>ROUTER :5556"]
        BE["Backend<br/>DEALER :5557"]
        FE <--> BE
    end

    subgraph WORKERS["⚙️ Python Worker Pool (worker.py)"]
        W1["Worker #1<br/>Business Logic & Cache"]
        W2["Worker #2<br/>Business Logic & Cache"]
        WN["Worker #N<br/>..."]
    end

    DB[("💾 SQLite WAL Mode<br/>absen.db (database.py)")]
    INF["🧠 Inference Daemon (server_face_engine.py)<br/>ZeroMQ REP :5555 — Singleton ONNX (FaceEngine.py)"]

    EXT -->|"HTTP Multipart<br/>+ X-Request-ID"| CTRL
    CTRL -->|"ZMQ REQ Pool (Lazy Pirate)<br/>[JSON Header, Raw Image Bytes]"| FE
    BE -->|"Fair-Queue Distribution"| W1 & W2 & WN
    W1 & W2 & WN <-->|"Read/Write Profiles & Audit Logs"| DB
    W1 & W2 & WN <-->|"ZMQ REQ (Lazy Pirate)<br/>Extract 512-d Embedding"| INF
```

### Separation of Concerns

1. **`controller/` (Go Edge REST API Gateway):**
   Public HTTP entry point for Java Middleware or mobile clients. Performs fast edge validation (multipart size limit, image magic-byte inspection, query/form parsing), propagates `X-Request-ID`, maps biometric outcomes to semantic HTTP status codes, and dispatches binary frames into a bounded ZeroMQ connection pool.
2. **`broker.py` (Queue & Load Balancer):**
   Lightweight `ROUTER` $\leftrightarrow$ `DEALER` proxy built on `zmq.Poller` to fair-queue incoming requests across any number of active `worker.py` instances.
3. **`worker.py` (Business Logic & Verification Layer):**
   Executes fast-fail user lookups, two-layer enrollment duplicate checks, **Cosine Similarity** matching (**1:1 `verify`** and optional **1:N `identify`**), anti-spam `COOLDOWN` checks, and audit logging.
4. **`database.py` (Persistence & Read-Through Cache):**
   Manages `face_profiles` and `attendance_logs` tables in SQLite configured with `journal_mode=WAL`, `synchronous=NORMAL`, and `busy_timeout=10000` ms.
5. **`FaceEngine.py` & `server_face_engine.py` (Pure AI Layer):**
   Handles only computer vision tasks: image decoding, SCRFD detection (`det_500m.onnx`), face quality checks (`NO_FACE`, `MULTIPLE_FACES`, `FACE_TOO_SMALL`, `LOW_CONFIDENCE`), 5-point similarity alignment ($112 \times 112$), and 512-d embedding extraction (`w600k_mbf.onnx`). Completely decoupled from HTTP, database, and business rules.

---

## Models & Empirical Benchmarks

### ONNX Model Specifications (CPU Execution Provider)

| Component | Model / Architecture | Input Shape | File Size | Responsibility |
| :--- | :--- | :--- | :---: | :--- |
| **Face Detector** | `det_500m.onnx` (SCRFD-500M-BNKPS) | Dynamic `[1, 3, ?, ?]` (configured `320x320`) | ~2.5 MB | Bounding box + 5 facial landmarks |
| **Face Recognizer** | `w600k_mbf.onnx` (MobileFaceNet @ WebFace600K) | Fixed `[1, 3, 112, 112]` | ~13.6 MB | 512-d $L_2$-normalized feature embedding |

### LFW Benchmark & Threshold Evaluation (`evaluation_threshold.py`)

Evaluated across all **7,701 unique images** from the LFW `pairs.csv` protocol at `input_size=(320, 320)` on CPU:

* **Detection & Latency:**
  * **Detection Pass Rate:** `100.00%` (`0.00%` Failure-to-Acquire)
  * **End-to-End Engine Latency:** Mean **`26.0 ms`** | Median (p50) **`25.5 ms`** | p95 **`27.9 ms`**
* **Official LFW Protocol (6,000 Pairs — 10-Fold Cross-Validation):**
  * **10-Fold CV Accuracy:** **`99.33% ± 0.32%`**
  * **Equal Error Rate (EER):** **`0.77%`** (@ threshold `0.1738`)
* **Extended Impostor Evaluation (3,000 Genuine vs. 2,000,000 Impostor Pairs):**

  | Target FMR (False Match Rate) | Optimal Threshold | Actual FMR | FNMR (False Non-Match) | TMR (True Match Rate) |
  | :--- | :---: | :---: | :---: | :---: |
  | `1e-3` (1 in 1,000) | `0.2271` | `0.0997%` | `0.97%` | **`99.03%`** |
  | `1e-4` (1 in 10,000) | `0.2810` | `0.0100%` | `1.37%` | **`98.63%`** |
  | `1e-5` (1 in 100,000) | `0.3386` | `0.0010%` | `2.33%` | **`97.67%`** |

* **Open-Set 1:N Identification Simulation ($N = 100$ Employee Gallery):**
  * **Rank-1 Accuracy:** **`100.00%`**
  * **Target $\text{FPIR} \le 0.1\%$:** Threshold `0.3415` $\rightarrow$ Actual FPIR `0.0948%`, TPIR **`97.67%`**

### Polyglot End-to-End Performance & Memory Footprint

Measured end-to-end across **1 Go Controller + 1 Python Broker + 2 Python Workers (SQLite WAL) + 1 Python ONNX FaceEngine** (`test_e2e_go.py` & `test_worker.py`):

| Service | Stack | Actual Linux RSS (`VmRSS`) |
| :--- | :--- | :---: |
| **API Controller (`absen-controller`)** | Go (`net/http` + `go-zeromq/zmq4`, `11 MB` binary) | **`8.25 MB`** idle / **`14.18 MB`** after load |
| **Queue Broker (`broker.py`)** | Python + `pyzmq` (`ROUTER` $\leftrightarrow$ `DEALER`) | `19.96 MB` |
| **Worker (`worker.py`)** | Python + `pyzmq` + SQLite WAL | `32.79 MB` |
| **Inference Engine (`server_face_engine.py`)** | Python + ONNX Runtime (`det_500m` + `w600k_mbf`) | `149.44 MB` *(singleton)* |

* **Full-Stack Health Check (`GET /health`):** **`1.36 ms`** round-trip (`Go -> Broker -> Worker -> FaceEngine -> Go`).
* **8 Concurrent HTTP `POST /api/v1/verify` Requests:** Load-balanced across `worker-1` & `worker-2`, completing all 8 requests (`HTTP 200 MATCH`) in **`242.38 ms`** total wall-clock time (fastest request `33.6 ms`).
* **Fast-Fail Paths:** Unregistered user (`USER_NOT_FOUND`) rejected in **`0.23 ms`**; anti-spam `COOLDOWN` rejected in **`0.16 ms`**; deactivated user (`HTTP 403 USER_INACTIVE`) rejected in **`1.27 ms`** over HTTP without touching the AI engine.
* **Cross-User Duplicate Prevention (`DUPLICATE_FACE`):** Duplicate face under another ID rejected with `HTTP 409 Conflict` in **`29.45 ms`** with `conflict_user_id` reported.
* **Go Unit Tests (`go test -v -race ./...`):** 16/16 handler & validation subtests passing with the Go race detector enabled.

---

## Project Structure

```text
face_reco_attendance/
├── controller/                 # Ultra-lightweight Go REST API Gateway (net/http + Pure-Go ZMQ)
│   ├── go.mod                  # Go module definition (zero web framework dependencies)
│   ├── go.sum
│   ├── main.go                 # Entrypoint, CLI/Env config, HTTP server & graceful shutdown
│   ├── zmq_pool.go             # Concurrent-safe ZeroMQ REQ pool + Lazy Pirate recovery
│   ├── handlers.go             # REST handlers, edge image validation & HTTP status mapping
│   ├── middleware.go           # X-Request-ID tracing, slog access logging, panic recovery, CORS
│   └── controller_test.go      # Unit tests with mock WorkerClient (race-tested)
├── FaceEngine.py               # Core inference class (SCRFD detection, alignment, MobileFaceNet)
├── server_face_engine.py       # ZeroMQ REP singleton daemon wrapping FaceEngine
├── broker.py                   # ZeroMQ ROUTER <-> DEALER load-balancing proxy
├── worker.py                   # AttendanceWorker daemon (verification, enroll safeguards, cooldown)
├── database.py                 # SQLite WAL repository & read-through vector cache
├── evaluation_threshold.py     # Benchmark & threshold calibration (LFW 10-fold CV, 2M impostors, 1:N)
├── requirements.txt            # Python dependencies
├── utilities/
│   ├── detector_scrfd.py       # SCRFD ONNX post-processing & anchor decoding
│   ├── detector_retinaface.py  # RetinaFace ONNX wrapper (comparison baseline)
│   ├── backbones.py            # Backbone utilities for training (ArcFace)
│   ├── dataloader.py           # Dataset loader & augmentation utilities
│   ├── losses.py               # CombinedMarginLoss (ArcFace / CosFace)
│   ├── lr_scheduler.py         # PolynomialLRWarmup scheduler
│   └── partial_fc.py           # Distributed Partial FC
└── models/                     # (Git-ignored) Place det_500m.onnx & w600k_mbf.onnx here
```

---

## REST API Reference (Go Controller `:8080`)

All responses include `X-Request-ID` (propagated from the caller's header if provided, or auto-generated). Image upload endpoints accept `multipart/form-data` with a single `image` file (`image/jpeg`, `image/png`, or `image/webp`, max `5 MB` by default).

| Method & Endpoint | Parameters | Semantic HTTP Status Mapping |
| :--- | :--- | :--- |
| `GET /health` | — | `200 UP`, `503 DEGRADED / DOWN` |
| `POST /api/v1/enroll` | Form: `image` *(required)*, `user_id` *(required)*, `full_name`, `overwrite`, `check_duplicate`, `duplicate_threshold`, `latitude`, `longitude`, `device_info`, `extra_meta` | `201 Created` (`200 OK` if overwritten), `409 Conflict` (`ALREADY_ENROLLED` / `DUPLICATE_FACE`), `422` (`NO_FACE` / `MULTIPLE_FACES` / `FACE_TOO_SMALL`), `415` (non-image), `413` (>5 MB) |
| `POST /api/v1/verify` | Form: `image` *(required)*, `user_id` *(required)*, `check_type` (`CHECK_IN`/`CHECK_OUT`), `threshold`, `cooldown_seconds`, `latitude`, `longitude`, `device_info`, `extra_meta` | `200 OK` (`MATCH` / `MISMATCH`), `404` (`USER_NOT_FOUND`), `403` (`USER_INACTIVE`), `429` (`COOLDOWN`), `422` (face quality error), `504` (timeout) |
| `POST /api/v1/identify` | Form: `image` *(required)*, `check_type`, `threshold`, optional metadata | `200 OK` (`MATCH` / `UNKNOWN`), `404` (`NO_PROFILES`), `422` (face quality error) |
| `GET /api/v1/profiles/{user_id}` | Path: `user_id` | `200 OK` (profile metadata), `404 Not Found` |
| `DELETE /api/v1/profiles/{user_id}` | Path: `user_id`, Query: `?hard=true` *(default: soft deactivate)* | `200 OK` (`DEACTIVATED` / `DELETED`), `404 Not Found` |
| `GET /api/v1/logs` | Query: `?user_id=...&limit=50` (`1`–`500`) | `200 OK`, `400 Bad Request` |

### Quick `curl` Examples

```bash
# 1. End-to-end health check
curl -i http://localhost:8080/health

# 2. Enroll employee face (single photo, 2-layer duplicate protection enabled)
curl -X POST http://localhost:8080/api/v1/enroll \
  -H "X-Request-ID: java-enroll-001" \
  -F "user_id=EMP-001" \
  -F "full_name=Budi Santoso" \
  -F "image=@employee_photo.jpg"

# 3. 1:1 Attendance check-in verification
curl -X POST http://localhost:8080/api/v1/verify \
  -H "X-Request-ID: java-checkin-001" \
  -F "user_id=EMP-001" \
  -F "check_type=CHECK_IN" \
  -F "latitude=-6.2088" \
  -F "longitude=106.8456" \
  -F "device_info=Android-14" \
  -F "image=@selfie.jpg"
```

---

## Database Schema (`absen.db`)

1. **`face_profiles`**:
   * `user_id` *(TEXT PK)*, `full_name` *(TEXT)*, `embedding` *(BLOB — 512 float32 / 2048 bytes)*, `is_active` *(INTEGER)*, `created_at` *(TEXT)*, `updated_at` *(TEXT)*
2. **`attendance_logs`**:
   * `id` *(INTEGER PK)*, `request_id` *(TEXT)*, `user_id` *(TEXT)*, `action` *(TEXT)*, `status` *(TEXT)*, `similarity_score` *(REAL)*, `threshold_used` *(REAL)*, `det_score` *(REAL)*, `latency_ms` *(REAL)*, `latitude` *(REAL)*, `longitude` *(REAL)*, `device_info` *(TEXT)*, `snapshot_path` *(TEXT)*, `extra_meta` *(TEXT JSON)*, `created_at` *(TEXT)*

---

## Getting Started

### 1. Installation & Build

```bash
git clone https://github.com/tessarwork/face_reco_attendance.git
cd face_reco_attendance

# Python AI Backend setup
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt

# Build Go REST API Controller (produces single ~11 MB binary)
cd controller
go build -o absen-controller .
cd ..
```

Download and place the two InsightFace ONNX models (`buffalo_sc` pack) into the `models/` directory:
* `models/det_500m.onnx`
* `models/w600k_mbf.onnx`

*(Note: For inference-only deployment without the training utilities under `utilities/`, only `numpy`, `opencv-python`, `onnx`, `onnxruntime`, and `pyzmq` are required on the Python side).*

### 2. Running the Polyglot Microservice Stack

Launch each service in a separate terminal (or manage via `systemd` / Supervisor):

```bash
# Terminal 1: Singleton Inference Engine (loads ONNX models into RAM once)
python server_face_engine.py --port 5555

# Terminal 2: ZeroMQ Load-Balancing Broker
python broker.py --frontend tcp://0.0.0.0:5556 --backend tcp://0.0.0.0:5557

# Terminal 3: Python Worker #1 (tune thresholds based on LFW calibration above)
python worker.py --worker-id worker-1 --db absen.db --threshold 0.35 --duplicate-threshold 0.50

# Terminal 4 (Optional): Python Worker #2 for higher concurrency
python worker.py --worker-id worker-2 --db absen.db --threshold 0.35 --duplicate-threshold 0.50

# Terminal 5: Go REST API Controller (supports env vars ADDR, BROKER_ADDR, ZMQ_POOL_SIZE, etc.)
./controller/absen-controller --addr :8080 --broker tcp://127.0.0.1:5556 --zmq-pool 8
```

> **Threshold Configuration Note:** In `worker.py`, the CLI defaults for `--threshold` and `--duplicate-threshold` are `0.45` and `0.50` respectively (while the `AttendanceWorker` class constructor defaults are `0.60` and `0.80`). Based on the LFW evaluation metrics above, you can tune these values via CLI flags or override them per request to match your mobile camera conditions.

### 3. Testing & Evaluation

```bash
# Run Go Controller unit tests with race detector
(cd controller && go test -v -race ./...)

# Run standalone FaceEngine smoke test
python FaceEngine.py

# Run LFW threshold calibration & benchmark (requires LFW dataset directory & pairs.csv)
python evaluation_threshold.py --pairs-csv pairs.csv --lfw-dir lfw-deepfunneled/lfw-deepfunneled

# (Optional: local integration test scripts excluded by .gitignore)
python test_client.py
python test_worker.py
python test_e2e_go.py
```

---

## Internal Worker ZeroMQ Protocol Reference (JSON + Multipart Bytes)

The Go Controller (or any ZeroMQ client) sends multipart messages to the Broker (`tcp://127.0.0.1:5556`) structured as `[header_json_bytes, image_bytes (optional)]`:

| Action | Key Header Fields | Image Frames | Description |
| :--- | :--- | :---: | :--- |
| `ping` | `{"action": "ping"}` | - | Health check for Worker & downstream `server_face_engine` |
| `enroll` | `{"action": "enroll", "user_id": "EMP-001", "full_name": "...", "overwrite": false}` | **1 photo** required | Enrolls face with `ALREADY_ENROLLED` & `DUPLICATE_FACE` protection |
| `verify` | `{"action": "verify", "user_id": "EMP-001", "check_type": "CHECK_IN", "threshold": 0.45, "cooldown_seconds": 0}` | **1 photo** required | 1:1 attendance verification + writes audit record to `attendance_logs` |
| `identify` | `{"action": "identify", "threshold": 0.45}` | **1 photo** required | Optional 1:N identification against all active profiles |
| `get_profile` | `{"action": "get_profile", "user_id": "EMP-001"}` | - | Retrieves enrollment status & metadata for a user |
| `deactivate_profile` | `{"action": "deactivate_profile", "user_id": "EMP-001"}` | - | Soft-deletes a profile while preserving attendance logs |
| `delete_profile` | `{"action": "delete_profile", "user_id": "EMP-001"}` | - | Permanently deletes a profile from `face_profiles` |
| `get_logs` | `{"action": "get_logs", "user_id": "EMP-001", "limit": 50}` | - | Fetches recent attendance & biometric audit logs |

---

## Roadmap

* [x] **REST API Controller (`controller/`):** Implemented as an ultra-lightweight **Go (`net/http` + pure-Go ZeroMQ)** edge gateway (`8.25 MB` idle RSS) with connection pooling, input validation, and distributed tracing.
* [ ] **Anti-Spoofing / Liveness Detection:** Lightweight presentation-attack detection (preventing phone screen / printed photo spoofing) prior to embedding extraction.
* [ ] **Containerization:** `Dockerfile` and `docker-compose.yml` definitions for reproducible multi-service deployment.
