import os
import cv2
import numpy as np
import onnxruntime as ort
import logging
from itertools import product
from math import ceil
from typing import Optional, Tuple, List


class RetinaFace:
    """
    RetinaFace Detector (ResNet-50 / MobileNet Backbone) via ONNX Runtime.
    Interface output kompatibel dengan SCRFD (mengembalikan bboxes dan kpss).
    """

    def __init__(
        self,
        model_file: str = "models/retinaface_r50.onnx",
        session: Optional[ort.InferenceSession] = None,
    ):
        self.model_file = model_file
        self.session = session
        self.priors_cache = {}

        # Konfigurasi RetinaFace standar (strides 8, 16, 32)
        self.min_sizes = [[16, 32], [64, 128], [256, 512]]
        self.steps = [8, 16, 32]
        self.variance = [0.1, 0.2]
        self.nms_thresh = 0.4

        if self.session is None:
            if not os.path.exists(self.model_file):
                raise FileNotFoundError(
                    f"Model RetinaFace tidak ditemukan di '{self.model_file}'. "
                    f"Silakan unduh terlebih dahulu, contoh:\n"
                    f"wget -O {self.model_file} https://huggingface.co/nakamura196/retinaface-r50-onnx/resolve/main/retinaface_r50.onnx"
                )
            options = ort.SessionOptions()
            options.intra_op_num_threads = 1
            options.inter_op_num_threads = 1
            self.session = ort.InferenceSession(
                self.model_file,
                sess_options=options,
                providers=["CPUExecutionProvider"],
            )

        self.input_name = self.session.get_inputs()[0].name
        self.output_names = [o.name for o in self.session.get_outputs()]

    def prepare(self, ctx_id: int = -1, **kwargs):
        """
        Menyiapkan execution provider.
        ctx_id < 0: CPUExecutionProvider
        ctx_id >= 0: CUDAExecutionProvider
        """
        if ctx_id < 0:
            self.session.set_providers(["CPUExecutionProvider"])
        else:
            self.session.set_providers(
                [
                    ("CUDAExecutionProvider", {"device_id": ctx_id}),
                    "CPUExecutionProvider",
                ]
            )

        nms_thresh = kwargs.get("nms_thresh", None)
        if nms_thresh is not None:
            self.nms_thresh = nms_thresh

    def _generate_priors(self, height: int, width: int) -> np.ndarray:
        """
        Generate prior anchor boxes untuk resolusi feature map yang diberikan (dengan cache).
        """
        key = (height, width)
        if key in self.priors_cache:
            return self.priors_cache[key]

        feature_maps = [
            [ceil(height / step), ceil(width / step)] for step in self.steps
        ]
        anchors = []
        for k, f in enumerate(feature_maps):
            min_sizes = self.min_sizes[k]
            for i, j in product(range(f[0]), range(f[1])):
                for min_size in min_sizes:
                    s_kx = min_size / width
                    s_ky = min_size / height
                    dense_cx = [x * self.steps[k] / width for x in [j + 0.5]]
                    dense_cy = [y * self.steps[k] / height for y in [i + 0.5]]
                    for cy, cx in product(dense_cy, dense_cx):
                        anchors += [cx, cy, s_kx, s_ky]

        priors = np.array(anchors, dtype=np.float32).reshape(-1, 4)
        self.priors_cache[key] = priors
        return priors

    def _decode_bboxes(self, loc: np.ndarray, priors: np.ndarray) -> np.ndarray:
        """
        Decode offset lokasi bounding box ke format koordinat ter-normalisasi [x1, y1, x2, y2].
        """
        boxes = np.concatenate(
            (
                priors[:, :2] + loc[:, :2] * self.variance[0] * priors[:, 2:],
                priors[:, 2:] * np.exp(loc[:, 2:] * self.variance[1]),
            ),
            axis=1,
        )
        # Konversi dari [cx, cy, w, h] ke [x1, y1, x2, y2]
        boxes[:, :2] -= boxes[:, 2:] / 2
        boxes[:, 2:] += boxes[:, :2]
        return boxes

    def _decode_landms(self, landms: np.ndarray, priors: np.ndarray) -> np.ndarray:
        """
        Decode offset 5 facial landmarks ke format koordinat ter-normalisasi [x1, y1, ..., x5, y5].
        """
        priors_center = np.tile(priors[:, :2], (1, 5))
        priors_size = np.tile(priors[:, 2:], (1, 5))

        decoded = priors_center + landms * self.variance[0] * priors_size
        return decoded

    def detect(
        self,
        img: np.ndarray,
        thresh: float = 0.5,
        input_size: Optional[Tuple[int, int]] = None,
        nms_thresh: Optional[float] = None,
    ) -> Tuple[Optional[np.ndarray], Optional[np.ndarray]]:
        """
        Mendeteksi wajah dan landmarks pada gambar.

        Args:
            img: Input image (BGR format, numpy array).
            thresh: Confidence threshold deteksi.
            input_size: Tuple (width, height). Jika None, menggunakan ukuran asli gambar.
            nms_thresh: Nilai IoU threshold untuk NMS (opsional).

        Returns:
            bboxes: np.ndarray of shape (N, 5) -> [x1, y1, x2, y2, score]
            kpss: np.ndarray of shape (N, 5, 2) -> 5 landmark keypoints [[x, y], ...]
        """
        if img is None:
            return None, None

        orig_h, orig_w = img.shape[:2]

        # 1. Resize input jika input_size dispesifikasikan
        if input_size is not None:
            det_w, det_h = input_size
            det_img = cv2.resize(img, (det_w, det_h))
        else:
            det_w, det_h = orig_w, orig_h
            det_img = img

        # 2. Preprocessing RetinaFace: BGR float32 - Mean [104, 117, 123]
        img_input = det_img.astype(np.float32)
        img_input -= np.array([104.0, 117.0, 123.0], dtype=np.float32)
        blob = np.transpose(img_input, (2, 0, 1))[np.newaxis, ...]

        # 3. Forward Pass
        outputs = self.session.run(self.output_names, {self.input_name: blob})
        loc = outputs[0][0]
        conf = outputs[1][0]
        landms = outputs[2][0]

        # 4. Ambil probabilitas face score (jika belum softmax, lakukan softmax)
        if conf.shape[-1] == 2:
            if np.max(conf) > 1.0 or np.min(conf) < 0.0:
                exp_c = np.exp(conf - np.max(conf, axis=-1, keepdims=True))
                conf = exp_c / np.sum(exp_c, axis=-1, keepdims=True)
            scores = conf[:, 1]
        else:
            scores = conf[:, 0]

        # 5. Decode BBoxes dan Landmarks
        priors = self._generate_priors(det_h, det_w)
        boxes = self._decode_bboxes(loc, priors)
        landms = self._decode_landms(landms, priors)

        # Skala balik ke resolusi gambar asli (orig_w, orig_h)
        boxes[:, [0, 2]] *= orig_w
        boxes[:, [1, 3]] *= orig_h
        landms[:, 0::2] *= orig_w
        landms[:, 1::2] *= orig_h

        # 6. Filter skor berdasarkan threshold
        valid_inds = np.where(scores >= thresh)[0]
        if len(valid_inds) == 0:
            return None, None

        boxes = boxes[valid_inds]
        scores = scores[valid_inds]
        landms = landms[valid_inds]

        # 7. Non-Maximum Suppression (NMS)
        iou_thresh = nms_thresh if nms_thresh is not None else self.nms_thresh
        nms_boxes = [
            [int(b[0]), int(b[1]), int(b[2] - b[0]), int(b[3] - b[1])] for b in boxes
        ]
        indices = cv2.dnn.NMSBoxes(
            bboxes=nms_boxes,
            scores=scores.tolist(),
            score_threshold=thresh,
            nms_threshold=iou_thresh,
        )

        if len(indices) == 0:
            return None, None

        indices = np.array(indices).flatten()

        final_bboxes = np.hstack((boxes[indices], scores[indices, None]))
        final_kpss = landms[indices].reshape(-1, 5, 2)

        return final_bboxes, final_kpss


