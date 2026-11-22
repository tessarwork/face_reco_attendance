# -*- coding: utf-8 -*-
"""
evaluation_threshold.py:
Evaluasi Threshold Optimal (Face Detection & Face Recognition) untuk FaceEngine
menggunakan dataset LFW dan protokol pairs.csv.

Mencakup:
1. Statistik Face Detection (FTA, det_score, ukuran bbox, latency) + sensitivitas det_thresh & min_face_size
2. Evaluasi Resmi LFW pairs.csv (6.000 pairs, 10-Fold CV Accuracy, EER, FMR/FNMR)
3. Evaluasi Extended Impostor (2.000.000 impostor pairs untuk estimasi akurat hingga FMR 1e-4 / 1e-5)
4. Simulasi Open-Set 1:N Identification (FPIR vs FNIR) untuk skala karyawan N=100 & N=500
"""

import os
import csv
import time
import argparse
from collections import Counter, defaultdict
from pathlib import Path
from typing import Dict, List, Optional, Tuple

import numpy as np
import onnxruntime as ort

# Redam warning berulang VerifyOutputSizes dari ONNX Runtime saat input_size dinamis (320x320)
ort.set_default_logger_severity(3)

from FaceEngine import FaceEngine, EngineStatus


def load_lfw_pairs(
    pairs_csv: str, lfw_root: str
) -> Tuple[List[Tuple[str, str, bool, int]], List[str]]:
    """
    Membaca LFW pairs.csv format Kaggle:
    - Genuine  : name,img1,img2,
    - Impostor : name1,img1,name2,img2
    Mengembalikan:
      pairs: list of (rel_path1, rel_path2, is_same, fold_id)
      unique_rel_paths: sorted list of unique relative image paths
    """
    pairs: List[Tuple[str, str, bool, int]] = []
    unique_paths = set()
    missing = 0

    with open(pairs_csv, newline="", encoding="utf-8") as f:
        reader = csv.reader(f)
        header = next(reader, None)
        if header is None:
            raise ValueError(f"File pairs.csv kosong: {pairs_csv}")

        for idx, row in enumerate(reader):
            parts = [c.strip() for c in row if c.strip() != ""]
            if len(parts) == 3:
                name, i1, i2 = parts
                p1 = f"{name}/{name}_{int(i1):04d}.jpg"
                p2 = f"{name}/{name}_{int(i2):04d}.jpg"
                is_same = True
            elif len(parts) == 4:
                n1, i1, n2, i2 = parts
                p1 = f"{n1}/{n1}_{int(i1):04d}.jpg"
                p2 = f"{n2}/{n2}_{int(i2):04d}.jpg"
                is_same = False
            else:
                continue

            fold_id = idx // 600  # LFW standar: 10 fold x 600 pasang (300 gen + 300 imp)
            for rel_p in (p1, p2):
                full_p = os.path.join(lfw_root, rel_p)
                if not os.path.exists(full_p):
                    missing += 1
                unique_paths.add(rel_p)

            pairs.append((p1, p2, is_same, fold_id))

    if missing > 0:
        raise FileNotFoundError(
            f"Ditemukan {missing} path gambar hilang di '{lfw_root}'. Cek kembali path --lfw-dir."
        )

    return pairs, sorted(unique_paths)


