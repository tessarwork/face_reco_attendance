#!/usr/bin/env bash
set -euo pipefail

# Automated Nginx Reverse Proxy + Self-Signed SAN TLS Setup for Orange Pi / Debian
# Usage: sudo bash setup_orangepi_nginx.sh [--regen-cert]

if [[ "${EUID}" -ne 0 ]]; then
  echo "[ERROR] Jalankan skrip ini dengan sudo: sudo bash $0"
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REGEN_CERT="${1:-}"

echo "=== [1/5] Instalasi Nginx & OpenSSL ==="
apt-get update -qq
apt-get install -y nginx openssl

echo "=== [2/5] Menyiapkan Sertifikat SSL/TLS (SAN IP + Hostname) ==="
mkdir -p /etc/nginx/ssl
CERT_FILE="/etc/nginx/ssl/absen.crt"
KEY_FILE="/etc/nginx/ssl/absen.key"

if [[ ! -f "${CERT_FILE}" || ! -f "${KEY_FILE}" || "${REGEN_CERT}" == "--regen-cert" ]]; then
  SAN_LIST="IP:127.0.0.1,DNS:localhost,DNS:$(hostname).local"
  while read -r ip; do
    [[ -n "${ip}" ]] && SAN_LIST="${SAN_LIST},IP:${ip}"
  done < <(ip -4 -o addr show scope global | awk '{print $4}' | cut -d/ -f1)

  echo "Generating self-signed SAN cert with: ${SAN_LIST}"
  openssl req -x509 -nodes -days 365 -newkey rsa:2048 \
    -keyout "${KEY_FILE}" \
    -out "${CERT_FILE}" \
    -subj "/CN=$(hostname).local" \
    -addext "subjectAltName=${SAN_LIST}"
  chmod 600 "${KEY_FILE}"
  chmod 644 "${CERT_FILE}"
else
  echo "Sertifikat sudah ada (${CERT_FILE}), melewati pembuatan ulang."
fi

echo "=== [3/5] Menyalin Konfigurasi Nginx & Frontend Web UI ==="
mkdir -p /etc/nginx/snippets /var/www/absen
cp "${SCRIPT_DIR}/absen_proxy_params.conf" /etc/nginx/snippets/absen_proxy_params.conf
cp "${SCRIPT_DIR}/absen.conf" /etc/nginx/sites-available/absen

FRONTEND_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)/frontend"
if [[ -d "${FRONTEND_DIR}" ]]; then
  cp -r "${FRONTEND_DIR}/." /var/www/absen/
else
  cp "${SCRIPT_DIR}/index.html" /var/www/absen/index.html
fi
chmod -R a+rX /var/www/absen

echo "=== [4/5] Mengaktifkan Site 'absen' & Validasi Sintaks ==="
rm -f /etc/nginx/sites-enabled/default
ln -sf /etc/nginx/sites-available/absen /etc/nginx/sites-enabled/absen
nginx -t

echo "=== [5/5] Menyalakan & Mengaktifkan Nginx ==="
systemctl enable nginx
systemctl restart nginx

echo ""
echo "✅ NGINX REVERSE PROXY + HTTPS BERHASIL DIPASANG!"
echo "Akses dari laptop atau HP di jaringan yang sama:"
ip -4 -o addr show scope global | awk '{print $4}' | cut -d/ -f1 | while read -r ip; do
  echo "  -> https://${ip}/        (Halaman uji kamera, GPS & /health)"
  echo "  -> https://${ip}/health  (Endpoint health check API)"
done
