# Face Recognition Attendance Engine

![Go](https://img.shields.io/badge/Go-1.22%2B_(net%2Fhttp)-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.10%2B-3776AB?logo=python&logoColor=white)
![ONNX Runtime](https://img.shields.io/badge/ONNX_Runtime-CPU_Only-005CED?logo=onnx&logoColor=white)
![ZeroMQ](https://img.shields.io/badge/IPC-ZeroMQ_(ROUTER%2FDEALER)-DF0000?logo=zeromq&logoColor=white)
![SQLite WAL](https://img.shields.io/badge/Database-SQLite_WAL-003B57?logo=sqlite&logoColor=white)
![InsightFace](https://img.shields.io/badge/Models-SCRFD_500M_%2B_MobileFaceNet-2EA44F)

A standalone, **CPU-only polyglot Face Recognition Attendance System** engineered for resource-constrained edge hardware—requiring **no GPU**, **no Redis/RabbitMQ**, and **no heavy web frameworks**.

It pairs a single-binary **Go Edge Backend** (`8.1 MB` idle RAM, pure-Go ZeroMQ) with a **Python + ONNX Runtime Biometric Engine** and **SQLite WAL**, supporting both **Mobile 1:1 Check-In** and **Hands-Free 1:N Kiosk Mode**. Proven in production on a **484 MB RAM Orange Pi Zero (32-bit ARMv7)** using only **`156 MB` total OS RAM**.

---

## Core Features

* **Dual Attendance Modes:**
  * **Mobile Web UI (`/`):** Live-camera-only 1:1 verification, JWT HS256 + `bcrypt` auth, RBAC (`ADMIN` / `EMPLOYEE`), Haversine GPS geofencing, WIB shift rules (`ON_TIME` / `LATE` / `EARLY_LEAVE`), and anti-double-tap cooldown.
  * **Kiosk Terminal (`/kiosk.html`):** Fullscreen 1:N auto-scan terminal isolated by `X-Kiosk-Key`, Top-1 vs Top-2 margin check (`AMBIGUOUS` guard), smart `AUTO` Check-In/Check-Out, audio/TTS greeting, and Screen Wake Lock.
* **Zero Model Duplication (~16.1 MB ONNX Footprint):** `SCRFD-500M` (`320x320`) + `MobileFaceNet` run inside a singleton ZeroMQ `REP` daemon (`server_face_engine.py`), loaded into RAM **only once** while stateless workers scale behind `broker.py`.
* **2-Layer Enrollment Safeguards:** Account-existence check (`ACCOUNT_NOT_FOUND`), overwrite protection (`ALREADY_ENROLLED`), and 1:N cross-user duplicate face detection (`DUPLICATE_FACE`).
* **Zero-Dependency Excel Export (`.xlsx`):** Pure-Go OOXML generator (`controller/xlsx.go`) produces a styled **3-sheet workbook** (*Daily Recap*, *Employee Summary*, *Audit Log*) in **`1.9 ms`** with no third-party Excel libraries.
* **Production Edge Operations:** `systemd` service orchestration (`absen.target`), zero-downtime SQLite WAL online backups (`deploy/backup_db.sh`), Nginx HTTPS + rate limiting (`CF-Connecting-IP`), and Cloudflare Tunnel ready.

---

## System Architecture

### 1. Component Topology

```mermaid
flowchart LR
    MOB["📱 Mobile UI (/)<br/>1:1 Check-In + Admin"]
    KSK["🖥️ Kiosk UI (/kiosk.html)<br/>1:N Auto-Scan Terminal"]
    NGX["🌐 Nginx / Cloudflare Tunnel<br/>(TLS :443, Rate Limit, Static UI)"]

    subgraph GO_EDGE["🚀 Go Backend Controller (127.0.0.1:8080)"]
        AUTH["JWT / RBAC / X-Kiosk-Key<br/>Geofence + WIB Shift Rules"]
        XLSX["Pure-Go .xlsx Report<br/>(xlsx.go / report.go)"]
        POOL["Bounded ZMQ REQ Pool<br/>Lazy Pirate Recovery"]
        AUTH --> POOL
        XLSX --> POOL
    end

    subgraph ZMQ_BROKER["⚖️ ZeroMQ Broker (broker.py)"]
        FE["ROUTER :5556"] <-->|"Fair-Queue"| BE["DEALER :5557"]
    end

    subgraph PY_WORKERS["⚙️ Python Worker Pool (worker.py)"]
        W1["Worker #1..N<br/>1:1 & 1:N Matching, Cooldown"]
    end

    DB[("💾 SQLite WAL (absen.db)<br/>accounts | face_profiles | attendance_logs")]

    subgraph PY_AI["🧠 Singleton Inference Daemon (server_face_engine.py)"]
        REP["ZMQ REP :5555"] --> ONNX["SCRFD-500M (320x320) -> 112x112 Align -> MobileFaceNet 512-d"]
    end

    MOB & KSK -->|"HTTPS"| NGX
    NGX --> AUTH
    NGX --> XLSX
    POOL -->|"Multipart [JSON, Raw JPEG]"| FE
    BE --> W1
    W1 <-->|"WAL + Vector Cache"| DB
    W1 <-->|"Lazy Pirate REQ"| REP
```

### 2. ZeroMQ Binary Request Lifecycle (`POST /api/v1/verify`)

```mermaid
sequenceDiagram
    autonumber
    actor Emp as 📱 Employee / Kiosk
    participant Go as 🚀 Go Controller (:8080)
    participant Brk as ⚖️ ZMQ Broker
    participant Wrk as ⚙️ Worker (REP)
    participant DB as 💾 SQLite WAL
    participant AI as 🧠 FaceEngine (:5555)

    Emp->>Go: POST /api/v1/verify (JWT + GPS + Live Selfie)
    Note over Go: Verify JWT, validate JPEG <= 5 MB,<br/>Haversine geofence (0.5 ms fast-fail), WIB shift eval
    Go->>Brk: ZMQ REQ Multipart [JSON Header, Raw Image Bytes]
    Brk->>Wrk: Fair-Queue DEALER -> REP
    Wrk->>DB: Read-Through Vector Cache & Cooldown Check
    Wrk->>AI: ZMQ REQ [320x320, Raw Image Bytes]
    AI-->>Wrk: JSON {status: SUCCESS, det_score, embedding[512]}
    Note over Wrk: Cosine Similarity (1:1 or 1:N + Margin Check)
    Wrk->>DB: INSERT attendance_logs (similarity, GPS, punctuality)
    Wrk-->>Brk: JSON {is_match, status, similarity_score, log_id}
    Brk-->>Go: Reply to exact REQ socket
    Go-->>Emp: HTTP 200 MATCH (+ attendance_eval & distance_meters)
```

---

## Benchmarks & Empirical Evaluation

### 1. Biometric Accuracy on LFW (`evaluation_threshold.py`, CPU `320x320`)

Evaluated across **7,701 unique LFW images** (`models/det_500m.onnx` `2.5 MB` + `models/w600k_mbf.onnx` `13.6 MB`):

| Metric | Result | Notes |
| :--- | :---: | :--- |
| **Detection Pass Rate (FTA)** | **`100.00%`** (`0.00%` FTA) | All 7,701 LFW images detected at `320x320` |
| **LFW 10-Fold CV Accuracy** | **`99.33% ± 0.32%`** | Official 6,000-pair protocol |
| **Equal Error Rate (EER)** | **`0.77%`** | Threshold `0.1738` |
| **Strict Verification (`FMR = 1e-5`)** | **`97.67%` TMR** | Calibrated over **2,000,000** impostor pairs (threshold `0.3386`) |
| **Open-Set 1:N ($N = 100$ / $500$)** | **`100.00%` / `99.72%`** Rank-1 | `97.67%` / `96.54%` TPIR @ `FPIR <= 0.1%` |
| **CPU Inference Latency (`320x320`)** | **`26.0 ms`** mean (`27.9 ms` p95) | 4.6x faster detection than `640x640` (`0.9733` cosine agreement) |

<details>
<summary><strong>Expand detailed FMR sweep & pipeline stage breakdown</strong></summary>

| Target FMR | Threshold | Actual FMR | FNMR | TMR |
| :--- | :---: | :---: | :---: | :---: |
| `1e-2` (1 in 100) | `0.1663` | `0.9983%` | `0.70%` | `99.30%` |
| `1e-3` (1 in 1,000) | `0.2271` | `0.0997%` | `0.97%` | `99.03%` |
| `1e-4` (1 in 10,000) | `0.2810` | `0.0100%` | `1.37%` | `98.63%` |
| `1e-5` (1 in 100,000) | `0.3386` | `0.0010%` | `2.33%` | `97.67%` |

**Pipeline Stage Breakdown (`sample_face.jpg`, CPU):** JPEG decode `2.27 ms` → SCRFD `320x320` **`8.54 ms`** *(vs `39.60 ms` @ `640x640`)* → 5-pt align `0.57 ms` → MobileFaceNet `20.48 ms` = **`31.87 ms`**.

</details>

### 2. Real Hardware Comparison: x86_64 CPU vs. Orange Pi Zero (`484 MB RAM`, ARMv7)

| Metric | x86_64 Laptop (CPU) | Orange Pi Zero (`armv7l`, 484 MB RAM) |
| :--- | :---: | :---: |
| **Go Controller Binary / RSS** | `12 MB` / `8.1 MB` idle (`13.7 MB` load) | **`7.4 MB`** stripped / **`11.1 MB`** RSS |
| **Python Stack RSS (Broker + Worker + Engine)** | `19.9` + `32.8` + `149.4 MB` | `13.7` + `23.4` + `131.6 MB` |
| **Total OS RAM Used (`free -m`)** | — | **`150–156 MB / 484 MB`** (`~330 MB` free, peak `34.0 °C`) |
| **Geofence Fast-Fail (`403 OUT_OF_GEOFENCE`)** | **`0.50 ms`** | **`12.0 ms`** *(zero ONNX invocation)* |
| **Warm 1:1 Check-In (`200 MATCH`)** | **`29.6 ms`** | **`1,327.9 ms`** *(~45 check-ins/min burst)* |
| **3-Sheet Excel Export (`GET /reports/export`)** | **`1.90 ms`** | Sub-50 ms pure-Go ZIP/XML generation |

---

## Project Layout

```text
face_reco_attendance/
├── controller/       # Pure-Go backend (auth, geofence, schedule, zmq_pool, xlsx, report, handlers)
├── frontend/         # Zero-dependency Mobile Web UI (index.html/app.js) & Kiosk UI (kiosk.html/js)
├── deploy/           # Nginx TLS/rate-limit configs, systemd units, SQLite WAL online backup script
├── FaceEngine.py     # SCRFD detection + 5-point alignment + MobileFaceNet 512-d extractor
├── server_face_engine.py | broker.py | worker.py | database.py   # ZeroMQ + SQLite WAL backend
├── evaluation_threshold.py   # LFW 10-fold CV, 2M-impostor FMR & Open-Set 1:N benchmark suite
└── models/           # (Git-ignored) Place InsightFace buffalo_sc det_500m.onnx & w600k_mbf.onnx
```

---

## REST API Summary (`127.0.0.1:8080`)

| Endpoint | Access | Purpose & Key Status Codes |
| :--- | :---: | :--- |
| `GET /health` | Public | End-to-end ping (`Go -> Broker -> Worker -> FaceEngine`) → `200 UP` / `503` |
| `POST /api/v1/auth/login` | Public | Issues Bearer JWT HS256 (`200`, `401`, `403`) |
| `POST /api/v1/verify` | JWT | 1:1 live check-in/out (JWT-locked `user_id`, geofence, shift, cooldown) → `200`, `403`, `422`, `429` |
| `GET /api/v1/logs/me` | JWT | Personal attendance log history |
| `GET /api/v1/kiosk/status` | `X-Kiosk-Key` | Validates kiosk key & returns WIB shift config (`200`, `401`, `503`) |
| `POST /api/v1/kiosk/attend` | `X-Kiosk-Key` | 1:N kiosk attendance (`AUTO` / `CHECK_IN` / `CHECK_OUT`, cooldown, margin) → `200`, `409`, `422`, `429` |
| `POST /api/v1/admin/users` | `ADMIN` | Creates `EMPLOYEE` / `ADMIN` account with `bcrypt` hash (`201`, `409`) |
| `POST /api/v1/enroll` | `ADMIN` | Single-photo enrollment (`201`, `404 ACCOUNT_NOT_FOUND`, `409 DUPLICATE_FACE`) |
| `GET/DELETE /api/v1/profiles/{id}` | `ADMIN` | Inspect, soft-deactivate, or hard-delete face profile (`?hard=true`) |
| `GET /api/v1/logs` | `ADMIN` | Filterable audit log feed (`?user_id=...&limit=50`) |
| `GET /api/v1/reports/export` | `ADMIN` | Downloads styled 3-sheet `.xlsx` report (`?from=YYYY-MM-DD&to=YYYY-MM-DD&user_id=...`) |

**SQLite WAL Schema (`absen.db`):** `accounts` (credentials & RBAC) · `face_profiles` (512-d `float32` BLOB) · `attendance_logs` (audit trail + JSON `extra_meta` for punctuality & GPS distance).

---

## Quick Start

### 1. Install Dependencies & Build Go Controller

```bash
git clone https://github.com/tessarwork/face_reco_attendance.git && cd face_reco_attendance

# Python backend
python3 -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt

# Build Go Controller (pure Go, no CGO)
(cd controller && go build -o absen-controller .)

# Optional: Cross-compile for 32-bit ARMv7 (Orange Pi Zero — 7.4 MB stripped)
(cd controller && GOOS=linux GOARCH=arm GOARM=7 go build -ldflags="-s -w" -o absen-controller-armv7 .)
```

Place InsightFace `buffalo_sc` models in `models/det_500m.onnx` and `models/w600k_mbf.onnx`.

### 2. Run Locally or Deploy to Linux / Orange Pi

```bash
# Quick background launch (auto-generates .env with random JWT_SECRET)
bash deploy/start_stack.sh

# Production bare-metal deployment (Nginx HTTPS + systemd auto-boot + daily SQLite WAL backup)
sudo bash deploy/nginx/setup_orangepi_nginx.sh
sudo bash deploy/systemd/install_systemd.sh
```

> To expose publicly with valid HTTPS without port forwarding or a VPS, point a **Cloudflare Tunnel** (`cloudflared`) to `https://127.0.0.1:443` (`noTLSVerify: true`). Nginx already trusts `CF-Connecting-IP` from loopback for accurate per-user rate limiting.

### 3. Tests & Operations

```bash
(cd controller && go test -v -race ./...)   # Go unit tests (Auth, RBAC, Geofence, Shift, XLSX, Kiosk)
bash deploy/backup_db.sh                   # Zero-downtime SQLite WAL online backup + integrity check
python evaluation_threshold.py --pairs-csv pairs.csv --lfw-dir lfw-deepfunneled/lfw-deepfunneled
```

---

## Roadmap

* [x] **Go Edge Controller (`controller/`):** `net/http` + pure-Go ZeroMQ pool, JWT/RBAC, Haversine geofencing, WIB shift rules, and 3-sheet pure-Go `.xlsx` reports.
* [x] **Mobile Web UI & 1:N Kiosk Mode (`frontend/`):** Zero-dependency camera-only check-in UI, Admin dashboard, and fullscreen hands-free Kiosk terminal.
* [x] **Production Edge Ops (`deploy/`):** Nginx TLS/rate limiting, `systemd` service orchestration (`absen.target`), daily SQLite WAL online backups, and Cloudflare Tunnel support.
* [ ] **Anti-Spoofing / Liveness Detection:** Passive/active presentation-attack detection prior to embedding extraction.
* [ ] **Docker Compose Stack:** Optional multi-stage container setup for cloud/VPS deployments.
