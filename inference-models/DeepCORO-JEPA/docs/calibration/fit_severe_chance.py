"""Fits the shipped per-segment chance calibration (centred isotonic regression of reference >= 70%, left main >= 50%,
on prob_significant) on all v19 validation segments and writes data/severe_chance_calibration.json with the
patient-split cross-fitted calibration error. Run after compare_methods.py (reads /w/fit/val_clean.pkl), same mounts;
writes /w/fit/severe_chance_calibration.json (shipped as data/severe_chance_calibration.json with the knot arrays on one line)."""
import hashlib, json, sys
import numpy as np, pandas as pd
sys.path.insert(0, "/w/fit")
from sklearn.isotonic import IsotonicRegression

df = pd.read_pickle("/w/fit/val_clean.pkl")
SEV = json.load(open("/be/data/severe_display_thresholds.json"))["segments"]


MIN_BLOCK = 50


def cir(p, y, m=MIN_BLOCK):
    """PAVA blocks merged until each holds >= m segments (into the neighbour of closest rate), then the block centres."""
    o = np.argsort(p, kind="mergesort"); ps, ys = p[o], y[o]
    f = IsotonicRegression(y_min=0, y_max=1).fit(ps, ys).predict(ps)
    blocks = []; s = 0
    for i in range(1, len(ps) + 1):
        if i == len(ps) or f[i] != f[s]: blocks.append([s, i]); s = i
    # merge blocks smaller than m with the neighbour whose rate is closest
    changed = True
    while changed and len(blocks) > 1:
        changed = False
        sizes = [b[1] - b[0] for b in blocks]
        k = int(np.argmin(sizes))
        if sizes[k] >= m: break
        rate = lambda b: ys[b[0]:b[1]].mean()
        if k == 0: j = 1
        elif k == len(blocks) - 1: j = k - 1
        else: j = k - 1 if abs(rate(blocks[k-1]) - rate(blocks[k])) <= abs(rate(blocks[k+1]) - rate(blocks[k])) else k + 1
        a, b = sorted((k, j)); blocks[a] = [blocks[a][0], blocks[b][1]]; del blocks[b]; changed = True
    xs = np.array([ps[a:b].mean() for a, b in blocks]); rs = np.array([ys[a:b].mean() for a, b in blocks])
    rs = np.maximum.accumulate(rs)
    return xs, rs

def knots(xs, ys):
    """Rounded knots (x 5 decimals, y 4 decimals), x strictly increasing (a knot that rounds onto the previous x
    keeps the larger y), y non-decreasing."""
    kx, ky = [], []
    for x, y in zip(xs, ys):
        x, y = round(float(x), 5), round(float(y), 4)
        if kx and x <= kx[-1]:
            ky[-1] = max(ky[-1], y); continue
        kx.append(x); ky.append(max(y, ky[-1]) if ky else y)
    return kx, ky


def ece(pred, y, k):
    o = np.argsort(pred)
    return float(sum(len(b) / len(pred) * abs(pred[b].mean() - y[b].mean()) for b in np.array_split(o, k) if len(b)))


def interp(q, kx, ky):
    return np.interp(q, kx, ky)


segments, pooled_flag = {}, []
for seg, g in df.groupby("segment", sort=False):
    p, y = g.prob_significant.values, g.y.values.astype(float)
    flag = p > g.prob_significant_threshold.values
    sev_t = SEV[seg]["severe_threshold"]
    possible = flag & ~(p > sev_t) if sev_t is not None else flag
    cv = {}
    for name, col in (("2fold", "fold2"), ("5fold", "fold5")):
        pred = np.zeros(len(g))
        for f in sorted(g[col].unique()):
            te = g[col].values == f
            kx, ky = knots(*cir(p[~te], y[~te]))
            pred[te] = interp(p[te], kx, ky)
        cv[name] = pred
    pr = cv["2fold"]
    pooled_flag.append(pd.DataFrame({"pred": pr[possible], "y": y[possible]}))
    kx, ky = knots(*cir(p, y))
    segments[seg] = {
        "knots": {"prob_significant": kx, "p_severe": ky},
        "n": int(len(g)), "positives": int(y.sum()), "prevalence": round(float(y.mean()), 4),
        "possible_n": int(possible.sum()),
        "cross_fitted": {
            "ece_all": round(ece(pr, y, 10), 4),
            "ece_all_5fold": round(ece(cv["5fold"], y, 10), 4),
            "brier": round(float(np.mean((pr - y) ** 2)), 4),
            "ece_possible": round(ece(pr[possible], y[possible], 5), 4) if possible.sum() >= 25 else None,
            "mean_chance_possible": round(float(pr[possible].mean()), 3) if possible.any() else None,
            "observed_possible": round(float(y[possible].mean()), 3) if possible.any() else None,
        },
    }
    print(f"{seg:14s} knots={len(kx):3d} n_possible={possible.sum():5d} ece_all={segments[seg]['cross_fitted']['ece_all']:.4f} "
          f"ece_possible={segments[seg]['cross_fitted']['ece_possible']} mean_pred_possible={segments[seg]['cross_fitted']['mean_chance_possible']} "
          f"obs={segments[seg]['cross_fitted']['observed_possible']}")

