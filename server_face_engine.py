# -*- coding: utf-8 -*-
"""server_face_engine.py: ZeroMQ Server Daemon untuk FaceEngine."""

import os
import sys
import json
import signal
import logging
import argparse
from typing import Tuple

import zmq
from FaceEngine import FaceEngine, EngineStatus

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [%(levelname)s] [%(name)s] %(message)s",
)
logger = logging.getLogger("ServerFaceEngine")


class FaceEngineServer:
    def __init__(
        self,
        det_model: str = "models/det_500m.onnx",
        rec_model: str = "models/w600k_mbf.onnx",
        host: str = "0.0.0.0",
        port: int = 5555,
        ipc_path: str = "/tmp/face_engine.ipc",
        use_ipc: bool = False,
    ):
        self.det_model = det_model
        self.rec_model = rec_model
        self.host = host
        self.port = port
        self.ipc_path = ipc_path
        self.use_ipc = use_ipc
        self.running = False

        # 1. Inisialisasi Model AI (HANYA SEKALI)
        logger.info("Memuat FaceEngine ke memori...")
        self.engine = FaceEngine(
            det_model=self.det_model,
            rec_model=self.rec_model,
        )

        # 2. Inisialisasi ZeroMQ
        self.context = zmq.Context()
        self.socket = self.context.socket(zmq.REP)

        # Bind ke TCP dan/atau IPC socket
        self.bind_address = (
            f"ipc://{self.ipc_path}"
            if self.use_ipc
            else f"tcp://{self.host}:{self.port}"
        )
        self.socket.bind(self.bind_address)
        logger.info(f"ZeroMQ Socket aktif dan mendengarkan di: {self.bind_address}")

        # Setup graceful shutdown
        signal.signal(signal.SIGINT, self._handle_signal)
        signal.signal(signal.SIGTERM, self._handle_signal)

    def _handle_signal(self, signum, frame):
        logger.info("Menerima sinyal stop. Menghentikan server secara aman...")
        self.running = False

    def _parse_request(self, frames: list) -> Tuple[dict, bytes]:
        """
        Mendukung dua skema pengiriman dari klien:
        1. Single frame JSON (misal action: ping).
        2. Single frame: Raw image bytes (menggunakan opsi default).
        3. Multipart [Header JSON, Image Bytes]: Mengirimkan opsi tambahan (allow_multiple, dll).
        """
        if len(frames) == 1:
            data = frames[0]
            # Cek apakah single frame adalah JSON command (misal ping)
            if data.startswith(b"{") and data.endswith(b"}"):
                try:
                    header = json.loads(data.decode("utf-8"))
                    return header, b""
                except Exception:
                    pass
            # Default: raw image bytes
            return {}, data

        try:
            header = json.loads(frames[0].decode("utf-8"))
        except Exception:
            header = {}
        image_bytes = frames[-1]
        return header, image_bytes

    def start(self):
        self.running = True
        logger.info("Server siap melayani request inferensi dari Controller / Worker.")

        # Timeout 500ms agar server tetap responsif terhadap sinyal Ctrl+C
        self.socket.setsockopt(zmq.RCVTIMEO, 500)

        while self.running:
            try:
                frames = self.socket.recv_multipart()
            except zmq.Again:
                # Timeout tercapai tanpa ada request masuk, ulangi loop
                continue
            except Exception as e:
                if not self.running:
                    break
                logger.error(f"Error saat menerima pesan: {e}")
                continue

            try:
                header, image_bytes = self._parse_request(frames)

                # 1. Fitur Health Check (Ping)
                if header.get("action") == "ping":
                    self.socket.send_json(
                        {
                            "status": "PONG",
                            "message": "Face Engine is alive and ready",
                        }
                    )
                    continue

                if not image_bytes:
                    self.socket.send_json(
                        {
                            "status": EngineStatus.ERROR.value,
                            "message": "Data gambar kosong (empty bytes)",
                        }
                    )
                    continue

                # 2. Parameter dari request
                allow_multiple = bool(header.get("allow_multiple", False))
                input_size = tuple(header.get("input_size", (320, 320)))

                # 3. Proses ekstraksi wajah via FaceEngine
                result = self.engine.process(
                    image_input=image_bytes,
                    input_size=input_size,
                    allow_multiple=allow_multiple,
                )

                # 4. Siapkan response JSON
                response = {
                    "status": result.status.value,
                    "message": result.message,
                    "det_score": result.det_score,
                    "bbox": result.bbox,
                    "latency_ms": round(result.latency_ms, 2),
                    "embedding": (
                        result.embedding.tolist()
                        if result.embedding is not None
                        else None
                    ),
                }

                logger.info(
                    f"Request diproses -> Status: {response['status']} | "
                    f"Latency: {response['latency_ms']} ms | DetScore: {response['det_score']:.2f}"
                )

                self.socket.send_json(response)

            except Exception as e:
                logger.error(
                    f"Terjadi error saat menangani request: {e}", exc_info=True
                )
                self.socket.send_json(
                    {
                        "status": EngineStatus.ERROR.value,
                        "message": f"Server error: {str(e)}",
                        "embedding": None,
                    }
                )

        # Cleanup saat stop
        self._cleanup()

    def _cleanup(self):
        logger.info("Membersihkan socket dan resource ZeroMQ...")
        try:
            self.socket.close(linger=0)
            self.context.term()
            if self.use_ipc and os.path.exists(self.ipc_path):
                os.remove(self.ipc_path)
        except Exception as e:
            logger.warning(f"Error saat cleanup: {e}")
        logger.info("Server FaceEngine telah berhenti.")


def main():
    parser = argparse.ArgumentParser(
        description="ZeroMQ Server Daemon untuk FaceEngine"
    )
    parser.add_argument(
        "--host", type=str, default="0.0.0.0", help="Host IP binding (default: 0.0.0.0)"
    )
    parser.add_argument(
        "--port", type=int, default=5555, help="Port binding (default: 5555)"
    )
    parser.add_argument(
        "--ipc",
        action="store_true",
        help="Gunakan Unix Domain Socket IPC (/tmp/face_engine.ipc)",
    )
    parser.add_argument(
        "--det-model", type=str, default="models/det_500m.onnx", help="Path model SCRFD"
    )
    parser.add_argument(
        "--rec-model",
        type=str,
        default="models/w600k_mbf.onnx",
        help="Path model MobileFaceNet",
    )

    args = parser.parse_args()

    server = FaceEngineServer(
        det_model=args.det_model,
        rec_model=args.rec_model,
        host=args.host,
        port=args.port,
        use_ipc=args.ipc,
    )
    server.start()


if __name__ == "__main__":
    main()