def extract_unique_images(
    engine: FaceEngine,
    lfw_root: str,
    unique_rel_paths: List[str],
    input_size: Tuple[int, int] = (320, 320),
    allow_multiple: bool = True,
    cache_path: Optional[str] = None,
) -> Dict[str, np.ndarray]:
    """Ekstrak embedding seluruh gambar unik sekali saja (dengan dukungan cache .npz)."""
    if cache_path and os.path.exists(cache_path):
        print(f"[CACHE] Memuat embedding dari: {cache_path}")
        data = np.load(cache_path, allow_pickle=False)
        cached_paths = data["rel_paths"].tolist()
        if cached_paths == unique_rel_paths:
            return {k: data[k] for k in data.files}
        print("[CACHE] Daftar gambar berbeda, mengekstrak ulang...")

    n = len(unique_rel_paths)
    embeddings = np.zeros((n, 512), dtype=np.float32)
    success = np.zeros(n, dtype=bool)
    statuses = np.empty(n, dtype="U24")
    identities = np.array([p.split("/")[0] for p in unique_rel_paths])
    det_scores = np.zeros(n, dtype=np.float32)
    bbox_ws = np.zeros(n, dtype=np.float32)
    bbox_hs = np.zeros(n, dtype=np.float32)
    latencies = np.zeros(n, dtype=np.float32)

    t0 = time.perf_counter()
    print(
        f"[EXTRACT] Memproses {n:,} gambar unik | input_size={input_size} | "
        f"det_thresh={engine.det_thresh} | min_face_size={engine.min_face_size} | "
        f"allow_multiple={allow_multiple}"
    )

    for idx, rel_p in enumerate(unique_rel_paths):
        full_p = os.path.join(lfw_root, rel_p)
        res = engine.process(
            full_p,
            input_size=input_size,
            allow_multiple=allow_multiple,
        )
        statuses[idx] = res.status.value
        latencies[idx] = res.latency_ms
        det_scores[idx] = res.det_score

        if res.bbox is not None:
            bbox_ws[idx] = float(res.bbox[2] - res.bbox[0])
            bbox_hs[idx] = float(res.bbox[3] - res.bbox[1])

        if res.status == EngineStatus.SUCCESS and res.embedding is not None:
            vec = np.asarray(res.embedding, dtype=np.float32).flatten()
            norm = np.linalg.norm(vec)
            if norm > 0:
                vec = vec / norm
            embeddings[idx] = vec
            success[idx] = True

        if (idx + 1) % 500 == 0 or (idx + 1) == n:
            elapsed = time.perf_counter() - t0
            rate = (idx + 1) / max(elapsed, 1e-6)
            eta = (n - idx - 1) / max(rate, 1e-6)
            print(
                f"  Progress: {idx + 1:,}/{n:,} ({(idx + 1)/n:.1%}) | "
                f"{rate:.1f} img/s | ETA {eta:.0f}s",
                flush=True,
            )

    result = {
        "rel_paths": np.array(unique_rel_paths),
        "identities": identities,
        "success": success,
        "statuses": statuses,
        "embeddings": embeddings,
        "det_scores": det_scores,
        "bbox_ws": bbox_ws,
        "bbox_hs": bbox_hs,
        "latencies": latencies,
    }

    if cache_path:
        np.savez_compressed(cache_path, **result)
        print(f"[CACHE] Tersimpan ke: {cache_path}")

    return result


def sweep_fmr_fnmr(
    genuine: np.ndarray, impostor: np.ndarray, thresholds: np.ndarray
) -> Tuple[np.ndarray, np.ndarray]:
    """Menghitung FMR dan FNMR secara eksak & hemat memori menggunakan searchsorted."""
    gen_s = np.sort(genuine)
    imp_s = np.sort(impostor)
    fmr = (len(imp_s) - np.searchsorted(imp_s, thresholds, side="left")) / len(imp_s)
    fnmr = np.searchsorted(gen_s, thresholds, side="left") / len(gen_s)
    return fmr, fnmr


def evaluate_10fold_lfw(
    pair_scores: np.ndarray,
    pair_labels: np.ndarray,
    pair_folds: np.ndarray,
    valid_mask: np.ndarray,
) -> Tuple[float, float, float, float]:
    """Protokol resmi LFW 10-Fold Cross-Validation Accuracy."""
    thresholds = np.linspace(-0.2, 1.0, 12001)
    fold_accs: List[float] = []
    fold_threshs: List[float] = []

    for f in range(10):
        tr = valid_mask & (pair_folds != f)
        te = valid_mask & (pair_folds == f)
        if not np.any(tr) or not np.any(te):
            continue

        tr_gen = np.sort(pair_scores[tr & pair_labels])
        tr_imp = np.sort(pair_scores[tr & (~pair_labels)])

        fn = np.searchsorted(tr_gen, thresholds, side="left")
        tp = len(tr_gen) - fn
        tn = np.searchsorted(tr_imp, thresholds, side="left")
        tr_acc = (tp + tn) / (len(tr_gen) + len(tr_imp))

        best_t = float(thresholds[int(np.argmax(tr_acc))])
        te_pred = pair_scores[te] >= best_t
        te_acc = float(np.mean(te_pred == pair_labels[te]))

        fold_accs.append(te_acc)
        fold_threshs.append(best_t)

    return (
        float(np.mean(fold_accs)),
        float(np.std(fold_accs)),
        float(np.mean(fold_threshs)),
        float(np.std(fold_threshs)),
    )


