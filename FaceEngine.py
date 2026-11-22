import os
import time
import cv2
import numpy as np
import onnxruntime as ort
import logging

from dataclasses import dataclass
from enum import Enum
from typing import Optional, Tuple, Union, List
from utilities import detector_scrfd


class EngineStatus(str, Enum):
    SUCCESS = "SUCCESS"
    NO_FACE = "NO_FACE"
    MULTIPLE_FACES = "MULTIPLE_FACES"
    FACE_TOO_SMALL = "FACE_TOO_SMALL"
    LOW_CONFIDENCE = "LOW_CONFIDENCE"
    ERROR = "ERROR"


@dataclass
class EngineResult:
    status: EngineStatus
    message: str
    embedding: Optional[np.ndarray] = None
    bbox: Optional[List[float]] = None
    kps: Optional[List[List[float]]] = None
    det_score: float = 0.0
    latency_ms: float = 0.0
    aligned_face: Optional[np.ndarray] = None


class FaceEngine:
    """Inference Engine untuk Sistem Absensi Wajah."""

    REFERENCE_5PTS = np.array(
        [
            [38.2946, 51.6963],  # Mata kiri
            [73.5318, 51.5014],  # Mata kanan
            [56.0252, 71.7366],  # Hidung
            [41.5493, 92.3655],  # Ujung bibir kiri
            [70.7299, 92.2041],  # Ujung bibir kanan
        ],
        dtype=np.float32,
    )

    def __init__(
        self,
        det_model: str = "models/det_500m.onnx",
        rec_model: str = "models/w600k_mbf.onnx",
        det_thresh: float = 0.5,
        min_face_size: int = 80,
        num_threads: int = 2,
    ):
        self.det_model = det_model
        self.rec_model = rec_model
        self.det_thresh = det_thresh
        self.min_face_size = min_face_size
        self.num_threads = num_threads

        self.logger = logging.getLogger("FaceEngine")
        self._load_models()

    def _load_models(self):
        """Inisialisasi model deteksi dan pengenal ke memori."""
        if not os.path.exists(self.det_model):
            raise FileNotFoundError(f"Model detector tidak ditemukan: {self.det_model}")
        if not os.path.exists(self.rec_model):
            raise FileNotFoundError(
                f"Model ekstraksi tidak ditemukan: {self.rec_model}"
            )

        self.logger.info(f"== Load model SCRFD: {self.det_model} ==")
        self.detector = detector_scrfd.SCRFD(self.det_model)
        self.detector.prepare(-1)

        self.logger.info(f"== Load model ArcFace MobileFace: {self.rec_model} ==")
        sess_opts = ort.SessionOptions()
        sess_opts.intra_op_num_threads = self.num_threads
        sess_opts.inter_op_num_threads = 1
        sess_opts.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL

        self.rec_session = ort.InferenceSession(
            self.rec_model,
            sess_options=sess_opts,
            providers=["CPUExecutionProvider"],
        )
        self.rec_input_name = self.rec_session.get_inputs()[0].name
        self.logger.info(
            f"Face Engine sudah terload ke RAM, input name: {self.rec_input_name}"
        )

    def _decode_image(
        self, image_input: Union[str, bytes, np.ndarray]
    ) -> Optional[np.ndarray]:
        """Menangani fleksibilitas input: path file, bytes HTTP upload, atau numpy array."""
        if isinstance(image_input, np.ndarray):
            return image_input
        elif isinstance(image_input, str):
            if not os.path.exists(image_input):
                self.logger.error(f"File gambar tidak ditemukan: {image_input}")
                return None
            return cv2.imread(image_input)
        elif isinstance(image_input, bytes):
            nparr = np.frombuffer(image_input, np.uint8)
            return cv2.imdecode(nparr, cv2.IMREAD_COLOR)
        return None

    def align_face(self, img: np.ndarray, landmarks: np.ndarray) -> np.ndarray:
        """Alignment geometris 5 titik landmark ke format baku 112x112."""
        tform, _ = cv2.estimateAffinePartial2D(
            landmarks.astype(np.float32), self.REFERENCE_5PTS, method=cv2.LMEDS
        )
        aligned = cv2.warpAffine(
            img,
            tform,
            (112, 112),
            borderMode=cv2.BORDER_CONSTANT,
            borderValue=(0, 0, 0),
        )
        return aligned

    def extract_feature(self, aligned_face: np.ndarray) -> np.ndarray:
        """Ekstraksi embedding 512-dimensi ternormalisasi L2 dari potongan 112x112."""
        blob = cv2.dnn.blobFromImage(
            aligned_face,
            scalefactor=1.0 / 127.5,
            size=(112, 112),
            mean=(127.5, 127.5, 127.5),
            swapRB=True,
        )
        net_out = self.rec_session.run(None, {self.rec_input_name: blob})[0]
        embedding = net_out.flatten()
        norm = np.linalg.norm(embedding)
        if norm > 0:
            embedding = embedding / norm
        return embedding

    def process(
        self,
        image_input: Union[str, bytes, np.ndarray],
        input_size: Tuple[int, int] = (320, 320),
        allow_multiple: bool = False,
    ) -> EngineResult:
        """
        Pipeline Utama: Decode -> Deteksi -> Validasi -> Align -> Ekstraksi Embedding.
        """
        t_start = time.perf_counter()

        # 1. Decode Image
        img = self._decode_image(image_input)
        if img is None:
            return EngineResult(
                status=EngineStatus.ERROR,
                message="Gagal memproses gambar (format tidak valid atau file tidak ditemukan)",
                latency_ms=(time.perf_counter() - t_start) * 1000,
            )

        try:
            # 2. Deteksi wajah & landmark via SCRFD
            bboxes, kpss = self.detector.detect(
                img, self.det_thresh, input_size=input_size
            )

            # Validasi: Tidak ada wajah terdeteksi
            if bboxes is None or len(bboxes) == 0:
                return EngineResult(
                    status=EngineStatus.NO_FACE,
                    message="Tidak ada wajah yang terdeteksi di kamera",
                    latency_ms=(time.perf_counter() - t_start) * 1000,
                )

            # Validasi: Terdeteksi lebih dari 1 wajah (keamanan absensi)
            if len(bboxes) > 1 and not allow_multiple:
                return EngineResult(
                    status=EngineStatus.MULTIPLE_FACES,
                    message=f"Terdeteksi {len(bboxes)} wajah. Pastikan hanya ada 1 orang di depan kamera",
                    latency_ms=(time.perf_counter() - t_start) * 1000,
                )

            # Pilih wajah utama (jika allow_multiple=True, pilih yang terluas/terdekat)
            if len(bboxes) > 1:
                areas = (bboxes[:, 2] - bboxes[:, 0]) * (bboxes[:, 3] - bboxes[:, 1])
                best_idx = int(np.argmax(areas))
                bbox = bboxes[best_idx]
                kps = kpss[best_idx]
            else:
                bbox = bboxes[0]
                kps = kpss[0]

            det_score = float(bbox[4])

            # Validasi: Skor keyakinan deteksi
            if det_score < self.det_thresh:
                return EngineResult(
                    status=EngineStatus.LOW_CONFIDENCE,
                    message=f"Kualitas deteksi wajah rendah (skor {det_score:.2f})",
                    bbox=bbox[:4].tolist(),
                    det_score=det_score,
                    latency_ms=(time.perf_counter() - t_start) * 1000,
                )

            # Validasi: Ukuran bounding box wajah terlalu kecil
            w = bbox[2] - bbox[0]
            h = bbox[3] - bbox[1]
            if w < self.min_face_size or h < self.min_face_size:
                return EngineResult(
                    status=EngineStatus.FACE_TOO_SMALL,
                    message="Wajah terlalu jauh dari kamera, silakan mendekat",
                    bbox=bbox[:4].tolist(),
                    det_score=det_score,
                    latency_ms=(time.perf_counter() - t_start) * 1000,
                )

            # 3. Alignment wajah ke 112x112
            aligned_face = self.align_face(img, kps)

            # 4. Ekstraksi fitur embedding 512-d
            embedding = self.extract_feature(aligned_face)

            latency = (time.perf_counter() - t_start) * 1000
            return EngineResult(
                status=EngineStatus.SUCCESS,
                message="Wajah berhasil diproses",
                embedding=embedding,
                bbox=bbox[:4].tolist(),
                kps=kps.tolist(),
                det_score=det_score,
                latency_ms=latency,
                aligned_face=aligned_face,
            )

        except Exception as e:
            self.logger.error(f"Error saat inferensi wajah: {e}", exc_info=True)
            return EngineResult(
                status=EngineStatus.ERROR,
                message=f"Terjadi kesalahan internal saat inferensi: {str(e)}",
                latency_ms=(time.perf_counter() - t_start) * 1000,
            )


if __name__ == "__main__":
    logging.basicConfig(
        level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s"
    )

    # Inisialisasi engine
    engine = FaceEngine(
        det_model="models/det_500m.onnx", rec_model="models/w600k_mbf.onnx"
    )

    # Uji coba dengan gambar jika ada
    test_img = "sample_face.jpg"
    if not os.path.exists(test_img):
        fallback = "/home/tessar/workspace/send_thinkpad/finetuning_tbi2/ Aliando_Syarief_001.jpg"
        if os.path.exists(fallback):
            test_img = fallback

    if os.path.exists(test_img):
        print(f"\n[TEST] Menguji ekstraksi gambar: {test_img}")
        res = engine.process(test_img)
        print(f"Status      : {res.status.value}")
        print(f"Message     : {res.message}")
        print(f"Det Score   : {res.det_score:.4f}")
        print(f"BBox        : {res.bbox}")
        print(f"Latency     : {res.latency_ms:.2f} ms")
        if res.embedding is not None:
            print(
                f"Embedding   : shape {res.embedding.shape}, norm {np.linalg.norm(res.embedding):.4f}"
            )
    else:
        print("\n[INFO] Engine berhasil dimuat. Silakan pasang gambar untuk pengujian.")
