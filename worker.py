# -*- coding: utf-8 -*-
"""worker.py: Scalable Attendance Worker (Business Logic, Matching, & SQLite WAL Logger)."""

import os
import json
import time
import signal
import logging
import argparse
from datetime import datetime
from typing import Optional, List, Dict, Any, Tuple

import numpy as np
import zmq

from database import AttendanceDB, WIB

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [%(levelname)s] [%(name)s] %(message)s",
)


class FaceEngineClient:
    """
    ZeroMQ Client untuk berkomunikasi dengan server_face_engine.py.
    Dilengkapi Lazy Pirate Pattern (otomatis reset socket jika terjadi timeout).
    """

    def __init__(
        self,
        engine_addr: str = "tcp://127.0.0.1:5555",
        timeout_ms: int = 5000,
        max_retries: int = 1,
    ):
        self.engine_addr = engine_addr
        self.timeout_ms = timeout_ms
        self.max_retries = max_retries
        self.context = zmq.Context.instance()
        self.socket: Optional[zmq.Socket] = None
        self.logger = logging.getLogger("FaceEngineClient")
        self._connect()

    def _connect(self):
        if self.socket is not None:
            try:
                self.socket.close(linger=0)
            except Exception:
                pass
        self.socket = self.context.socket(zmq.REQ)
        self.socket.setsockopt(zmq.RCVTIMEO, self.timeout_ms)
        self.socket.setsockopt(zmq.SNDTIMEO, self.timeout_ms)
        self.socket.connect(self.engine_addr)

    def _send_and_recv(self, frames: List[bytes]) -> Dict[str, Any]:
        last_err = None
        for attempt in range(self.max_retries + 1):
            try:
                assert self.socket is not None
                self.socket.send_multipart(frames)
                resp = self.socket.recv_json()
                return resp
            except zmq.Again:
                last_err = f"Timeout menunggu respon FaceEngine ({self.timeout_ms} ms)"
                self.logger.warning(
                    f"{last_err} [percobaan {attempt + 1}] - mereset socket..."
                )
                self._connect()
            except zmq.ZMQError as e:
                last_err = f"ZMQ error saat menghubungi FaceEngine: {e}"
                self.logger.warning(
                    f"{last_err} [percobaan {attempt + 1}] - mereset socket..."
                )
                self._connect()

        return {
            "status": "ENGINE_UNAVAILABLE",
            "message": last_err or "Gagal menghubungi Inference Engine",
            "embedding": None,
            "det_score": 0.0,
            "latency_ms": 0.0,
        }

    def ping(self) -> bool:
        resp = self._send_and_recv([json.dumps({"action": "ping"}).encode("utf-8")])
        return resp.get("status") == "PONG"

    def extract_embedding(
        self,
        image_bytes: bytes,
        input_size: Tuple[int, int] = (320, 320),
        allow_multiple: bool = False,
    ) -> Dict[str, Any]:
        header = json.dumps(
            {
                "input_size": list(input_size),
                "allow_multiple": allow_multiple,
            }
        ).encode("utf-8")
        return self._send_and_recv([header, image_bytes])

    def close(self):
        if self.socket is not None:
            try:
                self.socket.close(linger=0)
            except Exception:
                pass
            self.socket = None