def sample_extended_impostors(
    embeddings: np.ndarray,
    identities: np.ndarray,
    ok_mask: np.ndarray,
    n_samples: int = 2_000_000,
    seed: int = 42,
) -> np.ndarray:
    """
    Membentuk jutaan pasangan impostor lintas identitas dari seluruh gambar unik
    yang lolos deteksi agar estimasi threshold pada FMR 1e-4 dan 1e-5 valid secara statistik.
    """
    valid_embs = embeddings[ok_mask]
    valid_ids = identities[ok_mask]
    _, label_ids = np.unique(valid_ids, return_inverse=True)
    n = len(label_ids)

    rng = np.random.default_rng(seed)
    chunks: List[np.ndarray] = []
    collected = 0
    batch = 500_000

    while collected < n_samples:
        i = rng.integers(0, n, size=batch)
        j = rng.integers(0, n, size=batch)
        valid = label_ids[i] != label_ids[j]
        i, j = i[valid], j[valid]
        need = n_samples - collected
        if len(i) > need:
            i, j = i[:need], j[:need]
        scores = np.sum(valid_embs[i] * valid_embs[j], axis=1, dtype=np.float32)
        chunks.append(scores)
        collected += len(scores)

    return np.concatenate(chunks)


def print_verification_report(
    title: str,
    genuine: np.ndarray,
    impostor: np.ndarray,
    img_fta: float,
    targets: List[float],
    ref_thresholds: List[float],
):
    """Mencetak laporan EER, Youden's J, tabel Target FMR, dan evaluasi threshold tertentu."""
    thresholds = np.linspace(-0.2, 1.0, 12001)
    fmr, fnmr = sweep_fmr_fnmr(genuine, impostor, thresholds)

    eer_idx = int(np.argmin(np.abs(fmr - fnmr)))
    eer = 0.5 * (float(fmr[eer_idx]) + float(fnmr[eer_idx]))
    eer_t = float(thresholds[eer_idx])

    j_idx = int(np.argmax(1.0 - fmr - fnmr))

    print("\n" + "=" * 86)
    print(title)
    print("=" * 86)
    print(
        f"Genuine pairs  : {len(genuine):,} | mean={genuine.mean():.4f}, std={genuine.std():.4f}, "
        f"p1={np.percentile(genuine, 1):.4f}, p5={np.percentile(genuine, 5):.4f}, min={genuine.min():.4f}"
    )
    print(
        f"Impostor pairs : {len(impostor):,} | mean={impostor.mean():.4f}, std={impostor.std():.4f}, "
        f"p99={np.percentile(impostor, 99):.4f}, p99.9={np.percentile(impostor, 99.9):.4f}, max={impostor.max():.4f}"
    )
    print(f"EER            : {eer:.4%} @ threshold = {eer_t:.4f}")
    print(
        f"Max Youden's J : FMR={fmr[j_idx]:.4%}, FNMR={fnmr[j_idx]:.4%} "
        f"@ threshold = {thresholds[j_idx]:.4f}"
    )

    print("\n--- Threshold Optimal berdasarkan Target FMR ---")
    print(
        f"{'Target FMR':<11} | {'Threshold':<9} | {'Actual FMR':<11} | "
        f"{'FNMR':<9} | {'TMR (1-FNMR)':<12} | {'E2E FRR*':<9} | Validitas"
    )
    print("-" * 86)
    for target in targets:
        valid = np.where(fmr <= target)[0]
        if len(valid) == 0:
            continue
        idx = int(valid[0])
        t = float(thresholds[idx])
        afmr = float(fmr[idx])
        afnmr = float(fnmr[idx])
        tmr = 1.0 - afnmr
        e2e_frr = img_fta + (1.0 - img_fta) * afnmr
        note = "OK" if len(impostor) >= int(10 / target) else "Sampel kurang"
        print(
            f"{target:<11.0e} | {t:<9.4f} | {afmr:<11.4%} | "
            f"{afnmr:<9.4%} | {tmr:<12.4%} | {e2e_frr:<9.4%} | {note}"
        )

    print("\n--- Sweep Threshold Tetap (termasuk 0.60 & 0.80 dari worker.py) ---")
    print(f"{'Threshold':<10} | {'FMR':<11} | {'FNMR':<10} | {'TMR':<10} | {'E2E FRR*':<10}")
    print("-" * 62)
    for t in ref_thresholds:
        afmr = float(np.mean(impostor >= t))
        afnmr = float(np.mean(genuine < t))
        e2e_frr = img_fta + (1.0 - img_fta) * afnmr
        tag = ""
        if abs(t - 0.60) < 1e-6:
            tag = "  <-- default_threshold worker.py"
        elif abs(t - 0.80) < 1e-6:
            tag = "  <-- duplicate_threshold worker.py"
        print(f"{t:<10.2f} | {afmr:<11.4%} | {afnmr:<10.4%} | {1 - afnmr:<10.4%} | {e2e_frr:<10.4%}{tag}")
    print("*E2E FRR = Image FTA + (1 - Image FTA) * FNMR")


