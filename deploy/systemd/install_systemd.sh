#!/usr/bin/env bash
set -euo pipefail

# ==============================================================================
# Absen Engine - Automated systemd Service & SQLite Backup Timer Installer
# Target: Orange Pi Zero / Debian / Ubuntu Linux (Bare-Metal)
# Usage:  sudo bash deploy/systemd/install_systemd.sh [--workers 1]
# ==============================================================================

if [[ "${EUID}" -ne 0 ]]; then
  echo "[ERROR] Jalankan skrip ini dengan sudo: sudo bash $0" >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

WORKERS_ARG=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --workers)
      WORKERS_ARG="${2:-}"
      shift 2
      ;;
    *)
      echo "[ERROR] Argumen tidak dikenal: $1" >&2
      echo "Usage: sudo bash $0 [--workers N]" >&2
      exit 1
      ;;
  esac
done

APP_USER="$(stat -c '%U' "${APP_DIR}")"
APP_GROUP="$(stat -c '%G' "${APP_DIR}")"
if [[ "${APP_USER}" == "root" && -n "${SUDO_USER:-}" && "${SUDO_USER}" != "root" ]]; then
  APP_USER="${SUDO_USER}"
  APP_GROUP="$(id -gn "${APP_USER}")"
fi

echo "=== [1/6] Deteksi Environment ==="
echo "  Project Dir : ${APP_DIR}"
echo "  Service User: ${APP_USER}:${APP_GROUP}"

if [[ ! -x "${APP_DIR}/controller/absen-controller" ]]; then
  echo "[ERROR] Binary Go Controller tidak ditemukan atau tidak executable: ${APP_DIR}/controller/absen-controller" >&2
  exit 1
fi

PYTHON_BIN="/usr/bin/python3"
if [[ -x "${APP_DIR}/.venv/bin/python" ]] && "${APP_DIR}/.venv/bin/python" -c "import zmq, numpy, cv2, onnxruntime" >/dev/null 2>&1; then
  PYTHON_BIN="${APP_DIR}/.venv/bin/python"
elif ! "${PYTHON_BIN}" -c "import zmq, numpy, cv2, onnxruntime" >/dev/null 2>&1; then
  echo "[ERROR] Dependensi Python (zmq, numpy, cv2, onnxruntime) tidak ditemukan di ${PYTHON_BIN} maupun .venv" >&2
  exit 1
fi
echo "  Python Bin  : ${PYTHON_BIN}"

echo "=== [2/6] Memastikan File .env Tersedia ==="
if [[ ! -f "${APP_DIR}/.env" ]]; then
  RAND_SECRET="$(openssl rand -hex 24 2>/dev/null || "${PYTHON_BIN}" -c 'import secrets; print(secrets.token_hex(24))')"
  cat <<EOF > "${APP_DIR}/.env"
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
BACKUP_KEEP_COUNT=14
EOF
  chown "${APP_USER}:${APP_GROUP}" "${APP_DIR}/.env"
  chmod 600 "${APP_DIR}/.env"
  echo "  [OK] .env baru dibuat (permissions 600)."
else
  echo "  [OK] Menggunakan .env yang sudah ada: ${APP_DIR}/.env"
fi

# Tentukan jumlah worker (prioritas: --workers > WORKERS di .env > default 1)
NUM_WORKERS="${WORKERS_ARG}"
if [[ -z "${NUM_WORKERS}" ]]; then
  ENV_WORKERS="$(grep -E '^WORKERS=' "${APP_DIR}/.env" | tail -n1 | cut -d= -f2- | tr -d '"' | tr -d "'" || true)"
  NUM_WORKERS="${ENV_WORKERS:-1}"
fi
if ! [[ "${NUM_WORKERS}" =~ ^[1-9][0-9]*$ ]]; then
  echo "[ERROR] Nilai workers harus bilangan bulat >= 1 (dapat: '${NUM_WORKERS}')" >&2
  exit 1
fi
echo "  Worker Count: ${NUM_WORKERS}"

echo "=== [3/6] Menghentikan Proses Legacy (nohup) Jika Ada ==="
if [[ -f "${APP_DIR}/deploy/stop_stack.sh" ]]; then
  bash "${APP_DIR}/deploy/stop_stack.sh" || true
  sleep 1
fi
chmod +x "${APP_DIR}/deploy/backup_db.sh"

echo "=== [4/6] Memasang Unit systemd ke /etc/systemd/system/ ==="
UNIT_FILES=(
  "absen.target"
  "absen-engine.service"
  "absen-broker.service"
  "absen-worker@.service"
  "absen-controller.service"
  "absen-backup.service"
  "absen-backup.timer"
)

for unit in "${UNIT_FILES[@]}"; do
  sed \
    -e "s|__APP_USER__|${APP_USER}|g" \
    -e "s|__APP_GROUP__|${APP_GROUP}|g" \
    -e "s|__APP_DIR__|${APP_DIR}|g" \
    -e "s|__PYTHON_BIN__|${PYTHON_BIN}|g" \
    "${SCRIPT_DIR}/${unit}" > "/etc/systemd/system/${unit}"
  chmod 644 "/etc/systemd/system/${unit}"
  echo "  -> Installed /etc/systemd/system/${unit}"
done

echo "=== [5/6] Mengaktifkan & Menyalakan absen.target + absen-backup.timer ==="
systemctl daemon-reload
systemctl enable absen.target absen-engine.service absen-broker.service absen-controller.service absen-backup.timer

for ((i=1; i<=NUM_WORKERS; i++)); do
  systemctl enable "absen-worker@${i}.service"
done

systemctl restart absen.target
systemctl restart absen-backup.timer

echo "=== [6/6] Verifikasi Startup & Health Check (/health) ==="
HEALTH_OK=0
for attempt in $(seq 1 35); do
  if resp="$(curl -sf --max-time 2 http://127.0.0.1:8080/health 2>/dev/null)" && echo "${resp}" | grep -q '"status":"UP"'; then
    echo "  [OK] Health UP pada detik ke-${attempt}: ${resp}"
    HEALTH_OK=1
    break
  fi
  sleep 1
done

if [[ "${HEALTH_OK}" -ne 1 ]]; then
  echo "  [WARN] /health belum merespon UP dalam 35 detik. Cek status & log:"
  systemctl --no-pager status absen-engine absen-broker "absen-worker@1" absen-controller || true
  exit 1
fi

echo ""
echo "✅ SYSTEMD STACK & BACKUP TIMER BERHASIL DIPASANG!"
echo "Perintah operasional penting:"
echo "  - Cek status stack    : systemctl status absen-engine absen-broker absen-worker@1 absen-controller"
echo "  - Restart semua       : sudo systemctl restart absen.target"
echo "  - Lihat log live      : journalctl -u 'absen-*' -f"
echo "  - Tes backup manual   : sudo systemctl start absen-backup.service && journalctl -u absen-backup -n 20"
echo "  - Cek jadwal timer    : systemctl list-timers absen-backup.timer"