class AttendanceWorker:
    """
    Orkestrator logika bisnis absensi:
    - Menerima request dari Controller (via Broker ZMQ)
    - Mengakses SQLite DB (WAL Mode) & Read-Through Cache
    - Mengirim image ke FaceEngine via ZMQ
    - Menghitung Cosine Similarity & mencatat hasil ke attendance_logs
    """

    def __init__(
        self,
        worker_id: str = "worker-1",
        db_path: str = "absen.db",
        engine_addr: str = "tcp://127.0.0.1:5555",
        default_threshold: float = 0.60,
        default_duplicate_threshold: float = 0.80,
        default_identify_threshold: float = 0.45,
        default_identify_margin: float = 0.05,
        default_input_size: Tuple[int, int] = (320, 320),
    ):
        self.worker_id = worker_id
        self.default_threshold = default_threshold
        self.default_duplicate_threshold = default_duplicate_threshold
        self.default_identify_threshold = default_identify_threshold
        self.default_identify_margin = default_identify_margin
        self.default_input_size = default_input_size
        self.logger = logging.getLogger(f"Worker[{worker_id}]")

        self.db = AttendanceDB(db_path=db_path)
        self.engine_client = FaceEngineClient(engine_addr=engine_addr)
        self.logger.info(
            f"Worker siap | DB: {db_path} | Engine: {engine_addr} | "
            f"InputSize: {default_input_size} | Threshold: {default_threshold} | "
            f"DuplicateThresh: {default_duplicate_threshold} | "
            f"IdentifyThresh: {default_identify_threshold} | "
            f"IdentifyMargin: {default_identify_margin}"
        )

    @staticmethod
    def compute_similarity(vec1: np.ndarray, vec2: np.ndarray) -> float:
        """Menghitung Cosine Similarity antara dua vektor embedding (-1 s/d 1)."""
        v1 = np.asarray(vec1, dtype=np.float32).flatten()
        v2 = np.asarray(vec2, dtype=np.float32).flatten()

        n1 = np.linalg.norm(v1)
        n2 = np.linalg.norm(v2)
        if n1 == 0.0 or n2 == 0.0:
            return 0.0

        return float(np.dot(v1 / n1, v2 / n2))

    def handle_request(
        self, header: Dict[str, Any], image_frames: List[bytes]
    ) -> Dict[str, Any]:
        action = str(header.get("action", "")).lower().strip()

        if action == "ping":
            return self._handle_ping()
        elif action == "enroll":
            return self._handle_enroll(header, image_frames)
        elif action == "verify":
            return self._handle_verify(header, image_frames)
        elif action == "identify":
            return self._handle_identify(header, image_frames)
        elif action == "get_profile":
            return self._handle_get_profile(header)
        elif action == "deactivate_profile":
            return self._handle_deactivate_profile(header)
        elif action == "delete_profile":
            return self._handle_delete_profile(header)
        elif action == "get_logs":
            return self._handle_get_logs(header)
        elif action == "create_account":
            return self._handle_create_acc(header)
        elif action == "get_account":
            return self._handle_get_acc(header)
        else:
            return {
                "success": False,
                "status": "INVALID_ACTION",
                "message": f"Action '{action}' tidak dikenal",
                "worker_id": self.worker_id,
            }

    def _handle_ping(self) -> Dict[str, Any]:
        engine_alive = self.engine_client.ping()
        return {
            "success": True,
            "status": "ALIVE",
            "worker_id": self.worker_id,
            "face_engine": "ALIVE" if engine_alive else "UNREACHABLE",
            "message": "Worker siap melayani request",
        }

    def _handle_enroll(
        self, header: Dict[str, Any], image_frames: List[bytes]
    ) -> Dict[str, Any]:
        t_start = time.perf_counter()
        request_id = header.get("request_id")
        user_id = str(header.get("user_id", "")).strip()
        full_name = str(header.get("full_name", "")).strip()
        overwrite = bool(header.get("overwrite", False))
        check_duplicate = bool(header.get("check_duplicate", True))
        require_account = bool(header.get("require_account", True))
        dup_thresh = float(
            header.get("duplicate_threshold", self.default_duplicate_threshold)
        )
        input_size = tuple(header.get("input_size", self.default_input_size))

        if not user_id:
            return {
                "success": False,
                "request_id": request_id,
                "status": "INVALID_REQUEST",
                "message": "Field 'user_id' wajib diisi",
                "worker_id": self.worker_id,
            }

        if len(image_frames) != 1:
            return {
                "success": False,
                "request_id": request_id,
                "user_id": user_id,
                "status": "INVALID_REQUEST",
                "message": "Enrollment wajib mengirimkan tepat 1 foto wajah",
                "worker_id": self.worker_id,
            }

        # 0. Validasi eksistensi akun di tabel accounts (cegah salah ketik user_id)
        if require_account:
            account = self.db.get_acc(user_id)
            if account is None:
                total_ms = round((time.perf_counter() - t_start) * 1000, 2)
                log_id = self.db.insert_log(
                    user_id=user_id,
                    action="ENROLL",
                    status="ACCOUNT_NOT_FOUND",
                    request_id=request_id,
                    latency_ms=total_ms,
                    latitude=header.get("latitude"),
                    longitude=header.get("longitude"),
                    device_info=header.get("device_info"),
                    extra_meta=header.get("extra_meta"),
                )
                return {
                    "success": False,
                    "request_id": request_id,
                    "user_id": user_id,
                    "status": "ACCOUNT_NOT_FOUND",
                    "log_id": log_id,
                    "latency_ms": total_ms,
                    "worker_id": self.worker_id,
                    "message": f"Akun '{user_id}' belum terdaftar. Buat akun terlebih dahulu (perhatikan huruf besar/kecil).",
                }
            if not full_name and account.full_name:
                full_name = account.full_name

        # 1. Cek apakah user_id sudah pernah terdaftar (cegah overwrite tanpa izin)
        existing = self.db.get_profile(user_id)
        if existing is not None and not overwrite:
            total_ms = round((time.perf_counter() - t_start) * 1000, 2)
            log_id = self.db.insert_log(
                user_id=user_id,
                action="ENROLL",
                status="ALREADY_ENROLLED",
                request_id=request_id,
                latency_ms=total_ms,
                latitude=header.get("latitude"),
                longitude=header.get("longitude"),
                device_info=header.get("device_info"),
                extra_meta=header.get("extra_meta"),
            )
            return {
                "success": False,
                "request_id": request_id,
                "user_id": user_id,
                "status": "ALREADY_ENROLLED",
                "log_id": log_id,
                "latency_ms": total_ms,
                "worker_id": self.worker_id,
                "message": f"User '{user_id}' sudah terdaftar. Kirim overwrite=true jika ingin memperbarui wajah.",
            }

        # 2. Ekstraksi embedding dari 1 foto wajah via server_face_engine
        eng_resp = self.engine_client.extract_embedding(
            image_frames[0], input_size=input_size, allow_multiple=False
        )
        eng_status = eng_resp.get("status", "ERROR")
        det_score = float(eng_resp.get("det_score", 0.0))

        if eng_status != "SUCCESS" or not eng_resp.get("embedding"):
            total_ms = round((time.perf_counter() - t_start) * 1000, 2)
            msg = f"Foto gagal diproses: {eng_resp.get('message', eng_status)}"
            log_id = self.db.insert_log(
                user_id=user_id,
                action="ENROLL",
                status=eng_status,
                request_id=request_id,
                det_score=det_score,
                latency_ms=total_ms,
                latitude=header.get("latitude"),
                longitude=header.get("longitude"),
                device_info=header.get("device_info"),
                extra_meta=header.get("extra_meta"),
            )
            return {
                "success": False,
                "request_id": request_id,
                "user_id": user_id,
                "status": eng_status,
                "det_score": det_score,
                "log_id": log_id,
                "latency_ms": total_ms,
                "worker_id": self.worker_id,
                "message": msg,
            }

        vec_new = np.array(eng_resp["embedding"], dtype=np.float32)
        norm = np.linalg.norm(vec_new)
        if norm > 0:
            vec_new = vec_new / norm

        # 3. Verifikasi Duplikasi Biometrik: pastikan wajah ini belum dipakai user lain
        if check_duplicate:
            other_profiles = []
            for p in self.db.get_all_active_profiles():
                if p.user_id != user_id:
                    other_profiles.append(p)
            if other_profiles:
                emb_matrix = np.stack([p.embedding for p in other_profiles], axis=0)
                scores = np.dot(emb_matrix, vec_new)
                max_idx = int(np.argmax(scores))
                max_score = float(scores[max_idx])

                if max_score >= dup_thresh:
                    conflict_user = other_profiles[max_idx]
                    total_ms = round((time.perf_counter() - t_start) * 1000, 2)
                    meta = dict(header.get("extra_meta") or {})
                    meta["conflict_user_id"] = conflict_user.user_id
                    log_id = self.db.insert_log(
                        user_id=user_id,
                        action="ENROLL",
                        status="DUPLICATE_FACE",
                        request_id=request_id,
                        similarity_score=round(max_score, 4),
                        threshold_used=dup_thresh,
                        det_score=det_score,
                        latency_ms=total_ms,
                        latitude=header.get("latitude"),
                        longitude=header.get("longitude"),
                        device_info=header.get("device_info"),
                        snapshot_path=header.get("snapshot_path"),
                        extra_meta=meta,
                    )
                    return {
                        "success": False,
                        "request_id": request_id,
                        "user_id": user_id,
                        "status": "DUPLICATE_FACE",
                        "conflict_user_id": conflict_user.user_id,
                        "conflict_full_name": conflict_user.full_name,
                        "similarity_score": round(max_score, 4),
                        "threshold_used": dup_thresh,
                        "det_score": round(det_score, 4),
                        "log_id": log_id,
                        "latency_ms": total_ms,
                        "worker_id": self.worker_id,
                        "message": (
                            f"Wajah ini terdeteksi sudah terdaftar pada akun lain "
                            f"({conflict_user.user_id})"
                        ),
                    }

        # 4. Simpan ke database
        profile = self.db.upsert_profile(
            user_id=user_id,
            embedding=vec_new,
            full_name=full_name,
            is_active=True,
        )

        total_ms = round((time.perf_counter() - t_start) * 1000, 2)
        log_status = "UPDATED" if existing is not None else "SUCCESS"
        log_id = self.db.insert_log(
            user_id=user_id,
            action="ENROLL",
            status=log_status,
            request_id=request_id,
            det_score=det_score,
            latency_ms=total_ms,
            latitude=header.get("latitude"),
            longitude=header.get("longitude"),
            device_info=header.get("device_info"),
            snapshot_path=header.get("snapshot_path"),
            extra_meta=header.get("extra_meta"),
        )

        return {
            "success": True,
            "request_id": request_id,
            "user_id": profile.user_id,
            "full_name": profile.full_name,
            "status": "ENROLLED",
            "is_overwrite": existing is not None,
            "det_score": round(det_score, 4),
            "engine_latency_ms": eng_resp.get("latency_ms", 0.0),
            "latency_ms": total_ms,
            "log_id": log_id,
            "updated_at": profile.updated_at,
            "worker_id": self.worker_id,
            "message": (
                "Foto wajah berhasil diperbarui"
                if existing is not None
                else "Pendaftaran wajah berhasil"
            ),
        }

    def _handle_verify(
        self, header: Dict[str, Any], image_frames: List[bytes]
    ) -> Dict[str, Any]:
        t_start = time.perf_counter()
        request_id = header.get("request_id")
        user_id = str(header.get("user_id", "")).strip()
        check_type = str(header.get("check_type", "CHECK_IN")).upper().strip()
        threshold = float(header.get("threshold", self.default_threshold))
        cooldown_sec = int(header.get("cooldown_seconds", 0))
        input_size = tuple(header.get("input_size", self.default_input_size))

        if not user_id:
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "status": "INVALID_REQUEST",
                "message": "Field 'user_id' wajib diisi untuk verifikasi 1:1",
                "worker_id": self.worker_id,
            }

        if not image_frames:
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "user_id": user_id,
                "status": "INVALID_REQUEST",
                "message": "Gambar selfie wajib dikirim",
                "worker_id": self.worker_id,
            }

        # 1. Fast-Fail: Cek profil di DB/Cache SEBELUM panggil Inference Engine
        profile = self.db.get_profile(user_id)
        if profile is None:
            total_ms = round((time.perf_counter() - t_start) * 1000, 2)
            log_id = self.db.insert_log(
                user_id=user_id,
                action=check_type,
                status="USER_NOT_FOUND",
                request_id=request_id,
                threshold_used=threshold,
                latency_ms=total_ms,
                latitude=header.get("latitude"),
                longitude=header.get("longitude"),
                device_info=header.get("device_info"),
                extra_meta=header.get("extra_meta"),
            )
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "user_id": user_id,
                "action": check_type,
                "status": "USER_NOT_FOUND",
                "log_id": log_id,
                "latency_ms": total_ms,
                "worker_id": self.worker_id,
                "message": f"Wajah user '{user_id}' belum terdaftar di sistem",
            }

        if not profile.is_active:
            total_ms = round((time.perf_counter() - t_start) * 1000, 2)
            log_id = self.db.insert_log(
                user_id=user_id,
                action=check_type,
                status="USER_INACTIVE",
                request_id=request_id,
                threshold_used=threshold,
                latency_ms=total_ms,
                latitude=header.get("latitude"),
                longitude=header.get("longitude"),
                device_info=header.get("device_info"),
                extra_meta=header.get("extra_meta"),
            )
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "user_id": user_id,
                "action": check_type,
                "status": "USER_INACTIVE",
                "log_id": log_id,
                "latency_ms": total_ms,
                "worker_id": self.worker_id,
                "message": f"Profil user '{user_id}' berstatus non-aktif",
            }

        # 2. Cek Cooldown (jika diaktifkan > 0 detik)
        if cooldown_sec > 0:
            last_match = self.db.get_last_match_timestamp(user_id, check_type)
            if last_match is not None:
                elapsed = (datetime.now(WIB) - last_match).total_seconds()
                if elapsed < cooldown_sec:
                    sisa = int(cooldown_sec - elapsed)
                    total_ms = round((time.perf_counter() - t_start) * 1000, 2)
                    log_id = self.db.insert_log(
                        user_id=user_id,
                        action=check_type,
                        status="COOLDOWN",
                        request_id=request_id,
                        threshold_used=threshold,
                        latency_ms=total_ms,
                        latitude=header.get("latitude"),
                        longitude=header.get("longitude"),
                        device_info=header.get("device_info"),
                        extra_meta=header.get("extra_meta"),
                    )
                    return {
                        "success": False,
                        "is_match": False,
                        "request_id": request_id,
                        "user_id": user_id,
                        "action": check_type,
                        "status": "COOLDOWN",
                        "log_id": log_id,
                        "latency_ms": total_ms,
                        "worker_id": self.worker_id,
                        "message": f"User baru saja melakukan {check_type}. Coba lagi dalam {sisa} detik.",
                    }

        # 3. Ekstraksi embedding via server_face_engine (ZMQ)
        eng_resp = self.engine_client.extract_embedding(
            image_frames[0], input_size=input_size, allow_multiple=False
        )
        eng_status = eng_resp.get("status", "ERROR")
        det_score = float(eng_resp.get("det_score", 0.0))

        if eng_status != "SUCCESS" or not eng_resp.get("embedding"):
            total_ms = round((time.perf_counter() - t_start) * 1000, 2)
            log_id = self.db.insert_log(
                user_id=user_id,
                action=check_type,
                status=eng_status,
                request_id=request_id,
                threshold_used=threshold,
                det_score=det_score,
                latency_ms=total_ms,
                latitude=header.get("latitude"),
                longitude=header.get("longitude"),
                device_info=header.get("device_info"),
                snapshot_path=header.get("snapshot_path"),
                extra_meta=header.get("extra_meta"),
            )
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "user_id": user_id,
                "action": check_type,
                "status": eng_status,
                "det_score": det_score,
                "engine_latency_ms": eng_resp.get("latency_ms", 0.0),
                "latency_ms": total_ms,
                "log_id": log_id,
                "worker_id": self.worker_id,
                "message": eng_resp.get("message", "Gagal memproses wajah"),
            }

        # 4. Hitung Cosine Similarity 1:1
        vec_new = np.array(eng_resp["embedding"], dtype=np.float32)
        similarity = self.compute_similarity(vec_new, profile.embedding)
        is_match = bool(similarity >= threshold)
        final_status = "MATCH" if is_match else "MISMATCH"

        total_ms = round((time.perf_counter() - t_start) * 1000, 2)

        # 5. Catat hasil ke tabel attendance_logs
        log_id = self.db.insert_log(
            user_id=user_id,
            action=check_type,
            status=final_status,
            request_id=request_id,
            similarity_score=round(similarity, 4),
            threshold_used=threshold,
            det_score=det_score,
            latency_ms=total_ms,
            latitude=header.get("latitude"),
            longitude=header.get("longitude"),
            device_info=header.get("device_info"),
            snapshot_path=header.get("snapshot_path"),
            extra_meta=header.get("extra_meta"),
        )

        msg = (
            f"Verifikasi wajah cocok untuk {profile.full_name or user_id}"
            if is_match
            else "Wajah tidak cocok dengan profil terdaftar"
        )

        return {
            "success": is_match,
            "is_match": is_match,
            "request_id": request_id,
            "user_id": user_id,
            "full_name": profile.full_name,
            "action": check_type,
            "status": final_status,
            "similarity_score": round(similarity, 4),
            "threshold_used": threshold,
            "det_score": round(det_score, 4),
            "engine_latency_ms": eng_resp.get("latency_ms", 0.0),
            "latency_ms": total_ms,
            "log_id": log_id,
            "worker_id": self.worker_id,
            "message": msg,
        }

    def _handle_identify(
        self, header: Dict[str, Any], image_frames: List[bytes]
    ) -> Dict[str, Any]:
        """Mode 1:N opsional untuk mencari siapa pemilik wajah di foto dari seluruh DB aktif."""
        t_start = time.perf_counter()
        request_id = header.get("request_id")
        check_type = str(header.get("check_type", "IDENTIFY")).upper().strip()
        threshold = float(header.get("threshold", self.default_identify_threshold))
        margin = float(header.get("identify_margin", self.default_identify_margin))
        cooldown_sec = int(header.get("cooldown_seconds", 0))
        log_unknown = bool(header.get("log_unknown", True))
        input_size = tuple(header.get("input_size", self.default_input_size))

        if not image_frames:
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "status": "INVALID_REQUEST",
                "message": "Gambar wajib dikirim untuk identifikasi",
                "worker_id": self.worker_id,
            }

        profiles = self.db.get_all_active_profiles()
        if not profiles:
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "status": "NO_PROFILES",
                "message": "Belum ada profil wajah terdaftar di database",
                "worker_id": self.worker_id,
            }

        eng_resp = self.engine_client.extract_embedding(
            image_frames[0], input_size=input_size, allow_multiple=False
        )
        eng_status = eng_resp.get("status", "ERROR")
        det_score = float(eng_resp.get("det_score", 0.0))

        if eng_status != "SUCCESS" or not eng_resp.get("embedding"):
            total_ms = round((time.perf_counter() - t_start) * 1000, 2)
            return {
                "success": False,
                "is_match": False,
                "request_id": request_id,
                "status": eng_status,
                "det_score": det_score,
                "latency_ms": total_ms,
                "worker_id": self.worker_id,
                "message": eng_resp.get("message", "Gagal memproses wajah"),
            }

        vec_new = np.array(eng_resp["embedding"], dtype=np.float32)
        norm = np.linalg.norm(vec_new)
        if norm > 0:
            vec_new = vec_new / norm

        # Matrix multiplication untuk <100 user (< 0.1 ms)
        emb_matrix = np.stack([p.embedding for p in profiles], axis=0)
        scores = np.dot(emb_matrix, vec_new)
        best_idx = int(np.argmax(scores))
        best_score = float(scores[best_idx])
        best_profile = profiles[best_idx]

        second_scores = -1.0
        if len(scores) > 1:
            second_scores = float(np.partition(scores, -2)[-2])

        score_gap = best_score - second_scores
        is_ambiguous = bool(
            len(scores) > 1
            and best_score >= threshold
            and margin > 0
            and score_gap < margin
        )

        is_match = bool(best_score >= threshold and not is_ambiguous)
        if is_match:
            matched_uid = best_profile.user_id

            if check_type == "AUTO":
                today_wib = datetime.now(WIB).strftime("%Y-%m-%d")
                last_today = self.db.get_today_last_match(matched_uid, today_wib)
                if last_today is None:
                    check_type = "CHECK_IN"
                else:
                    last_act, last_ts = last_today
                    elapsed = (datetime.now(WIB) - last_ts).total_seconds()
                    if cooldown_sec > 0 and elapsed < cooldown_sec:
                        sisa = int(cooldown_sec - elapsed)
                        total_ms = round((time.perf_counter() - t_start) * 1000, 2)
                        return {
                            "success": False,
                            "is_match": False,
                            "request_id": request_id,
                            "user_id": matched_uid,
                            "full_name": best_profile.full_name,
                            "action": last_act,
                            "status": "COOLDOWN",
                            "similarity_score": round(best_score, 4),
                            "threshold_used": threshold,
                            "det_score": round(det_score, 4),
                            "engine_latency_ms": eng_resp.get("latency_ms", 0.0),
                            "latency_ms": total_ms,
                            "worker_id": self.worker_id,
                            "message": f"{best_profile.full_name or matched_uid} baru saja {last_act}. Coba lagi dalam {sisa} detik.",
                        }
                    check_type = "CHECK_OUT"
            elif cooldown_sec > 0:
                last_match = self.db.get_last_match_timestamp(matched_uid, check_type)
                if last_match is not None:
                    elapsed = (datetime.now(WIB) - last_match).total_seconds()
                    if elapsed < cooldown_sec:
                        sisa = int(cooldown_sec - elapsed)
                        total_ms = round((time.perf_counter() - t_start) * 1000, 2)
                        log_id = self.db.insert_log(
                            user_id=matched_uid,
                            action=check_type,
                            status="COOLDOWN",
                            request_id=request_id,
                            similarity_score=round(best_score, 4),
                            threshold_used=threshold,
                            det_score=det_score,
                            latency_ms=total_ms,
                            latitude=header.get("latitude"),
                            longitude=header.get("longitude"),
                            device_info=header.get("device_info"),
                            extra_meta=header.get("extra_meta"),
                        )
                        return {
                            "success": False,
                            "is_match": False,
                            "request_id": request_id,
                            "user_id": matched_uid,
                            "full_name": best_profile.full_name,
                            "action": check_type,
                            "status": "COOLDOWN",
                            "similarity_score": round(best_score, 4),
                            "threshold_used": threshold,
                            "det_score": round(det_score, 4),
                            "engine_latency_ms": eng_resp.get("latency_ms", 0.0),
                            "latency_ms": total_ms,
                            "log_id": log_id,
                            "worker_id": self.worker_id,
                            "message": f"{best_profile.full_name or matched_uid} baru saja melakukan {check_type}. Coba lagi dalam {sisa} detik.",
                        }
        if is_match:
            final_status = "MATCH"
            matched_user = best_profile.user_id
            msg = f"Teridentifikasi sebagai {best_profile.full_name or best_profile.user_id}"
        elif is_ambiguous:
            final_status = "AMBIGUOUS"
            matched_user = "UNKNOWN"
            msg = "Wajah terlalu mirip dengan lebih dari satu profil. Posisikan wajah lebih jelas."
        else:
            final_status = "UNKNOWN"
            matched_user = "UNKNOWN"
            msg = "Wajah tidak dikenali di database"

        total_ms = round((time.perf_counter() - t_start) * 1000, 2)

        # Jika Go Controller mengirim schedule_evals (khusus mode AUTO),
        # sisipkan hasil evaluasi sesuai check_type final ke extra_meta agar laporan Excel akurat.
        extra_meta = header.get("extra_meta")
        schedule_evals = header.get("schedule_evals")
        if is_match and isinstance(schedule_evals, dict):
            chosen_eval = schedule_evals.get(check_type)
            if isinstance(chosen_eval, dict):
                merged_meta = dict(extra_meta) if isinstance(extra_meta, dict) else {}
                for k in ("punctuality", "diff_minutes", "evaluated_at"):
                    if k in chosen_eval:
                        merged_meta[k] = chosen_eval[k]
                extra_meta = merged_meta

        log_id = None
        if is_match or log_unknown:
            log_id = self.db.insert_log(
                user_id=matched_user,
                action=check_type,
                status=final_status,
                request_id=request_id,
                similarity_score=round(best_score, 4),
                threshold_used=threshold,
                det_score=det_score,
                latency_ms=total_ms,
                latitude=header.get("latitude"),
                longitude=header.get("longitude"),
                device_info=header.get("device_info"),
                snapshot_path=header.get("snapshot_path"),
                extra_meta=extra_meta,
            )
        return {
            "success": is_match,
            "is_match": is_match,
            "request_id": request_id,
            "user_id": best_profile.user_id if is_match else None,
            "full_name": best_profile.full_name if is_match else None,
            "action": check_type,
            "status": final_status,
            "similarity_score": round(best_score, 4),
            "threshold_used": threshold,
            "det_score": round(det_score, 4),
            "engine_latency_ms": eng_resp.get("latency_ms", 0.0),
            "latency_ms": total_ms,
            "log_id": log_id,
            "worker_id": self.worker_id,
            "message": msg,
        }

    def _handle_get_profile(self, header: Dict[str, Any]) -> Dict[str, Any]:
        user_id = str(header.get("user_id", "")).strip()
        if not user_id:
            return {
                "success": False,
                "status": "INVALID_REQUEST",
                "message": "user_id wajib diisi",
            }
        profile = self.db.get_profile(user_id)
        if profile is None:
            return {
                "success": True,
                "exists": False,
                "user_id": user_id,
                "worker_id": self.worker_id,
            }
        return {
            "success": True,
            "exists": True,
            "profile": {
                "user_id": profile.user_id,
                "full_name": profile.full_name,
                "is_active": profile.is_active,
                "created_at": profile.created_at,
                "updated_at": profile.updated_at,
            },
            "worker_id": self.worker_id,
        }

    def _handle_deactivate_profile(self, header: Dict[str, Any]) -> Dict[str, Any]:
        user_id = str(header.get("user_id", "")).strip()
        if not user_id:
            return {
                "success": False,
                "status": "INVALID_REQUEST",
                "message": "user_id wajib diisi",
            }
        ok = self.db.deactivate_profile(user_id)
        return {
            "success": ok,
            "user_id": user_id,
            "status": "DEACTIVATED" if ok else "USER_NOT_FOUND",
            "worker_id": self.worker_id,
        }

    def _handle_delete_profile(self, header: Dict[str, Any]) -> Dict[str, Any]:
        user_id = str(header.get("user_id", "")).strip()
        if not user_id:
            return {
                "success": False,
                "status": "INVALID_REQUEST",
                "message": "user_id wajib diisi",
            }
        ok = self.db.delete_profile(user_id)
        return {
            "success": ok,
            "user_id": user_id,
            "status": "DELETED" if ok else "USER_NOT_FOUND",
            "worker_id": self.worker_id,
        }

    def _handle_get_logs(self, header: Dict[str, Any]) -> Dict[str, Any]:
        user_id = header.get("user_id")
        if user_id is not None:
            user_id = str(user_id).strip() or None
        limit = int(header.get("limit", 50))
        if limit < 1:
            limit = 50
        elif limit > 10000:
            limit = 10000
        start_date = header.get("start_date")
        if start_date is not None:
            start_date = str(start_date).strip() or None
        end_date = header.get("end_date")
        if end_date is not None:
            end_date = str(end_date).strip() or None
        order = str(header.get("order", "DESC")).upper().strip()
        if order not in ("ASC", "DESC"):
            order = "DESC"

        logs = self.db.get_logs(
            user_id=user_id,
            limit=limit,
            start_date=start_date,
            end_date=end_date,
            order=order,
        )
        return {
            "success": True,
            "count": len(logs),
            "logs": logs,
            "worker_id": self.worker_id,
        }

    def _handle_create_acc(self, header: Dict[str, Any]) -> Dict[str, Any]:
        user_id = str(header.get("user_id", "")).strip()
        full_name = str(header.get("full_name", "")).strip()
        password_hash = str(header.get("password_hash", "")).strip()
        role = str(header.get("role", "EMPLOYEE")).upper().strip()

        if not user_id or not password_hash:
            return {
                "success": False,
                "status": "INVALID_REQUEST",
                "message": "user_id dan password_hash wajib diisi",
                "worker_id": self.worker_id,
            }
        account = self.db.create_acc(
            user_id=user_id,
            password_hash=password_hash,
            full_name=full_name,
            role=role,
        )
        if account is None:
            return {
                "success": False,
                "status": "ACCOUNT_EXISTS",
                "user_id": user_id,
                "message": f"Akun '{user_id}' sudah didaftarkan",
                "worker_id": self.worker_id,
            }
        return {
            "success": True,
            "status": "CREATED",
            "account": {
                "user_id": account.user_id,
                "full_name": account.full_name,
                "role": account.role,
                "is_active": account.is_active,
                "created_at": account.created_at,
            },
            "worker_id": self.worker_id,
        }

    def _handle_get_acc(self, header: Dict[str, Any]) -> Dict[str, Any]:
        user_id = str(header.get("user_id", "")).strip()
        if not user_id:
            return {
                "success": False,
                "status": "INVALID_REQUEST",
                "message": "user_id wajib diisi",
                "worker_id": self.worker_id,
            }
        account = self.db.get_acc(user_id)
        if account is None:
            return {
                "success": True,
                "exists": False,
                "user_id": user_id,
                "worker_id": self.worker_id,
            }
        return {
            "success": True,
            "exists": True,
            "account": {
                "user_id": account.user_id,
                "full_name": account.full_name,
                "password_hash": account.password_hash,
                "role": account.role,
                "is_active": account.is_active,
                "created_at": account.created_at,
            },
            "worker_id": self.worker_id,
        }

    def close(self):
        self.engine_client.close()
        self.db.close()