pf = pd.concat(pooled_flag)
bins = [0, .1, .2, .3, .4, .5, 1.01]
pf["bin"] = pd.cut(pf.pred, bins, right=False)
rel = pf.groupby("bin", observed=True).agg(n=("y", "size"), mean_chance=("pred", "mean"), observed=("y", "mean")).round(3)
print(rel)
reliability = [{"chance_bin": str(i), "n": int(r.n), "mean_chance": float(r.mean_chance), "observed": float(r.observed)}
               for i, r in rel.iterrows()]
out = {
    "version": "cir1",
    "model_version": "v19",
    "description": ("Per-segment calibration of DeepCORO-JEPA v19 prob_significant to the chance that the report "
                    "stenosis is >= 70% (left main >= 50%): p_severe_calibrated, shown as 'chance >= 70%' on segments "
                    "flagged significant but shown below 70% (left main 50%). Display only: stenosis_pct, display_pct, "
                    "prob_significant, the thresholds and the flags are unchanged."),
    "method": ("Centred isotonic regression (Oron and Flournoy 2017): per segment, pool-adjacent-violators isotonic "
               "regression of the binary label on prob_significant, blocks smaller than 50 segments merged into the "
               "neighbour of closest rate, then linear interpolation between the block centres (mean "
               "prob_significant of each block, block rate) instead of flat steps; constant below the first and "
               "above the last knot. The 50-segment minimum removed an over-confident tail of the unmerged fit "
               "(cross-fitted chance >= 50% among 'possible' segments: 37 with mean 0.68, observed 0.35) and lowered "
               "the mean cross-fitted error (all segments 0.0067 -> 0.0060, 'possible' segments 0.0273 -> 0.0268); "
               "100 and more segments per block coarsened the fit (0.0080 and 0.0135). Chosen over plain isotonic regression (flat steps, e.g. proximal LCx "
               "jumps from 26% to 33% across one block edge near P 0.25), Platt scaling on logit(P) (two parameters "
               "per segment, under-estimates proximal LAD and LCx at P 0.14-0.25 by 5-6 points; cross-fitted error on "
               "flagged segments 0.040 and 0.041 against 0.017 and 0.010) and 10 quantile bins (coarser; mean "
               "cross-fitted error on flagged segments 0.033 against 0.021)."),
    "label": "report stenosis >= 70% (left main >= 50%)",
    "approved": "2026-11-30, principal investigator (design: 'possible significant lesion' state with its chance >= 70%)",
    "provenance": {
        "source": "/mnt/data1/models/DeepCORO_JEPA/v19/exports/v19e2_val_segment_predictions_with_probs.parquet",
        "split": "validation only (v19 epoch 2 export v19e2; no test data)",
        "rows": "segments with a reference (reference_stenosis >= 0), posterior LV branch excluded; 4,647 per segment",
        "fit": "knots fitted on all validation segments of the segment (x rounded to 5 decimals, y to 4)",
        "cross_fitting": ("calibration error measured on a patient split: two folds by SHA-256 of the anonymised "
                          "patient id (fit on one fold, predict the other; same split as severe_display_thresholds), "
                          "and five folds of the same hash for ece_all_5fold"),
        "metrics": ("ece_all: expected calibration error over all segments, 10 equal-count bins of the cross-fitted "
                    "chance; ece_possible: same, 5 bins, over the segments that would be shown 'possible significant "
                    "lesion' (flagged at prob_threshold, not above the severe display threshold; null below 25); "
                    "brier: Brier score; mean_chance_possible / observed_possible: mean cross-fitted chance and "
                    "observed rate in that group"),
        "script": "docs/calibration/compare_methods.py, compare_min_block.py (method and block-size comparison) and fit_severe_chance.py (this file), 2026-11-30",
    },
    "reliability_possible_pooled": reliability,
    "segments": segments,
}
open("/w/fit/severe_chance_calibration.json", "w").write(json.dumps(out, indent=1) + "\n")
# anchors
for seg, q in (("prox_lad", 0.137), ("prox_lcx", 0.248), ("mid_lad", 0.758)):
    k = segments[seg]["knots"]
    print("anchor", seg, q, round(float(np.interp(q, k["prob_significant"], k["p_severe"])), 3))