def print_detection_sensitivity(
    extracted: Dict[str, np.ndarray],
    pair_idx1: np.ndarray,
    pair_idx2: np.ndarray,
    pair_labels: np.ndarray,
    pair_scores: np.ndarray,
):
    """Analisis sensitivitas det_thresh & min_face_size terhadap FTA dan FNMR @ FMR=1e-3."""
    success = extracted["success"]
    det_scores = extracted["det_scores"]
    bbox_ws = extracted["bbox_ws"]
    bbox_hs = extracted["bbox_hs"]
    n_imgs = len(success)
    thresholds = np.linspace(-0.2, 1.0, 12001)

    print("\n" + "=" * 86)
    print("SENSITIVITAS FACE DETECTION (det_thresh & min_face_size) -> FTA vs FNMR")
    print("=" * 86)
    print(
        f"{'det_thresh':<10} | {'min_px':<6} | {'Img FTA':<8} | {'Pair Valid':<11} | "
        f"{'T @ FMR=1e-3':<12} | {'FNMR @ 1e-3':<11} | {'E2E FRR @ 1e-3':<14}"
    )
    print("-" * 86)

    configs = [
        (0.50, 40),
        (0.55, 40),
        (0.60, 40),
        (0.65, 40),
        (0.70, 40),
        (0.75, 40),
        (0.80, 40),
        (0.50, 80),  # Konfigurasi default produksi FaceEngine.py
        (0.65, 80),
        (0.75, 80),
    ]

    for dt, min_px in configs:
        ok = success & (det_scores >= dt) & (bbox_ws >= min_px) & (bbox_hs >= min_px)
        img_fta = 1.0 - (float(np.sum(ok)) / n_imgs)
        p_ok = ok[pair_idx1] & ok[pair_idx2]
        n_valid_pairs = int(np.sum(p_ok))

        gen = pair_scores[p_ok & pair_labels]
        imp = pair_scores[p_ok & (~pair_labels)]
        if len(gen) == 0 or len(imp) == 0:
            continue

        fmr, fnmr = sweep_fmr_fnmr(gen, imp, thresholds)
        valid = np.where(fmr <= 1e-3)[0]
        if len(valid) == 0:
            continue
        i = int(valid[0])
        t_1e3 = float(thresholds[i])
        fnmr_1e3 = float(fnmr[i])
        e2e_frr = img_fta + (1.0 - img_fta) * fnmr_1e3
        tag = " (prod)" if (dt == 0.50 and min_px == 80) else ""
        print(
            f"{dt:<10.2f} | {min_px:<6d} | {img_fta:<8.2%} | {n_valid_pairs:<11,} | "
            f"{t_1e3:<12.4f} | {fnmr_1e3:<11.4%} | {e2e_frr:<14.4%}{tag}"
        )