class WorkerServer:
    """ZeroMQ Daemon Wrapper untuk AttendanceWorker."""

    def __init__(
        self,
        worker: AttendanceWorker,
        connect_addr: Optional[str] = "tcp://127.0.0.1:5557",
        bind_addr: Optional[str] = None,
    ):
        self.worker = worker
        self.running = False
        self.logger = logging.getLogger(f"WorkerServer[{worker.worker_id}]")

        self.context = zmq.Context.instance()
        self.socket = self.context.socket(zmq.REP)
        self.socket.setsockopt(zmq.RCVTIMEO, 500)

        if bind_addr:
            self.socket.bind(bind_addr)
            self.logger.info(f"Worker mode Direct (bind) di {bind_addr}")
        else:
            assert connect_addr is not None
            self.socket.connect(connect_addr)
            self.logger.info(
                f"Worker mode Scalable (connect ke Broker) di {connect_addr}"
            )

        signal.signal(signal.SIGINT, self._handle_signal)
        signal.signal(signal.SIGTERM, self._handle_signal)

    def _handle_signal(self, signum, frame):
        self.logger.info("Menerima sinyal stop. Menghentikan Worker...")
        self.running = False

    def start(self):
        self.running = True
        self.logger.info("Worker aktif dan siap menerima job dari antrean.")

        while self.running:
            try:
                frames = self.socket.recv_multipart()
            except zmq.Again:
                continue
            except Exception as e:
                if not self.running:
                    break
                self.logger.error(f"Error menerima job: {e}")
                continue

            try:
                header = json.loads(frames[0].decode("utf-8"))
                image_frames = frames[1:] if len(frames) > 1 else []
                resp = self.worker.handle_request(header, image_frames)

                self.logger.info(
                    f"Job selesai -> Action: {header.get('action')} | "
                    f"User: {header.get('user_id', '-')} | Status: {resp.get('status')} | "
                    f"Latency: {resp.get('latency_ms', 0)} ms"
                )
                self.socket.send_json(resp)
            except Exception as e:
                self.logger.error(f"Error saat memproses job: {e}", exc_info=True)
                self.socket.send_json(
                    {
                        "success": False,
                        "status": "WORKER_ERROR",
                        "message": f"Internal worker error: {str(e)}",
                        "worker_id": self.worker.worker_id,
                    }
                )

        self._cleanup()

    def _cleanup(self):
        self.logger.info("Membersihkan resource Worker...")
        try:
            self.socket.close(linger=0)
            self.worker.close()
        except Exception as e:
            self.logger.warning(f"Error saat cleanup Worker: {e}")
        self.logger.info("Worker telah berhenti.")


