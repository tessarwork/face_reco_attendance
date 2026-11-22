# Face Recognition Attendance Engine — Lightweight & Scalable AI Microservice

![Python](https://img.shields.io/badge/Python-3.10%2B-3776AB?logo=python&logoColor=white)
![ONNX Runtime](https://img.shields.io/badge/ONNX_Runtime-CPU_Optimized-005CED?logo=onnx&logoColor=white)
![ZeroMQ](https://img.shields.io/badge/IPC-ZeroMQ_(ROUTER%2FDEALER)-DF0000?logo=zeromq&logoColor=white)
![SQLite WAL](https://img.shields.io/badge/Database-SQLite_WAL_Mode-003B57?logo=sqlite&logoColor=white)
![InsightFace](https://img.shields.io/badge/Models-SCRFD_500M_%2B_ArcFace_MBF-2EA44F)

A lightweight, **decoupled microservices Face Recognition AI Engine** built for mobile/edge attendance systems running on **resource-constrained CPU-only environments**—without requiring GPUs or external message brokers (such as Redis or RabbitMQ).

This architecture strictly isolates the **Inference Engine**, **Load-Balancing Broker**, **Stateless Business Workers**, and **Persistence Layer**. As a result, ONNX neural network weights are loaded into memory **only once**, while allowing horizontal worker scaling to handle concurrent check-ins reliably.

---

## Key Engineering Highlights

* **Zero Model Duplication (~16 MB Footprint):** Face detection (`SCRFD-500M`) and recognition (`MobileFaceNet @ WebFace600K`) run inside a single *singleton daemon* (`server_face_engine.py`), preventing the multi-fold RAM duplication common in multi-worker web servers.
* **Sub-30 ms CPU Inference:** Dynamic `320x320` SCRFD detection + 5-point geometric alignment (`estimateAffinePartial2D` to a $112 \times 112$ canonical template) + 512-d $L_2$-normalized embedding extraction runs at **26.0 ms mean latency** on CPU.
* **High-Throughput ZeroMQ Binary IPC:** Transfers raw image bytes over multipart ZeroMQ frames without Base64 encoding overhead, paired with the **Lazy Pirate pattern** for automatic socket reset and recovery on timeouts.
* **Horizontal Worker Scaling & SQLite WAL Sync:** Supports spawning multiple parallel `worker.py` processes behind a lightweight `ROUTER` $\leftrightarrow$ `DEALER` proxy (`broker.py`). Backed by **SQLite WAL Mode** and a **Read-Through Vector Cache** validated via `updated_at` timestamps to ensure instant cross-worker consistency without write-lock contention.
* **Two-Layer Biometric Enrollment Safeguards:**
  * **Layer 1 (`ALREADY_ENROLLED`):** Prevents accidental or unauthorized overwrites of existing employee profiles unless an explicit `overwrite=true` flag is provided.
  * **Layer 2 (`DUPLICATE_FACE`):** Performs a **1:N** cross-user similarity check during enrollment to stop the same face from being registered under multiple employee IDs.
  * **Quality & Anti-Spam Gates:** Rejects `NO_FACE`, `MULTIPLE_FACES`, `FACE_TOO_SMALL`, and `LOW_CONFIDENCE` inputs, supports configurable `COOLDOWN` throttling, and records full audit trails in `attendance_logs`.
* **Data-Driven Threshold Calibration (`evaluation_threshold.py`):** Evaluates the full pipeline on the **LFW** benchmark (10-fold CV, EER, FMR/FNMR curves, **2,000,000 extended impostor pairs** down to $\text{FMR} = 10^{-5}$, and **Open-Set 1:N** identification simulations).

---

## System Architecture

```mermaid
flowchart LR
    EXT["📱 Client / REST Controller<br/>(API Gateway / Java Middleware)"]

    subgraph ZMQ_Q["⚖️ Load-Balancing Broker (broker.py)"]
        FE["Frontend<br/>ROUTER :5556"]
        BE["Backend<br/>DEALER :5557"]
        FE <--> BE
    end

    subgraph WORKERS["⚙️ Worker Pool (worker.py)"]
        W1["Worker #1<br/>Business Logic & Cache"]
        W2["Worker #2<br/>Business Logic & Cache"]
        WN["Worker #N<br/>..."]
    end

    DB[("💾 SQLite WAL Mode<br/>absen.db (database.py)")]
    INF["🧠 Inference Daemon (server_face_engine.py)<br/>ZeroMQ REP :5555 — Singleton ONNX (FaceEngine.py)"]

    EXT -->|"ZMQ REQ<br/>[JSON Header, Raw Image Bytes]"| FE
    BE -->|"Fair-Queue Distribution"| W1 & W2 & WN
    W1 & W2 & WN <-->|"Read/Write Profiles & Audit Logs"| DB
    W1 & W2 & WN <-->|"ZMQ REQ + Lazy Pirate<br/>Extract 512-d Embedding"| INF
```

### Separation of Concerns

1. **`FaceEngine.py` & `server_face_engine.py` (Pure AI Layer):**
   Handles only computer vision tasks: image decoding, SCRFD detection (`det_500m.onnx`), face quality checks (`NO_FACE`, `MULTIPLE_FACES`, `FACE_TOO_SMALL`, `LOW_CONFIDENCE`), 5-point similarity alignment ($112 \times 112$), and 512-d embedding extraction (`w600k_mbf.onnx`). Completely decoupled from database and business rules.
2. **`broker.py` (Queue & Load Balancer):**
   Lightweight `ROUTER` $\leftrightarrow$ `DEALER` proxy built on `zmq.Poller` to fair-queue incoming requests across any number of active `worker.py` instances.
3. **`worker.py` (Business Logic & Verification Layer):**
   Executes fast-fail user lookups, enrollment duplicate checks, **Cosine Similarity** matching (**1:1 `verify`** and optional **1:N `identify`**), anti-spam `COOLDOWN` checks, and audit logging.
4. **`database.py` (Persistence & Read-Through Cache):**
   Manages `face_profiles` and `attendance_logs` tables in SQLite configured with `journal_mode=WAL`, `synchronous=NORMAL`, and `busy_timeout=10000` ms.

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

### Multi-Worker Concurrency Integration Test (`test_worker.py`)

Tested end-to-end with **1 `server_face_engine.py` + 1 `broker.py` + 2 `worker.py` (`worker-1` & `worker-2`)**:
* **6 Concurrent 1:1 Verification Requests (`ThreadPoolExecutor`):** Fairly distributed across `worker-1` & `worker-2`, completing all 6 requests in **`187.04 ms`** total wall-clock time.
* **Fast-Fail Unregistered User (`USER_NOT_FOUND`):** Rejected in **`0.23 ms`** without invoking the AI engine.
* **Anti-Spam `COOLDOWN`:** Rejected in **`0.16 ms`**.
* **Cross-User Duplicate Prevention (`DUPLICATE_FACE`):** Detected and rejected duplicate face registration under a different ID in **`29.45 ms`** with `conflict_user_id` reported.

---

## Project Structure

```text
face_reco_attendance/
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

## Database Schema (`absen.db`)

1. **`face_profiles`**:
   * `user_id` *(TEXT PK)*, `full_name` *(TEXT)*, `embedding` *(BLOB — 512 float32 / 2048 bytes)*, `is_active` *(INTEGER)*, `created_at` *(TEXT)*, `updated_at` *(TEXT)*
2. **`attendance_logs`**:
   * `id` *(INTEGER PK)*, `request_id` *(TEXT)*, `user_id` *(TEXT)*, `action` *(TEXT)*, `status` *(TEXT)*, `similarity_score` *(REAL)*, `threshold_used` *(REAL)*, `det_score` *(REAL)*, `latency_ms` *(REAL)*, `latitude` *(REAL)*, `longitude` *(REAL)*, `device_info` *(TEXT)*, `snapshot_path` *(TEXT)*, `extra_meta` *(TEXT JSON)*, `created_at` *(TEXT)*

---

## Getting Started

### 1. Installation & Model Setup

```bash
git clone https://github.com/tessarwork/face_reco_attendance.git
cd face_reco_attendance

python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
```

Download and place the two InsightFace ONNX models (`buffalo_sc` pack) into the `models/` directory:
* `models/det_500m.onnx`
* `models/w600k_mbf.onnx`

*(Note: For inference-only deployment without the training utilities under `utilities/`, only `numpy`, `opencv-python`, `onnx`, `onnxruntime`, and `pyzmq` are required).*

### 2. Running the Microservice Architecture

Launch each service in a separate terminal (or manage via `systemd` / Supervisor):

```bash
# Terminal 1: Singleton Inference Engine (loads ONNX models into RAM once)
python server_face_engine.py --port 5555

# Terminal 2: ZeroMQ Load-Balancing Broker
python broker.py --frontend tcp://0.0.0.0:5556 --backend tcp://0.0.0.0:5557

# Terminal 3: Worker #1 (tune thresholds based on LFW calibration above)
python worker.py --worker-id worker-1 --db absen.db --threshold 0.35 --duplicate-threshold 0.50

# Terminal 4 (Optional): Worker #2 for higher concurrency
python worker.py --worker-id worker-2 --db absen.db --threshold 0.35 --duplicate-threshold 0.50
```

> **Threshold Configuration Note:** In `worker.py`, the CLI defaults for `--threshold` and `--duplicate-threshold` are `0.45` and `0.50` respectively (while the `AttendanceWorker` class constructor defaults are `0.60` and `0.80`). Based on the LFW evaluation metrics above, you can tune these values via CLI flags or override them per JSON request to match your mobile camera conditions.

### 3. Testing & Evaluation

```bash
# Run standalone FaceEngine smoke test
python FaceEngine.py

# Run LFW threshold calibration & benchmark (requires LFW dataset directory & pairs.csv)
python evaluation_threshold.py --pairs-csv pairs.csv --lfw-dir lfw-deepfunneled/lfw-deepfunneled

# (Optional: local integration test scripts excluded by .gitignore)
python test_client.py
python test_worker.py
```

---

## Worker ZeroMQ Protocol Reference (JSON + Multipart Bytes)

Clients/Controllers send multipart messages to the Broker (`tcp://127.0.0.1:5556`) structured as `[header_json_bytes, image_bytes (optional)]`:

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

* [ ] **REST API Controller (`controller.py`):** FastAPI gateway exposing HTTP endpoints for seamless integration with the Java Middleware / mobile frontend.
* [ ] **Anti-Spoofing / Liveness Detection:** Lightweight presentation-attack detection (preventing phone screen / printed photo spoofing) prior to embedding extraction.
* [ ] **Containerization:** `Dockerfile` and `docker-compose.yml` definitions for reproducible multi-service deployment.