def evaluate_1toN_openset(
    embeddings: np.ndarray,
    identities: np.ndarray,
    ok_mask: np.ndarray,
    gallery_sizes: List[int],
    seed: int = 42,
):
    """Simulasi Open-Set 1:N Identification untuk beberapa ukuran database karyawan (N)."""
    valid_idxs = np.where(ok_mask)[0]
    by_id: Dict[str, List[int]] = defaultdict(list)
    for idx in valid_idxs:
        by_id[str(identities[idx])].append(int(idx))

    multi_ids = sorted([uid for uid, idxs in by_id.items() if len(idxs) >= 2])
    single_ids = sorted([uid for uid, idxs in by_id.items() if len(idxs) == 1])

    thresholds = np.linspace(0.0, 1.0, 10001)

    for n_gal in gallery_sizes:
        if n_gal >= len(multi_ids):
            continue

        rng = np.random.default_rng(seed)
        shuffled = multi_ids.copy()
        rng.shuffle(shuffled)

        gal_ids = shuffled[:n_gal]
        unk_ids = shuffled[n_gal:] + single_ids

        gal_embs = np.stack([embeddings[by_id[u][0]] for u in gal_ids], axis=0)
        mated_embs_list = []
        mated_true_list = []
        for g_idx, u in enumerate(gal_ids):
            for p_idx in by_id[u][1:]:
                mated_embs_list.append(embeddings[p_idx])
                mated_true_list.append(g_idx)

        unk_embs_list = [embeddings[p_idx] for u in unk_ids for p_idx in by_id[u]]

        mated_mat = np.stack(mated_embs_list, axis=0)
        mated_true = np.array(mated_true_list)
        unk_mat = np.stack(unk_embs_list, axis=0)

        m_scores = mated_mat @ gal_mat_T(gal_embs)
        m_best_idx = np.argmax(m_scores, axis=1)
        m_best_score = m_scores[np.arange(len(mated_mat)), m_best_idx]
        m_correct = m_best_idx == mated_true

        u_scores = unk_mat @ gal_mat_T(gal_embs)
        u_max_score = np.max(u_scores, axis=1)

        rank1 = float(np.mean(m_correct))

        # Cari threshold optimal untuk target FPIR 1e-2 dan 1e-3
        u_sorted = np.sort(u_max_score)
        fpir_curve = (len(u_sorted) - np.searchsorted(u_sorted, thresholds, side="left")) / len(u_sorted)

        print("\n" + "=" * 86)
        print(f"SIMULASI OPEN-SET 1:N IDENTIFICATION (Gallery N={n_gal} karyawan)")
        print("=" * 86)
        print(
            f"Gallery: {n_gal} orang | Mated probes: {len(mated_mat):,} foto | "
            f"Unknown probes: {len(unk_mat):,} foto ({len(unk_ids):,} orang asing)"
        )
        print(f"Rank-1 Accuracy (tanpa threshold): {rank1:.2%}")
        for target_fpir in [1e-2, 1e-3]:
            v = np.where(fpir_curve <= target_fpir)[0]
            if len(v) > 0:
                t_opt = float(thresholds[int(v[0])])
                actual_fpir = float(fpir_curve[int(v[0])])
                tpir = float(np.mean(m_correct & (m_best_score >= t_opt)))
                print(
                    f"  -> Target FPIR <= {target_fpir:.1%}: Threshold = {t_opt:.4f} | "
                    f"Actual FPIR={actual_fpir:.4%}, FNIR={1 - tpir:.4%}, TPIR={tpir:.4%}"
                )

        print(f"\n{'Threshold':<10} | {'FPIR (Asing Lolos)':<20} | {'FNIR (Asli Gagal)':<20} | {'TPIR (Asli Benar)':<18}")
        print("-" * 78)
        for t in [0.30, 0.35, 0.40, 0.45, 0.50, 0.55, 0.60, 0.65]:
            fpir = float(np.mean(u_max_score >= t))
            tpir = float(np.mean(m_correct & (m_best_score >= t)))
            print(f"{t:<10.2f} | {fpir:<20.4%} | {1 - tpir:<20.4%} | {tpir:<18.4%}")