def main():
    parser = argparse.ArgumentParser(
        description="Scalable Attendance Worker Daemon (ZeroMQ + SQLite WAL)"
    )
    parser.add_argument(
        "--worker-id", type=str, default=f"worker-{os.getpid()}", help="ID unik worker"
    )
    parser.add_argument(
        "--db",
        type=str,
        default="absen.db",
        help="Path SQLite database (default: absen.db)",
    )
    parser.add_argument(
        "--engine",
        type=str,
        default="tcp://127.0.0.1:5555",
        help="Alamat FaceEngine Server",
    )
    parser.add_argument(
        "--broker",
        type=str,
        default="tcp://127.0.0.1:5557",
        help="Alamat Backend ZMQ Broker",
    )
    parser.add_argument(
        "--bind",
        type=str,
        default=None,
        help="Opsional: Bind langsung (tanpa broker), misal tcp://0.0.0.0:5556",
    )
    parser.add_argument(
        "--threshold",
        type=float,
        default=0.45,
        help="Default Cosine Similarity threshold",
    )
    parser.add_argument(
        "--duplicate-threshold",
        type=float,
        default=0.50,
        help="Threshold deteksi wajah duplikat antar user saat enroll",
    )
    parser.add_argument(
        "--input-size",
        type=int,
        nargs=2,
        default=[320, 320],
        help="Resolusi deteksi SCRFD (default: 320 320)",
    )
    parser.add_argument(
        "--identify-threshold",
        type=float,
        default=0.45,
        help="Default Cosine Similarity threshold untuk mode Kiosk 1:N",
    )
    parser.add_argument(
        "--identify-margin",
        type=float,
        default=0.05,
        help="Selisih skor minimum Top-1 vs Top-2 pada mode Kiosk 1:N",
    )

    args = parser.parse_args()

    worker = AttendanceWorker(
        worker_id=args.worker_id,
        db_path=args.db,
        engine_addr=args.engine,
        default_threshold=args.threshold,
        default_duplicate_threshold=args.duplicate_threshold,
        default_identify_threshold=args.identify_threshold,
        default_identify_margin=args.identify_margin,
        default_input_size=(args.input_size[0], args.input_size[1]),
    )
    server = WorkerServer(
        worker=worker,
        connect_addr=args.broker,
        bind_addr=args.bind,
    )
    server.start()


if __name__ == "__main__":
    main()
