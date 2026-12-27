#!/usr/bin/env bash
set -euo pipefail

# Menyalakan seluruh stack Absen Engine (FaceEngine + Broker + Worker + Go Controller) di background.
# Konfigurasi dibaca dari file .env di root project (dibuat otomatis jika belum ada).

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

LOG_DIR="${ROOT_DIR}/logs"
mkdir -p "${LOG_DIR}"

# Buat .env lokal otomatis jika belum ada (JWT_SECRET acak, tidak ikut ter-commit)
if [[ ! -f "${ROOT_DIR}/.env" ]]; then
  RAND_SECRET="$(openssl rand -hex 24 2>/dev/null || python3 -c 'import secrets; print(secrets.token_hex(24))')"
  cat <<EOF > "${ROOT_DIR}/.env"
JWT_SECRET="${RAND_SECRET}"
BOOTSTRAP_ADMIN_ID="ADMIN-001"
BOOTSTRAP_ADMIN_NAME="System Administrator"
BOOTSTRAP_ADMIN_PASSWORD="adminpass123"
WORKERS=1
THRESHOLD=0.35
DUPLICATE_THRESHOLD=0.50
IDENTIFY_THRESHOLD=0.45
IDENTIFY_MARGIN=0.05
KIOSK_API_KEY=""
KIOSK_COOLDOWN_SEC=120
GEOFENCE_ENABLED=false
OFFICE_LAT=-6.2088
OFFICE_LNG=106.8456
OFFICE_RADIUS_METERS=100
WORK_START=08:00
WORK_END=17:00
LATE_TOLERANCE_MIN=15
DEFAULT_COOLDOWN_SEC=60
ZMQ_POOL_SIZE=4
ZMQ_TIMEOUT_SEC=30
EOF
  chmod 600 "${ROOT_DIR}/.env"
  echo "[INFO] File .env baru dibuat di ${ROOT_DIR}/.env (silakan ubah password admin & koordinat kantor)."
fi

set -a
# shellcheck disable=SC1091
source "${ROOT_DIR}/.env"
set +a

PY_BIN="python3"
if [[ -x "${ROOT_DIR}/.venv/bin/python" ]] && "${ROOT_DIR}/.venv/bin/python" -c "import zmq, numpy, cv2, onnxruntime" >/dev/null 2>&1; then
  PY_BIN="${ROOT_DIR}/.venv/bin/python"
fi

# Hentikan instance lama jika masih berjalan
bash "${ROOT_DIR}/deploy/stop_stack.sh" >/dev/null 2>&1 || true

echo "=== Menyalakan Absen Engine Stack (${ROOT_DIR}) ==="

nohup "${PY_BIN}" "${ROOT_DIR}/server_face_engine.py" --port 5555 \
  </dev/null >>"${LOG_DIR}/face_engine.log" 2>&1 &
echo $! > "${LOG_DIR}/face_engine.pid"

nohup "${PY_BIN}" "${ROOT_DIR}/broker.py" --frontend tcp://0.0.0.0:5556 --backend tcp://0.0.0.0:5557 \
  </dev/null >>"${LOG_DIR}/broker.log" 2>&1 &
echo $! > "${LOG_DIR}/broker.pid"

NUM_WORKERS="${WORKERS:-1}"
for ((i=1; i<=NUM_WORKERS; i++)); do
  nohup "${PY_BIN}" "${ROOT_DIR}/worker.py" \
    --worker-id "worker-${i}" \
    --db "${ROOT_DIR}/absen.db" \
    --threshold "${THRESHOLD:-0.35}" \
    --duplicate-threshold "${DUPLICATE_THRESHOLD:-0.50}" \
    --identify-threshold "${IDENTIFY_THRESHOLD:-0.45}" \
    --identify-margin "${IDENTIFY_MARGIN:-0.05}" \
    </dev/null >>"${LOG_DIR}/worker-${i}.log" 2>&1 &
  echo $! > "${LOG_DIR}/worker-${i}.pid"
done

nohup "${ROOT_DIR}/controller/absen-controller" \
  --addr 127.0.0.1:8080 \
  --broker tcp://127.0.0.1:5556 \
  </dev/null >>"${LOG_DIR}/controller.log" 2>&1 &
echo $! > "${LOG_DIR}/controller.pid"

echo "[OK] Semua service dijalankan di background. Log tersimpan di: ${LOG_DIR}/"
echo "     Tunggu ~10-15 detik di ARMv7 hingga model ONNX selesai dimuat, lalu cek /health."
