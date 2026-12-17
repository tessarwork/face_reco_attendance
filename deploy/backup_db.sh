#!/usr/bin/env bash
set -euo pipefail

# ==============================================================================
# Absen Engine - Safe SQLite WAL Online Backup Script (Zero Downtime)
# Uses Python stdlib sqlite3.Connection.backup() + PRAGMA quick_check + gzip.
# ==============================================================================

umask 077

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# Muat .env jika tersedia untuk membaca konfigurasi opsional
if [[ -f "${ROOT_DIR}/.env" ]]; then
  set -a
  # shellcheck disable=SC1091
  source "${ROOT_DIR}/.env"
  set +a
fi

DB_PATH="${1:-${DB_PATH:-${ROOT_DIR}/absen.db}}"
BACKUP_DIR="${2:-${BACKUP_DIR:-${ROOT_DIR}/backups}}"
KEEP_COUNT="${BACKUP_KEEP_COUNT:-14}"

if [[ ! -f "${DB_PATH}" ]]; then
  echo "[ERROR] File database tidak ditemukan: ${DB_PATH}" >&2
  exit 1
fi

mkdir -p "${BACKUP_DIR}"
chmod 700 "${BACKUP_DIR}"

PY_BIN="python3"
if [[ -x "${ROOT_DIR}/.venv/bin/python" ]]; then
  PY_BIN="${ROOT_DIR}/.venv/bin/python"
fi

TIMESTAMP="$(date '+%Y-%m-%d_%H%M%S')"
TMP_DB="$(mktemp "${BACKUP_DIR}/.absen_backup_${TIMESTAMP}_XXXXXX.db")"
FINAL_GZ="${BACKUP_DIR}/absen_${TIMESTAMP}.db.gz"
TMP_GZ="${FINAL_GZ}.tmp"

cleanup() {
  rm -f "${TMP_DB}" "${TMP_GZ}"
}
trap cleanup EXIT

echo "[INFO] Memulai online backup SQLite WAL: ${DB_PATH}"

"${PY_BIN}" - "${DB_PATH}" "${TMP_DB}" <<'PYEOF'
import sqlite3
import sys

src_path, dst_path = sys.argv[1], sys.argv[2]

src = sqlite3.connect(src_path, timeout=15.0)
dst = sqlite3.connect(dst_path)
try:
    with dst:
        src.backup(dst, pages=100, sleep=0.05)

    # Verifikasi integritas snapshot hasil backup sebelum dikompres
    check_rows = dst.execute("PRAGMA quick_check;").fetchall()
    if check_rows != [("ok",)]:
        raise RuntimeError(f"PRAGMA quick_check gagal: {check_rows}")

    existing = {
        row[0]
        for row in dst.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()
    }
    stats = []
    for tbl in ("accounts", "face_profiles", "attendance_logs"):
        if tbl in existing:
            cnt = dst.execute(f"SELECT COUNT(*) FROM {tbl}").fetchone()[0]
            stats.append(f"{tbl}={cnt}")
    print(f"[INFO] Integrity OK | {', '.join(stats) if stats else 'empty schema'}")
finally:
    dst.close()
    src.close()
PYEOF

gzip -9 -c "${TMP_DB}" > "${TMP_GZ}"
chmod 600 "${TMP_GZ}"
mv -f "${TMP_GZ}" "${FINAL_GZ}"

SIZE_HUMAN="$(du -h "${FINAL_GZ}" | awk '{print $1}')"
echo "[OK] Backup tersimpan: ${FINAL_GZ} (${SIZE_HUMAN})"

# Retensi berbasis jumlah file terbaru (lebih aman saat perangkat sempat mati lama)
if [[ "${KEEP_COUNT}" =~ ^[0-9]+$ ]] && (( KEEP_COUNT > 0 )); then
  mapfile -t ALL_BACKUPS < <(ls -1t "${BACKUP_DIR}"/absen_*.db.gz 2>/dev/null || true)
  TOTAL="${#ALL_BACKUPS[@]}"
  if (( TOTAL > KEEP_COUNT )); then
    REMOVED=0
    for ((i=KEEP_COUNT; i<TOTAL; i++)); do
      rm -f "${ALL_BACKUPS[$i]}"
      REMOVED=$((REMOVED + 1))
    done
    echo "[INFO] Retensi aktif (simpan ${KEEP_COUNT} terbaru): ${REMOVED} backup lama dihapus."
  fi
fi