if __name__ == "__main__":
    logging.basicConfig(level=logging.INFO)
    model_path = "models/retinaface_r50.onnx"

    if not os.path.exists(model_path):
        logging.warning(
            f"File model '{model_path}' belum ditemukan.\n"
            f"Jalankan perintah ini untuk mengunduh:\n"
            f"wget -O {model_path} https://huggingface.co/nakamura196/retinaface-r50-onnx/resolve/main/retinaface_r50.onnx"
        )
    else:
        logging.info(f"Menguji RetinaFace detector dengan {model_path}...")
        detector = RetinaFace(model_path)
        detector.prepare(-1)

        test_img_path = " Aliando_Syarief_001.jpg"
        if os.path.exists(test_img_path):
            img = cv2.imread(test_img_path)
            bboxes, kpss = detector.detect(img, thresh=0.5, input_size=(640, 640))
            if bboxes is not None:
                logging.info(f"Deteksi berhasil! Ditemukan {len(bboxes)} wajah.")
                for i, box in enumerate(bboxes):
                    logging.info(
                        f"Face {i + 1}: BBox={box[:4].astype(int)}, Score={box[4]:.4f}"
                    )
            else:
                logging.info("Tidak ada wajah terdeteksi.")
        else:
            logging.info(f"Gambar uji {test_img_path} tidak ditemukan.")
