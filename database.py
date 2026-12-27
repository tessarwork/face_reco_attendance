# -*- coding: utf-8 -*-
"""database.py: SQLite WAL Mode Repository dan Read-Through Vector Cache untuk AttendanceWorker."""

import os
import json
import sqlite3
import logging
from dataclasses import dataclass
from datetime import datetime, timezone, timedelta
from typing import Optional, List, Dict, Tuple, Any

import numpy as np


# Timezone WIB (UTC+7) sebagai standar timestamp absensi Indonesia,
# fallback ke local time jika diperlukan.
WIB = timezone(timedelta(hours=7))


def _now_iso() -> str:
    return datetime.now(WIB).isoformat(timespec="milliseconds")


@dataclass
class FaceProfile:
    user_id: str
    full_name: str
    embedding: np.ndarray
    is_active: bool
    created_at: str
    updated_at: str


@dataclass
class UserAccount:
    user_id: str
    full_name: str
    password_hash: str
    role: str  # "ADMIN" atau "EMPLOYEE"
    is_active: bool
    created_at: str
    updated_at: str


class AttendanceDB:
    """
    Pengelola penyimpanan SQLite (WAL Mode) dengan Read-Through Vector Cache.
    Dirancang aman untuk diakses paralel oleh banyak proses worker.py.
    """

    def __init__(self, db_path: str = "absen.db", timeout: float = 10.0):
        self.db_path = db_path
        self.timeout = timeout
        self.logger = logging.getLogger("AttendanceDB")

        # Pastikan direktori induk ada jika db_path memakai subfolder
        db_dir = os.path.dirname(os.path.abspath(db_path))
        if db_dir and not os.path.exists(db_dir):
            os.makedirs(db_dir, exist_ok=True)

        # Cache per proses worker: {user_id: (updated_at, FaceProfile)}
        self._profile_cache: Dict[str, Tuple[str, FaceProfile]] = {}

        self.conn = self._connect()
        self._init_schema()

    def _connect(self) -> sqlite3.Connection:
        conn = sqlite3.connect(
            self.db_path,
            timeout=self.timeout,
            check_same_thread=False,
        )
        conn.row_factory = sqlite3.Row
        # Optimasi konkurensi multi-worker & performa disk
        conn.execute("PRAGMA journal_mode=WAL;")
        conn.execute("PRAGMA synchronous=NORMAL;")
        conn.execute(f"PRAGMA busy_timeout={int(self.timeout * 1000)};")
        conn.execute("PRAGMA foreign_keys=ON;")
        return conn

    def _init_schema(self):
        """Membuat tabel face_profiles dan attendance_logs jika belum ada."""
        with self.conn:
            self.conn.execute(
                """
                CREATE TABLE IF NOT EXISTS face_profiles (
                    user_id TEXT PRIMARY KEY,
                    full_name TEXT DEFAULT '',
                    embedding BLOB NOT NULL,
                    is_active INTEGER DEFAULT 1,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                );
                """
            )
            self.conn.execute(
                """
                CREATE TABLE IF NOT EXISTS attendance_logs (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    request_id TEXT,
                    user_id TEXT NOT NULL,
                    action TEXT NOT NULL,
                    status TEXT NOT NULL,
                    similarity_score REAL,
                    threshold_used REAL,
                    det_score REAL,
                    latency_ms REAL,
                    latitude REAL,
                    longitude REAL,
                    device_info TEXT,
                    snapshot_path TEXT,
                    extra_meta TEXT,
                    created_at TEXT NOT NULL
                );
                """
            )
            self.conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_logs_user_time "
                "ON attendance_logs(user_id, created_at DESC);"
            )
            self.conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_logs_req_id "
                "ON attendance_logs(request_id);"
            )
            self.conn.execute(
                """
                CREATE TABLE IF NOT EXISTS accounts (
                    user_id TEXT PRIMARY KEY,
                    full_name TEXT DEFAULT '',
                    password_hash TEXT NOT NULL,
                    role TEXT NOT NULL DEFAULT 'EMPLOYEE',
                    is_active INTEGER DEFAULT 1,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                );
                """
            )

    def upsert_profile(
        self,
        user_id: str,
        embedding: np.ndarray,
        full_name: str = "",
        is_active: bool = True,
    ) -> FaceProfile:
        """Menyimpan atau memperbarui profil wajah karyawan dan menyinkronkan cache."""
        vec = np.asarray(embedding, dtype=np.float32).flatten()
        norm = np.linalg.norm(vec)
        if norm > 0:
            vec = vec / norm

        emb_blob = vec.tobytes()
        now = _now_iso()
        active_int = 1 if is_active else 0

        with self.conn:
            existing = self.conn.execute(
                "SELECT created_at FROM face_profiles WHERE user_id = ?",
                (user_id,),
            ).fetchone()

            created_at = existing["created_at"] if existing else now

            self.conn.execute(
                """
                INSERT INTO face_profiles (
                    user_id, full_name, embedding,
                    is_active, created_at, updated_at
                )
                VALUES (?, ?, ?, ?, ?, ?)
                ON CONFLICT(user_id) DO UPDATE SET
                    full_name = CASE WHEN excluded.full_name != '' THEN excluded.full_name ELSE face_profiles.full_name END,
                    embedding = excluded.embedding,
                    is_active = excluded.is_active,
                    updated_at = excluded.updated_at
                """,
                (user_id, full_name, emb_blob, active_int, created_at, now),
            )

        profile = self.get_profile(user_id, force_refresh=True)
        assert profile is not None
        return profile

    def get_profile(
        self, user_id: str, force_refresh: bool = False
    ) -> Optional[FaceProfile]:
        """
        Mengambil profil wajah dengan strategi Read-Through Cache.
        Mengecek timestamp updated_at di SQLite agar selalu sinkron antar banyak worker.
        """
        if not force_refresh and user_id in self._profile_cache:
            cached_updated_at, cached_profile = self._profile_cache[user_id]
            meta_row = self.conn.execute(
                "SELECT updated_at, is_active FROM face_profiles WHERE user_id = ?",
                (user_id,),
            ).fetchone()
            if meta_row is None:
                self._profile_cache.pop(user_id, None)
                return None
            if (
                meta_row["updated_at"] == cached_updated_at
                and bool(meta_row["is_active"]) == cached_profile.is_active
            ):
                return cached_profile

        row = self.conn.execute(
            """
            SELECT user_id, full_name, embedding,
                   is_active, created_at, updated_at
            FROM face_profiles
            WHERE user_id = ?
            """,
            (user_id,),
        ).fetchone()

        if row is None:
            self._profile_cache.pop(user_id, None)
            return None

        emb = np.frombuffer(row["embedding"], dtype=np.float32).copy()
        profile = FaceProfile(
            user_id=row["user_id"],
            full_name=row["full_name"] or "",
            embedding=emb,
            is_active=bool(row["is_active"]),
            created_at=row["created_at"],
            updated_at=row["updated_at"],
        )
        self._profile_cache[user_id] = (profile.updated_at, profile)
        return profile

    def get_all_active_profiles(self) -> List[FaceProfile]:
        """Mengambil semua profil aktif untuk mode identifikasi 1:N."""
        rows = self.conn.execute(
            """
            SELECT user_id, full_name, embedding,
                   is_active, created_at, updated_at
            FROM face_profiles
            WHERE is_active = 1
            """
        ).fetchall()

        profiles: List[FaceProfile] = []
        for row in rows:
            emb = np.frombuffer(row["embedding"], dtype=np.float32).copy()
            profile = FaceProfile(
                user_id=row["user_id"],
                full_name=row["full_name"] or "",
                embedding=emb,
                is_active=True,
                created_at=row["created_at"],
                updated_at=row["updated_at"],
            )
            self._profile_cache[profile.user_id] = (profile.updated_at, profile)
            profiles.append(profile)
        return profiles

    def deactivate_profile(self, user_id: str) -> bool:
        """Menonaktifkan profil wajah (soft delete) tanpa menghapus histori log."""
        now = _now_iso()
        with self.conn:
            cur = self.conn.execute(
                "UPDATE face_profiles SET is_active = 0, updated_at = ? WHERE user_id = ?",
                (now, user_id),
            )
        self._profile_cache.pop(user_id, None)
        return cur.rowcount > 0

    def delete_profile(self, user_id: str) -> bool:
        """Menghapus permanen profil wajah dari tabel face_profiles."""
        with self.conn:
            cur = self.conn.execute(
                "DELETE FROM face_profiles WHERE user_id = ?",
                (user_id,),
            )
        self._profile_cache.pop(user_id, None)
        return cur.rowcount > 0

    def get_last_match_timestamp(self, user_id: str, action: str) -> Optional[datetime]:
        """Mengambil timestamp absen sukses terakhir untuk pengecekan cooldown."""
        row = self.conn.execute(
            """
            SELECT created_at
            FROM attendance_logs
            WHERE user_id = ? AND action = ? AND status = 'MATCH'
            ORDER BY id DESC
            LIMIT 1
            """,
            (user_id, action),
        ).fetchone()
        if row is None:
            return None
        try:
            return datetime.fromisoformat(row["created_at"])
        except ValueError:
            return None

    def get_today_last_match(
        self, user_id: str, date_wib: str
    ) -> Optional[Tuple[str, datetime]]:
        row = self.conn.execute(
            """
            SELECT action, created_at
            FROM attendance_logs
            WHERE user_id = ?
                AND action IN ('CHECK_IN', 'CHECK_OUT')
                AND status = 'MATCH'
                AND substr(created_at, 1, 10) = ?
            ORDER BY id DESC
            LIMIT 1
            """,
            (user_id, date_wib),
        ).fetchone()
        if row is None:
            return None

        try:
            return row["action"], datetime.fromisoformat(row["created_at"])
        except ValueError:
            return None

    def insert_log(
        self,
        user_id: str,
        action: str,
        status: str,
        request_id: Optional[str] = None,
        similarity_score: Optional[float] = None,
        threshold_used: Optional[float] = None,
        det_score: Optional[float] = None,
        latency_ms: Optional[float] = None,
        latitude: Optional[float] = None,
        longitude: Optional[float] = None,
        device_info: Optional[str] = None,
        snapshot_path: Optional[str] = None,
        extra_meta: Optional[Dict[str, Any]] = None,
    ) -> int:
        """Mencatat setiap aktivitas enroll/verifikasi ke tabel attendance_logs."""
        now = _now_iso()
        extra_str = json.dumps(extra_meta) if extra_meta else None

        with self.conn:
            cur = self.conn.execute(
                """
                INSERT INTO attendance_logs (
                    request_id, user_id, action, status,
                    similarity_score, threshold_used, det_score, latency_ms,
                    latitude, longitude, device_info, snapshot_path,
                    extra_meta, created_at
                )
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                (
                    request_id,
                    user_id,
                    action,
                    status,
                    similarity_score,
                    threshold_used,
                    det_score,
                    latency_ms,
                    latitude,
                    longitude,
                    device_info,
                    snapshot_path,
                    extra_str,
                    now,
                ),
            )
            return int(cur.lastrowid)

    def get_logs(
        self,
        user_id: Optional[str] = None,
        limit: int = 50,
        start_date: Optional[str] = None,
        end_date: Optional[str] = None,
        order: str = "DESC",
    ) -> List[Dict[str, Any]]:
        """Mengambil riwayat log absensi dengan filter opsional user_id dan rentang tanggal (YYYY-MM-DD)."""
        conditions: List[str] = []
        params: List[Any] = []

        if user_id:
            conditions.append("l.user_id = ?")
            params.append(user_id)
        if start_date:
            conditions.append("substr(l.created_at, 1, 10) >= ?")
            params.append(start_date)
        if end_date:
            conditions.append("substr(l.created_at, 1, 10) <= ?")
            params.append(end_date)

        where_sql = f"WHERE {' AND '.join(conditions)}" if conditions else ""
        order_sql = "ASC" if str(order).upper().strip() == "ASC" else "DESC"
        params.append(limit)

        rows = self.conn.execute(
            f"""
            SELECT
                l.*,
                COALESCE(NULLIF(a.full_name, ''), NULLIF(fp.full_name, ''), '') AS full_name
            FROM attendance_logs l
            LEFT JOIN accounts a ON l.user_id = a.user_id
            LEFT JOIN face_profiles fp ON l.user_id = fp.user_id
            {where_sql}
            ORDER BY l.id {order_sql}
            LIMIT ?
            """,
            params,
        ).fetchall()

        results = []
        for row in rows:
            item = dict(row)
            if item.get("extra_meta"):
                try:
                    item["extra_meta"] = json.loads(item["extra_meta"])
                except Exception:
                    pass
            results.append(item)
        return results

    def close(self):
        if self.conn:
            self.conn.close()
            self.conn = None

    def create_acc(
        self,
        user_id: str,
        password_hash: str,
        full_name: str = "",
        role: str = "EMPLOYEE",
    ) -> Optional[UserAccount]:
        """membuat akun baru. Mengembalikan None jika user_id sudah ada"""
        now = _now_iso()
        role_norm = role.upper().strip()
        if role_norm not in ("ADMIN", "EMPLOYEE"):
            role_norm = "EMPLOYEE"

        try:
            with self.conn:
                self.conn.execute(
                    """
                    INSERT INTO accounts (
                        user_id, full_name, password_hash, role,
                        is_active, created_at, updated_at
                    )
                    VALUES (?, ?, ?, ?, 1, ?, ?)
                    """,
                    (user_id, full_name, password_hash, role_norm, now, now),
                )
        except sqlite3.IntegrityError:
            return None

        return self.get_acc(user_id)

    def get_acc(self, user_id: str) -> Optional[UserAccount]:
        """mengambil data akun untuk verifikasi login"""
        row = self.conn.execute(
            """
            SELECT user_id, full_name, password_hash, role, 
                   is_active, created_at, updated_at
            FROM accounts
            WHERE user_id = ?

            """,
            (user_id,),
        ).fetchone()

        if row is None:
            return None

        return UserAccount(
            user_id=row["user_id"],
            full_name=row["full_name"] or "",
            password_hash=row["password_hash"],
            role=row["role"],
            is_active=bool(row["is_active"]),
            created_at=row["created_at"],
            updated_at=row["updated_at"],
        )