def gal_mat_T(gal_embs: np.ndarray) -> np.ndarray:
    return gal_embs.T


def main():
    parser = argparse.ArgumentParser(description="Evaluasi Threshold Optimal pada LFW pairs.csv")
    parser.add_argument("--pairs-csv", default="pairs.csv", help="Path file LFW pairs.csv")
    parser.add_argument("--lfw-dir", default="lfw-deepfunneled/lfw-deepfunneled", help="Root folder gambar LFW")
    parser.add_argument("--det-model", default="models/det_500m.onnx")
    parser.add_argument("--rec-model", default="models/w600k_mbf.onnx")
    parser.add_argument("--det-thresh", type=float, default=0.50)
    parser.add_argument("--min-face-size", type=int, default=40, help="Default 40 untuk LFW; sensitivitas min=80 tetap dihitung otomatis")
    parser.add_argument("--input-size", type=int, nargs=2, default=[320, 320])
    parser.add_argument("--strict-single", action="store_true", help="Tolak foto yang punya >1 wajah di background (allow_multiple=False)")
    parser.add_argument("--num-threads", type=int, default=4)
    parser.add_argument("--cache", default="lfw_eval_cache_320.npz", help="File cache embedding .npz")
    parser.add_argument("--extended-impostors", type=int, default=2_000_000)
    args = parser.parse_args()

    pairs, unique_rel_paths = load_lfw_pairs(args.pairs_csv, args.lfw_dir)
    print(f"[DATA] Loaded {len(pairs):,} pairs dari {args.pairs_csv} ({len(unique_rel_paths):,} gambar unik)")

    engine = FaceEngine(
        det_model=args.det_model,
        rec_model=args.rec_model,
        det_thresh=args.det_thresh,
        min_face_size=args.min_face_size,
        num_threads=args.num_threads,
    )

    extracted = extract_unique_images(
        engine=engine,
        lfw_root=args.lfw_dir,
        unique_rel_paths=unique_rel_paths,
        input_size=tuple(args.input_size),
        allow_multiple=not args.strict_single,
        cache_path=args.cache,
    )

    # Ringkasan Face Detection
    success = extracted["success"]
    statuses = extracted["statuses"]
    det_scores = extracted["det_scores"]
    bbox_ws = extracted["bbox_ws"]
    bbox_hs = extracted["bbox_hs"]
    latencies = extracted["latencies"]

    n_total = len(success)
    n_ok = int(np.sum(success))
    img_fta = 1.0 - (n_ok / n_total)
    status_counts = Counter(statuses.tolist())

    print("\n" + "=" * 86)
    print("1. RINGKASAN FACE DETECTION (FTA, BBOX, LATENCY)")
    print("=" * 86)
    print(f"Total gambar unik : {n_total:,} | Lolos: {n_ok:,} ({1 - img_fta:.2%}) | FTA = {img_fta:.2%}")
    if n_ok > 0:
        ok_ds = det_scores[success]
        ok_min_side = np.minimum(bbox_ws[success], bbox_hs[success])
        below_80 = int(np.sum(ok_min_side < 80))
        print(
            f"Det Score (OK)    : mean={ok_ds.mean():.4f}, p5={np.percentile(ok_ds, 5):.4f}, "
            f"min={ok_ds.min():.4f}"
        )
        print(
            f"BBox min(w,h)     : median={np.median(ok_min_side):.1f}px, p5={np.percentile(ok_min_side, 5):.1f}px, "
            f"min={ok_min_side.min():.1f}px | <80px: {below_80:,} ({below_80/n_ok:.2%})"
        )
    print(
        f"Latency/gambar    : mean={latencies.mean():.1f} ms, p50={np.percentile(latencies, 50):.1f} ms, "
        f"p95={np.percentile(latencies, 95):.1f} ms"
    )
    print("Breakdown status:")
    for k, v in status_counts.most_common():
        print(f"  - {k:<16}: {v:,} ({v / n_total:.2%})")

    # Hitung skor Cosine Similarity untuk seluruh 6.000 pasang di pairs.csv
    path_to_idx = {p: i for i, p in enumerate(unique_rel_paths)}
    pair_idx1 = np.array([path_to_idx[p1] for p1, _, _, _ in pairs], dtype=np.int64)
    pair_idx2 = np.array([path_to_idx[p2] for _, p2, _, _ in pairs], dtype=np.int64)
    pair_labels = np.array([is_same for _, _, is_same, _ in pairs], dtype=bool)
    pair_folds = np.array([f for _, _, _, f in pairs], dtype=np.int64)

    embeddings = extracted["embeddings"]
    pair_valid = success[pair_idx1] & success[pair_idx2]
    pair_scores = np.sum(embeddings[pair_idx1] * embeddings[pair_idx2], axis=1, dtype=np.float32)

    n_valid_pairs = int(np.sum(pair_valid))
    n_valid_gen = int(np.sum(pair_valid & pair_labels))
    n_valid_imp = int(np.sum(pair_valid & (~pair_labels)))
    print(
        f"\n[PAIRS.CSV] Valid pairs: {n_valid_pairs:,}/{len(pairs):,} "
        f"(Genuine={n_valid_gen:,}, Impostor={n_valid_imp:,})"
    )

    # 10-Fold LFW CV Accuracy
    acc_mean, acc_std, t_mean, t_std = evaluate_10fold_lfw(
        pair_scores, pair_labels, pair_folds, pair_valid
    )
    print(
        f"[LFW 10-FOLD CV] Accuracy = {acc_mean:.2%} ± {acc_std:.2%} "
        f"| Best Threshold = {t_mean:.4f} ± {t_std:.4f}"
    )

    # Sensitivitas det_thresh & min_face_size
    print_detection_sensitivity(extracted, pair_idx1, pair_idx2, pair_labels, pair_scores)

    # 2. Laporan resmi 6.000 pasang pairs.csv
    lfw_gen = pair_scores[pair_valid & pair_labels]
    lfw_imp = pair_scores[pair_valid & (~pair_labels)]
    ref_thresholds = [0.20, 0.25, 0.30, 0.35, 0.40, 0.45, 0.50, 0.55, 0.60, 0.65, 0.70, 0.80]
    print_verification_report(
        title="2. EVALUASI RESMI LFW pairs.csv (3.000 Genuine vs 3.000 Impostor)",
        genuine=lfw_gen,
        impostor=lfw_imp,
        img_fta=img_fta,
        targets=[1e-1, 1e-2, 1e-3],
        ref_thresholds=ref_thresholds,
    )

    # 3. Laporan Extended Impostor (2.000.000 pasangan lintas identitas)
    ext_imp = sample_extended_impostors(
        embeddings=embeddings,
        identities=extracted["identities"],
        ok_mask=success,
        n_samples=args.extended_impostors,
    )
    print_verification_report(
        title=f"3. EVALUASI EXTENDED IMPOSTOR (3.000 Genuine pairs.csv vs {len(ext_imp):,} Impostor Pairs)",
        genuine=lfw_gen,
        impostor=ext_imp,
        img_fta=img_fta,
        targets=[1e-1, 1e-2, 1e-3, 1e-4, 1e-5],
        ref_thresholds=ref_thresholds,
    )

    # 4. Simulasi Open-Set 1:N (Identify)
    evaluate_1toN_openset(
        embeddings=embeddings,
        identities=extracted["identities"],
        ok_mask=success,
        gallery_sizes=[100, 500],
    )


if __name__ == "__main__":
    main()
