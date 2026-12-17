# Face Recognition Attendance Engine — Polyglot Microservice Architecture

![Go](https://img.shields.io/badge/Go-1.22%2B_(net%2Fhttp)-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.10%2B-3776AB?logo=python&logoColor=white)
![ONNX Runtime](https://img.shields.io/badge/ONNX_Runtime-CPU_Optimized-005CED?logo=onnx&logoColor=white)
![ZeroMQ](https://img.shields.io/badge/IPC-ZeroMQ_(ROUTER%2FDEALER)-DF0000?logo=zeromq&logoColor=white)
![SQLite WAL](https://img.shields.io/badge/Database-SQLite_WAL_Mode-003B57?logo=sqlite&logoColor=white)
![JWT Auth](https://img.shields.io/badge/Security-JWT_HS256_%2B_Bcrypt_%2B_RBAC-4B32C3)
![InsightFace](https://img.shields.io/badge/Models-SCRFD_500M_%2B_ArcFace_MBF-2EA44F)

A standalone, **polyglot decoupled microservices Face Recognition Attendance System** engineered for **resource-constrained CPU-only environments**—requiring **no GPU** and **no external message broker** (such as Redis or RabbitMQ).

The architecture pairs an ultra-lightweight **Go Edge REST API Backend** (`8.11 MB` idle RAM, single `11 MB` binary) handling **JWT Auth, RBAC, Haversine GPS Geofencing, and Work-Schedule Rules** with a **Python + ONNX Runtime Biometric Engine** connected via **ZeroMQ binary IPC**. Because the Inference Engine runs as a dedicated singleton daemon, ONNX model weights are loaded into RAM **only once**, while stateless workers scale horizontally to handle concurrent check-ins.

---

## Key Engineering Highlights

* **Standalone Go Backend (`8.11 MB` Idle RAM):** Built on Go's standard library `net/http` router (zero web framework overhead) and pure-Go `github.com/go-zeromq/zmq4` (no CGO). Handles `bcrypt` + JWT HS256 authentication, strict RBAC (`ADMIN` vs `EMPLOYEE`), Haversine geofencing, shift punctuality evaluation, upload validation (5 MB `MaxBytesReader`, single-image enforcement, JPEG/PNG/WebP magic-byte inspection), and `X-Request-ID` distributed tracing.
* **Anti-Impersonation & Anti-Cheat Edge Guards:** On `POST /api/v1/verify`, the employee's `user_id` is forcibly extracted from the verified JWT (ignoring any spoofed form field), non-admin callers cannot override `threshold` or `cooldown_seconds`, and out-of-radius GPS check-ins are rejected at the Go edge in **`0.50 ms`** (`HTTP 403 OUT_OF_GEOFENCE`) before touching Python/ONNX.
* **Zero Model Duplication (~16 MB Model Footprint):** `SCRFD-500M` face detection and `MobileFaceNet @ WebFace600K` recognition run inside a single *singleton daemon* (`server_face_engine.py`), preventing multi-fold RAM duplication across concurrent HTTP/worker processes.
* **Sub-30 ms CPU Inference:** Dynamic `320x320` SCRFD detection + 5-point similarity alignment (`estimateAffinePartial2D` to $112 \times 112$) + 512-d $L_2$-normalized embedding extraction runs at **`26.0 ms` mean latency** on CPU.
* **High-Throughput ZeroMQ Binary IPC & Lazy Pirate Recovery:** Transfers raw image bytes directly over multipart ZeroMQ frames without Base64 overhead. Both the Go `ZMQPool` and Python `FaceEngineClient` implement **Lazy Pirate** timeout recovery (closing and re-dialing broken/timed-out sockets with zero goroutine leaks).
* **Horizontal Worker Scaling & Single-Owner SQLite WAL:** Multiple parallel `worker.py` processes sit behind a `ROUTER` $\leftrightarrow$ `DEALER` broker (`broker.py`) sharing SQLite in **WAL Mode** with a **Read-Through Vector Cache** validated via `updated_at` timestamps.
* **Two-Layer Biometric Enrollment Safeguards:**
  * **Layer 1 (`ALREADY_ENROLLED`):** Rejects overwriting an existing profile unless an Admin explicitly passes `overwrite=true`.
  * **Layer 2 (`DUPLICATE_FACE`):** Runs a **1:N** cross-user similarity check during enrollment so the same face cannot be registered under multiple employee IDs.
* **Data-Driven Biometric Evaluation (`evaluation_threshold.py`):** Full LFW evaluation (10-fold CV, EER, **2,000,000 extended impostor pairs** down to $\text{FMR} = 10^{-5}$, and Open-Set 1:N simulations for $N = 100$ and $N = 500$).
* **Proven on Real 484 MB Edge Hardware (Orange Pi Zero, 32-bit ARMv7):** Cross-compiled Go Controller (`7.2 MB` ARMv7 binary, `11.07 MB` RSS) + Python ONNX stack runs end-to-end using only **`156 MB` total OS RAM (`328 MB` still available)** with virtually zero swap usage and `34.0 °C` peak CPU temperature.

---

## ZeroMQ & Polyglot System Architecture

### 1. Component Topology

```mermaid
flowchart LR
    EXT["📱 Mobile / Web Client"]
    NGX["🌐 Nginx Reverse Proxy<br/>(TLS :443, Rate Limit, Static UI)"]

    subgraph GO_EDGE["🚀 Go Backend Controller (controller/ — 127.0.0.1:8080)"]
        AUTH["JWT HS256 + Bcrypt + RBAC<br/>(auth.go)"]
        RULES["Haversine Geofence + Shift Rules<br/>(geofence.go / schedule.go)"]
        POOL["Bounded ZMQ REQ Pool<br/>Lazy Dial + Lazy Pirate (zmq_pool.go)"]
        AUTH --> RULES --> POOL
    end

    subgraph ZMQ_BROKER["⚖️ ZeroMQ Load-Balancing Broker (broker.py)"]
        FE["Frontend<br/>ZMQ ROUTER :5556"]
        BE["Backend<br/>ZMQ DEALER :5557"]
        FE <-->|"zmq.Poller Fair-Queue"| BE
    end

    subgraph PY_WORKERS["⚙️ Python Worker Pool (worker.py)"]
        W1["Worker #1<br/>ZMQ REP + Logic"]
        W2["Worker #2<br/>ZMQ REP + Logic"]
        WN["Worker #N<br/>..."]
    end

    DB[("💾 SQLite WAL Mode<br/>absen.db (database.py)<br/>accounts | face_profiles | attendance_logs")]

    subgraph PY_AI["🧠 Singleton Inference Daemon (server_face_engine.py)"]
        REP["ZMQ REP :5555"]
        ONNX["FaceEngine.py (CPU ONNX)<br/>SCRFD-500M (320x320) -> 112x112 Align -> MobileFaceNet 512-d"]
        REP --> ONNX
    end

    EXT -->|"HTTPS Multipart"| NGX
    NGX -->|"HTTP Proxy"| AUTH
    POOL -->|"Multipart REQ<br/>[JSON Header, Raw Image Bytes]"| FE
    BE -->|"Round-Robin"| W1 & W2 & WN
    W1 & W2 & WN <-->|"WAL + Read-Through Cache"| DB
    W1 & W2 & WN <-->|"Multipart REQ (Lazy Pirate)<br/>Extract 512-d Vector"| REP
```

### 2. ZeroMQ Binary Request Lifecycle (`POST /api/v1/verify`)

```mermaid
sequenceDiagram
    autonumber
    actor Emp as 📱 Employee HP
    participant Go as 🚀 Go Controller (:8080)
    participant Brk as ⚖️ ZMQ Broker (:5556/:5557)
    participant Wrk as ⚙️ Python Worker (REP)
    participant DB as 💾 SQLite WAL
    participant AI as 🧠 FaceEngine (REP :5555)

    Emp->>Go: POST /api/v1/verify (Bearer JWT + GPS + Selfie)
    Note over Go: 1. Verify JWT (stateless) & force user_id<br/>2. Validate JPEG/PNG magic bytes (<= 5 MB)<br/>3. Haversine Geofence (0.50 ms fast-fail if outside)<br/>4. Evaluate WIB Shift (ON_TIME / LATE)
    Go->>Brk: ZMQ REQ Multipart [JSON Header, Raw Image Bytes]
    Brk->>Wrk: ZMQ DEALER -> REP (Fair-Queue to idle worker)
    Wrk->>DB: Lookup face_profile (Read-Through Cache) & Cooldown
    Wrk->>AI: ZMQ REQ Multipart [input_size: 320x320, Raw Image Bytes]
    Note over AI: SCRFD Detect -> 5-pt Align (112x112) -> MobileFaceNet
    AI-->>Wrk: JSON {status: SUCCESS, det_score, embedding[512]}
    Note over Wrk: Compute Cosine Similarity (1:1 dot product)
    Wrk->>DB: INSERT attendance_logs (similarity, GPS, punctuality)
    Wrk-->>Brk: JSON {is_match, status, similarity_score, log_id}
    Brk-->>Go: Route reply back to exact REQ client
    Go-->>Emp: HTTP 200 OK (+ distance_meters & attendance_eval)
```

---

## Model Benchmarks & Empirical Evaluation

### 1. ONNX Model Specifications (CPU Execution Provider)

| Component | Model File & Architecture | Input Shape | File Size | Output |
| :--- | :--- | :--- | :---: | :--- |
| **Face Detector** | `models/det_500m.onnx` (SCRFD-500M-BNKPS) | Dynamic `[1, 3, ?, ?]` (configured **`320x320`**) | **~2.5 MB** | Bounding box + score + 5 facial landmarks |
| **Face Recognizer** | `models/w600k_mbf.onnx` (MobileFaceNet @ WebFace600K) | Fixed **`[1, 3, 112, 112]`** | **~13.6 MB** | 512-d $L_2$-normalized embedding vector |
| **Total AI Model Footprint** | *Loaded once in `server_face_engine.py`* | — | **~16.1 MB** | — |

### 2. CPU Pipeline Latency Breakdown & Resolution Trade-off (`640x640` vs `320x320`)

Measured directly on CPU (`sample_face.jpg`):

| Pipeline Stage | `input_size=(640, 640)` | `input_size=(320, 320)` *(Production)* | Notes |
| :--- | :---: | :---: | :--- |
| 1. JPEG Image Decode | `2.27 ms` | `2.27 ms` | `cv2.imdecode` from raw bytes |
| 2. SCRFD-500M Detection | `39.60 ms` | **`8.54 ms`** | **4.6x faster** detection for close-range selfies |
| 3. 5-Point Alignment ($112 \times 112$) | `0.57 ms` | `0.57 ms` | `cv2.estimateAffinePartial2D` + `warpAffine` |
| 4. MobileFaceNet Embedding (`512-d`) | `20.48 ms` | `20.48 ms` | ONNX Runtime CPU (`ORT_ENABLE_ALL`) |
| **Total Engine Latency** | `62.93 ms` | **`31.87 ms`** | Embedding cosine similarity (`640` vs `320`): **`0.9733`** |

### 3. LFW Verification Benchmark (`evaluation_threshold.py`)

Evaluated across all **7,701 unique images** from the LFW `pairs.csv` protocol at `input_size=(320, 320)` on CPU:

* **Detection Pass Rate / FTA:** **`100.00%`** detected (`0.00%` Failure-to-Acquire across 7,701 images)
* **Latency Distribution (CPU):** Mean **`26.0 ms`** | Median (p50) **`25.5 ms`** | p95 **`27.9 ms`**
* **Official LFW 10-Fold CV (6,000 Pairs):** Accuracy **`99.33% ± 0.32%`** | Best Fold Threshold `0.2006 ± 0.0186`
* **Equal Error Rate (EER):** **`0.77%`** (@ threshold `0.1738`)

#### Extended Impostor Evaluation (3,000 Genuine vs. 2,000,000 Impostor Pairs)

| Target FMR (False Match Rate) | Optimal Threshold | Actual FMR | FNMR (False Non-Match) | TMR (True Match Rate) |
| :--- | :---: | :---: | :---: | :---: |
| `1e-1` (1 in 10) | `0.0909` | `9.9867%` | `0.50%` | `99.50%` |
| `1e-2` (1 in 100) | `0.1663` | `0.9983%` | `0.70%` | `99.30%` |
| `1e-3` (1 in 1,000) | `0.2271` | `0.0997%` | `0.97%` | **`99.03%`** |
| `1e-4` (1 in 10,000) | `0.2810` | `0.0100%` | `1.37%` | **`98.63%`** |
| `1e-5` (1 in 100,000) | `0.3386` | `0.0010%` | `2.33%` | **`97.67%`** |

### 4. Open-Set 1:N Identification Simulation (`evaluation_threshold.py`)

Simulated to calibrate both optional kiosk `identify` mode and cross-user `DUPLICATE_FACE` checks during enrollment:

| Gallery Size ($N$) | Rank-1 Accuracy | Threshold @ `FPIR <= 1.0%` | TPIR @ `1.0%` | Threshold @ `FPIR <= 0.1%` | Actual FPIR | TPIR @ `0.1%` |
| :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **$N = 100$ employees** | **`100.00%`** | `0.2870` | **`100.00%`** | `0.3415` | `0.0948%` | **`97.67%`** |
| **$N = 500$ employees** | **`99.72%`** | `0.3189` | **`98.60%`** | `0.3784` | `0.0978%` | **`96.54%`** |

### 5. Polyglot System Memory Footprint & Live E2E Benchmarks

Measured end-to-end across **1 Go Controller + 1 Python Broker + 2 Python Workers (SQLite WAL) + 1 Python ONNX FaceEngine** (`test_e2e_go.py` & `test_worker.py`):

| Service | Runtime Stack | Measured Linux RSS (`VmRSS`) |
| :--- | :--- | :---: |
| **Go Controller (`absen-controller`)** | Go (`net/http` + JWT/Bcrypt + Geofence + `go-zeromq/zmq4`, `11 MB` binary) | **`8.11 MB`** idle / **`11.91 MB`** post-verify / **`14.18 MB`** 8-way load |
| **ZMQ Broker (`broker.py`)** | Python + `pyzmq` (`ROUTER` $\leftrightarrow$ `DEALER`) | `19.96 MB` |
| **Worker (`worker.py`)** | Python + `pyzmq` + SQLite WAL | `32.79 MB` |
| **Inference Engine (`server_face_engine.py`)** | Python + ONNX Runtime (`det_500m` + `w600k_mbf`) | `149.44 MB` *(loaded once)* |

| Live End-to-End Operation | HTTP Status | Observed Latency | Notes |
| :--- | :---: | :---: | :--- |
| RBAC Denial (`EMPLOYEE` $\rightarrow$ `GET /api/v1/logs`) | `403 FORBIDDEN` | **`0.08 ms`** | Rejected in Go edge (zero ZMQ call) |
| Geofence Denial (`1,245 m` outside `100 m` radius) | `403 OUT_OF_GEOFENCE` | **`0.50 ms`** | Rejected in Go edge (zero ONNX call) |
| Full-Stack Health Check (`GET /health`) | `200 UP` | **`1.18 ms`** | `Go -> Broker -> Worker -> FaceEngine -> Go` |
| Anti-Spam Cooldown (`POST /api/v1/verify` repeat tap) | `429 COOLDOWN` | **`2.10 ms`** | Enforced even if client sends `cooldown_seconds=0` |
| Valid 1:1 Check-In (`POST /api/v1/verify` inside radius) | `200 MATCH` | **`29.64 ms`** | JWT + Geofence + Shift + ZMQ + ONNX + SQLite log |
| Duplicate Face Enrollment (`EMP-002` using `EMP-001` face) | `409 DUPLICATE_FACE` | **`29.45 ms`** | Cross-user 1:N check reports `conflict_user_id` |
| 8 Concurrent HTTP Check-Ins (across 2 Python Workers) | `200 MATCH` (8/8) | **`242.38 ms`** total | Wall-clock time for all 8 parallel uploads |

### 6. Real Edge Hardware Benchmark — Orange Pi Zero (`484 MB RAM`, 32-bit ARMv7)

Deployed and tested end-to-end on a real **Orange Pi Zero** (**Allwinner H2+ 4-core ARMv7 `armv7l`**, **`484 MB` total RAM**, Armbian Debian 13 Trixie, Python `3.13.5`, cross-compiled Go binary via `GOOS=linux GOARCH=arm GOARM=7`):

#### Memory & Thermal Footprint on 484 MB Board

| Service | Runtime Stack | Measured `VmRSS` |
| :--- | :--- | :---: |
| **Go Controller (`absen-controller`)** | Cross-compiled ARMv7 (`7.2 MB` stripped binary) | **`11.07 MB`** |
| **ZMQ Broker (`broker.py`)** | Python 3.13 + `python3-zmq` | **`13.72 MB`** |
| **Worker (`worker.py`)** | Python 3.13 + `python3-zmq` + SQLite WAL | **`23.37 MB`** |
| **Inference Engine (`server_face_engine.py`)** | Python 3.13 + `python3-onnxruntime` (`1.21.0 armhf`) | **`131.59 MB`** |
| **Sum of Process RSS / OS `free -m` Used** | **`156 MB` / `484 MB` used (`328 MB` available, Swap +1 MB)** | **`179.74 MB`** |
| **CPU Temperature (`thermal_zone0`)** | Idle `22.5 °C` $\rightarrow$ After 4-way burst load | **`34.0 °C`** |

#### End-to-End ARMv7 Latency & Throughput

| Edge Scenario on Orange Pi Zero | HTTP Status | Total E2E Latency | ONNX Engine Time | Notes |
| :--- | :---: | :---: | :---: | :--- |
| Admin Login (`bcrypt` + JWT HS256) | `200 OK` | `446.9 ms` | — | Native ARMv7 `bcrypt` verification |
| Enroll `EMP-001` (Cold First Run) | `201 Created` | `2,725.4 ms` | `2,680.0 ms` | First cold inference after model load |
| Geofence Fast-Fail (`1.2 km` outside office) | `403 OUT_OF_GEOFENCE` | **`12.0 ms`** | `0 ms` | Rejected at Go edge without invoking ONNX |
| Single Warm 1:1 Check-In (`55.6 m` inside) | **`200 MATCH`** | **`1,327.9 ms`** | **`1,291.7 ms`** | `sim=1.0`, `dist=55.6 m` + shift evaluation |
| 4 Concurrent Check-Ins Burst | **`200 MATCH` (4/4)** | `5,278.3 ms` total | `~1,291 ms/req` | **Throughput `0.76 req/s`** (~45 check-ins/min) |

> **Field-Verified Resilience:** During cold ONNX load on ARMv7 (~13s), the initial worker health ping hit its 5s timeout—`FaceEngineClient` triggered **Lazy Pirate** socket reset and automatically recovered to `HTTP 200 UP` without restarting any process.

---

## Project Structure

```text
face_reco_attendance/
├── controller/                 # Standalone Go Backend & Edge API Gateway (net/http + Pure-Go ZMQ)
│   ├── go.mod                  # Minimal deps: go-zeromq/zmq4, golang-jwt/jwt/v5, x/crypto/bcrypt
│   ├── go.sum
│   ├── main.go                 # Entrypoint, CLI/Env config, --seed-admin, graceful shutdown
│   ├── auth.go                 # JWT HS256, Bcrypt, RequireAuth/RequireRole RBAC, Login & CreateUser
│   ├── geofence.go             # Haversine distance calculator & coordinate bounds validator
│   ├── schedule.go             # WIB work-schedule evaluation (ON_TIME / LATE / EARLY_LEAVE)
│   ├── zmq_pool.go             # Concurrent-safe ZeroMQ REQ pool + Lazy Pirate timeout recovery
│   ├── handlers.go             # REST handlers, edge image validation & HTTP status mapping
│   ├── middleware.go           # X-Request-ID tracing, X-Real-IP, slog access logging, panic recovery
│   └── controller_test.go      # Unit tests (Auth, RBAC, Geofence, Schedule, Handlers — race-tested)
├── deploy/
│   ├── start_stack.sh          # Background launcher for FaceEngine, Broker, Worker & Go Controller
│   ├── stop_stack.sh           # Graceful shutdown helper for all background services
│   └── nginx/                  # Nginx reverse proxy configs & TLS setup script
│       ├── absen.conf          # HTTPS TLS 1.2/1.3, login/API rate limiting, keepalive proxy
│       ├── absen_proxy_params.conf
│       └── setup_orangepi_nginx.sh # One-command Nginx + SAN SSL + frontend installer
├── frontend/                   # Zero-dependency mobile-first Web UI (~44 KB total, offline LAN ready)
│   ├── index.html              # Login, 1:1 Camera/GPS Check-In, My Logs & Admin Dashboard
│   ├── styles.css              # Responsive dark-mode mobile styling & camera face guide overlay
│   └── app.js                  # JWT auth, camera snapshot auto-resize, GPS & Admin API client
├── FaceEngine.py               # Core inference class (SCRFD detection, alignment, MobileFaceNet)
├── server_face_engine.py       # ZeroMQ REP singleton daemon wrapping FaceEngine
├── broker.py                   # ZeroMQ ROUTER <-> DEALER load-balancing proxy
├── worker.py                   # AttendanceWorker daemon (verification, enroll safeguards, accounts)
├── database.py                 # SQLite WAL repository (accounts, face_profiles, attendance_logs)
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

## REST API Reference (Go Controller `127.0.0.1:8080`)

All responses include `X-Request-ID`. Image upload endpoints accept `multipart/form-data` with a single `image` file (`image/jpeg`, `image/png`, or `image/webp`, max `5 MB` by default).

| Method & Endpoint | Access Role | Parameters | Semantic HTTP Status Mapping |
| :--- | :---: | :--- | :--- |
| `GET /health` | Public | — | `200 UP`, `503 DEGRADED / DOWN` |
| `POST /api/v1/auth/login` | Public | JSON: `user_id`, `password` | `200 OK` (JWT), `401 INVALID_CREDENTIALS`, `403 ACCOUNT_INACTIVE` |
| `POST /api/v1/verify` | Auth (`EMPLOYEE` / `ADMIN`) | Form: `image` *(required)*, `check_type`, `latitude`, `longitude`, `device_info` *(note: `user_id` forced from JWT)* | `200 OK` (`MATCH` / `MISMATCH` + `attendance_eval`), `403` (`OUT_OF_GEOFENCE` / `USER_INACTIVE`), `404` (`USER_NOT_FOUND`), `429` (`COOLDOWN`), `422` (face quality) |
| `GET /api/v1/logs/me` | Auth (`EMPLOYEE` / `ADMIN`) | Query: `?limit=50` (`1`–`200`) | `200 OK` (locked strictly to JWT owner) |
| `POST /api/v1/admin/users` | **`ADMIN`** | JSON: `user_id`, `full_name`, `password`, `role` | `201 Created`, `409 ACCOUNT_EXISTS`, `403 FORBIDDEN` |
| `POST /api/v1/enroll` | **`ADMIN`** | Form: `image` *(required)*, `user_id` *(required)*, `full_name`, `overwrite`, `check_duplicate`, `duplicate_threshold` | `201 Created` (`200` if overwrite), `409` (`ALREADY_ENROLLED` / `DUPLICATE_FACE`), `422` (face quality), `415` (non-image), `413` (>5 MB) |
| `POST /api/v1/identify` | **`ADMIN`** | Form: `image` *(required)*, `check_type`, `threshold` | `200 OK` (`MATCH` / `UNKNOWN`), `404` (`NO_PROFILES`), `422` (face quality) |
| `GET /api/v1/profiles/{user_id}` | **`ADMIN`** | Path: `user_id` | `200 OK` (profile metadata), `404 Not Found` |
| `DELETE /api/v1/profiles/{user_id}` | **`ADMIN`** | Path: `user_id`, Query: `?hard=true` *(default: soft deactivate)* | `200 OK` (`DEACTIVATED` / `DELETED`), `404 Not Found` |
| `GET /api/v1/logs` | **`ADMIN`** | Query: `?user_id=...&limit=50` (`1`–`500`) | `200 OK`, `400 Bad Request` |

---

## Database Schema (`absen.db` — SQLite WAL Mode)

1. **`accounts`**:
   * `user_id` *(TEXT PK)*, `full_name` *(TEXT)*, `password_hash` *(TEXT — bcrypt hashed by Go)*, `role` *(TEXT — `ADMIN` / `EMPLOYEE`)*, `is_active` *(INTEGER)*, `created_at` *(TEXT)*, `updated_at` *(TEXT)*
2. **`face_profiles`**:
   * `user_id` *(TEXT PK)*, `full_name` *(TEXT)*, `embedding` *(BLOB — 512 float32 / 2048 bytes)*, `is_active` *(INTEGER)*, `created_at` *(TEXT)*, `updated_at` *(TEXT)*
3. **`attendance_logs`**:
   * `id` *(INTEGER PK)*, `request_id` *(TEXT)*, `user_id` *(TEXT)*, `action` *(TEXT)*, `status` *(TEXT)*, `similarity_score` *(REAL)*, `threshold_used` *(REAL)*, `det_score` *(REAL)*, `latency_ms` *(REAL)*, `latitude` *(REAL)*, `longitude` *(REAL)*, `device_info` *(TEXT)*, `snapshot_path` *(TEXT)*, `extra_meta` *(TEXT JSON — includes `distance_meters`, `punctuality`, `diff_minutes`, `conflict_user_id`)*, `created_at` *(TEXT)*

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

# Build Go Backend Controller (single ~11 MB binary, pure Go without CGO)
cd controller
go build -o absen-controller .

# Optional: Cross-compile for 32-bit ARMv7 edge boards (e.g., Orange Pi Zero — ~7.2 MB stripped)
GOOS=linux GOARCH=arm GOARM=7 go build -ldflags="-s -w" -o absen-controller-armv7 .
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

# Terminal 3: Python Worker #1 (thresholds calibrated from LFW evaluation)
python worker.py --worker-id worker-1 --db absen.db --threshold 0.35 --duplicate-threshold 0.50

# Terminal 4 (Optional): Python Worker #2 for higher concurrency
python worker.py --worker-id worker-2 --db absen.db --threshold 0.35 --duplicate-threshold 0.50

# Step A (One-time): Seed the first ADMIN account
./controller/absen-controller --seed-admin \
  --broker tcp://127.0.0.1:5556 \
  --admin-id ADMIN-001 --admin-name "HR Admin" --admin-pass "adminpass123"

# Terminal 5: Go Backend Controller (binds to 127.0.0.1:8080 behind Nginx)
JWT_SECRET="replace-with-a-random-secret-key-min-32-chars" \
./controller/absen-controller \
  --addr 127.0.0.1:8080 \
  --broker tcp://127.0.0.1:5556 \
  --zmq-pool 8 \
  --geofence-enabled \
  --office-lat -6.2088 --office-lng 106.8456 --office-radius 100 \
  --work-start 08:00 --work-end 17:00 --default-cooldown 60
```

### 3. Quick `curl` Walkthrough

```bash
# 1. Login as ADMIN -> obtain Bearer JWT
ADMIN_TOKEN=$(curl -s -X POST http://127.0.0.1:8080/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"user_id":"ADMIN-001","password":"adminpass123"}' | jq -r .access_token)

# 2. Create employee account & enroll face (ADMIN)
curl -X POST http://127.0.0.1:8080/api/v1/admin/users \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"user_id":"EMP-001","full_name":"Budi Santoso","password":"userpass123","role":"EMPLOYEE"}'

curl -X POST http://127.0.0.1:8080/api/v1/enroll \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -F "user_id=EMP-001" -F "full_name=Budi Santoso" -F "image=@employee.jpg"

# 3. Login as EMPLOYEE & check in with GPS + selfie
EMP_TOKEN=$(curl -s -X POST http://127.0.0.1:8080/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"user_id":"EMP-001","password":"userpass123"}' | jq -r .access_token)

curl -X POST http://127.0.0.1:8080/api/v1/verify \
  -H "Authorization: Bearer $EMP_TOKEN" \
  -F "check_type=CHECK_IN" -F "latitude=-6.2088" -F "longitude=106.8456" \
  -F "device_info=Android-14" -F "image=@selfie.jpg"
```

### 4. Testing & Evaluation

```bash
# Run Go unit tests with race detector (Auth, RBAC, Geofence, Schedule, Handlers)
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

Clients send multipart frames to the Broker (`tcp://127.0.0.1:5556`) structured as `[header_json_bytes, image_bytes (optional)]`:

| Action | Key Header Fields | Image Frames | Description |
| :--- | :--- | :---: | :--- |
| `ping` | `{"action": "ping"}` | - | Health check for Worker & downstream `server_face_engine` |
| `create_account` | `{"action": "create_account", "user_id": "...", "password_hash": "$2a$...", "role": "EMPLOYEE"}` | - | Stores bcrypt-hashed account in `accounts` table |
| `get_account` | `{"action": "get_account", "user_id": "..."}` | - | Retrieves account metadata & bcrypt hash for Go login verification |
| `enroll` | `{"action": "enroll", "user_id": "EMP-001", "full_name": "...", "overwrite": false}` | **1 photo** required | Enrolls face with `ALREADY_ENROLLED` & `DUPLICATE_FACE` protection |
| `verify` | `{"action": "verify", "user_id": "EMP-001", "check_type": "CHECK_IN", "cooldown_seconds": 60}` | **1 photo** required | 1:1 attendance verification + writes audit record to `attendance_logs` |
| `identify` | `{"action": "identify", "threshold": 0.45}` | **1 photo** required | Optional 1:N identification against all active profiles |
| `get_profile` | `{"action": "get_profile", "user_id": "EMP-001"}` | - | Retrieves enrollment status & metadata for a user |
| `deactivate_profile` | `{"action": "deactivate_profile", "user_id": "EMP-001"}` | - | Soft-deletes a profile while preserving attendance logs |
| `delete_profile` | `{"action": "delete_profile", "user_id": "EMP-001"}` | - | Permanently deletes a profile from `face_profiles` |
| `get_logs` | `{"action": "get_logs", "user_id": "EMP-001", "limit": 50}` | - | Fetches recent attendance & biometric audit logs |

---

## Roadmap

* [x] **Go REST API Controller (`controller/`):** Lightweight `net/http` + pure-Go ZeroMQ gateway (`8.11 MB` idle RSS) with bounded connection pooling, image edge validation, and `X-Request-ID` tracing.
* [x] **Standalone Auth, Geofencing & Shift Engine:** JWT HS256 + `bcrypt` authentication, RBAC (`ADMIN`/`EMPLOYEE`), anti-impersonation/anti-cheat enforcement, Haversine GPS geofencing, and WIB work-schedule rules.
* [x] **Nginx Reverse Proxy & HTTPS Config (`deploy/nginx/`):** TLS 1.2/1.3 termination (SAN local cert / Certbot ready), login & API rate limiting (`limit_req`), keepalive upstream proxy, and automated Orange Pi / Debian installer script.
* [x] **Lightweight Mobile Web UI (`frontend/`):** Zero-dependency HTML5 camera (`getUserMedia` with 640px JPEG resize) + GPS check-in interface, personal log history, and role-gated Admin dashboard (user creation, camera/file enrollment, profile management, and audit logs).
* [ ] **Anti-Spoofing / Liveness Detection:** Presentation-attack detection (preventing phone screen / printed photo spoofing) prior to embedding extraction.
* [ ] **Containerization & Process Management:** `systemd` unit files / `docker-compose.yml` for automated multi-service startup.
