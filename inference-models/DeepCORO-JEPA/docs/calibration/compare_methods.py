"""Per-segment calibration of prob_significant to P(reference >= 70%, left main >= 50%) on the v19 validation export.

Compares isotonic regression, Platt scaling on logit(p) and monotone quantile binning, cross-fitted on a patient split
(2 folds by SHA-256 of the anonymised patient id, as for the severe display thresholds; plus 5 folds for stability).
Writes metrics.json (cross-fitted) and val_clean.pkl for the two other scripts. Run in the deepcoro-jepa image (CPU
only, no GPU) with pyarrow on PYTHONPATH, mounting a work directory with these scripts at /w/fit, the export directory
at /data and inference-models/DeepCORO-JEPA at /be:
  docker run --rm --network none --entrypoint bash -v $WORK:/w -v $EXPORTS:/data:ro -v $JEPA:/be:ro \
    heartwisehub/deepcoro-jepa:2.2.2 -c "PYTHONPATH=/w/pyarrow_deps python -W ignore /w/fit/compare_methods.py"
"""
import hashlib, json, sys
import numpy as np, pandas as pd
from sklearn.isotonic import IsotonicRegression
from sklearn.linear_model import LogisticRegression

SRC = "/data/v19e2_val_segment_predictions_with_probs.parquet"
df = pd.read_parquet(SRC, columns=["segment", "prob_significant", "reference_stenosis", "patient_id_anon",
                                   "prob_significant_threshold"])
df = df[(df.segment != "lvp") & (df.reference_stenosis >= 0)].copy()
df["y"] = np.where(df.segment == "left_main", df.reference_stenosis >= 50, df.reference_stenosis >= 70)
H = df.patient_id_anon.map(lambda s: int(hashlib.sha256(s.encode()).hexdigest(), 16))
df["fold2"] = H % 2
df["fold5"] = H % 5
lg = lambda p: np.log(np.clip(p, 1e-6, 1 - 1e-6) / (1 - np.clip(p, 1e-6, 1 - 1e-6)))


def fit_iso(p, y):
    m = IsotonicRegression(y_min=0, y_max=1, increasing=True, out_of_bounds="clip").fit(p, y)
    return m.predict, (m.X_thresholds_, m.y_thresholds_)


def fit_cir(p, y):
    """Centred isotonic regression (Oron & Flournoy 2017): PAVA blocks, then linear interpolation between the block
    centres (weighted mean p, block rate) instead of flat steps; flat outside the first and last centres."""
    m = IsotonicRegression(y_min=0, y_max=1, increasing=True, out_of_bounds="clip").fit(p, y)
    fitted = m.predict(p)
    o = np.argsort(p, kind="mergesort")
    ps, fs = p[o], fitted[o]
    xs, ys = [], []
    start = 0
    for i in range(1, len(ps) + 1):
        if i == len(ps) or fs[i] != fs[start]:
            xs.append(float(ps[start:i].mean())); ys.append(float(fs[start]))
            start = i
    xs, ys = np.array(xs), np.array(ys)
    return (lambda q: np.interp(q, xs, ys)), (xs, ys)


def fit_platt(p, y):
    m = LogisticRegression(C=1e6).fit(lg(p)[:, None], y)
    return (lambda q: m.predict_proba(lg(q)[:, None])[:, 1]), (float(m.coef_[0, 0]), float(m.intercept_[0]))


def fit_bins(p, y, k=10):
    # quantile bins of p, bin rates made monotone (pool adjacent violators via isotonic on bin centres), linear between
    edges = np.unique(np.quantile(p, np.linspace(0, 1, k + 1)))
    idx = np.clip(np.searchsorted(edges, p, side="right") - 1, 0, len(edges) - 2)
    xs = np.array([np.median(p[idx == i]) for i in range(len(edges) - 1) if (idx == i).any()])
    rs = np.array([y[idx == i].mean() for i in range(len(edges) - 1) if (idx == i).any()])
    ws = np.array([(idx == i).sum() for i in range(len(edges) - 1) if (idx == i).any()])
    rs = IsotonicRegression().fit(xs, rs, sample_weight=ws).predict(xs)
    return (lambda q: np.interp(q, xs, rs)), (xs, rs)


def ece(pred, y, k=10):
    """Expected calibration error with 10 equal-count bins of the prediction (cross-fitted predictions)."""
    o = np.argsort(pred)
    out = 0.0
    for b in np.array_split(o, k):
        if len(b):
            out += len(b) / len(pred) * abs(pred[b].mean() - y[b].mean())
    return out


def ece_flagged(pred, y, flag):
    return ece(pred[flag], y[flag], 5) if flag.sum() >= 25 else float("nan")


METHODS = {"isotonic": fit_iso, "cir": fit_cir, "platt": fit_platt, "binned10": fit_bins}
rows = []
for seg, g in df.groupby("segment", sort=False):
    p, y = g.prob_significant.values, g.y.values.astype(float)
    flag = p > g.prob_significant_threshold.values
    r = {"segment": seg, "n": len(g), "positives": int(y.sum()), "prevalence": round(y.mean(), 4), "flagged": int(flag.sum()),
         "flag_ppv": round(y[flag].mean(), 3) if flag.any() else None}
    for method, fn in METHODS.items():
        for folds in ("fold2", "fold5"):
            cf = np.zeros(len(g))
            for f in sorted(g[folds].unique()):
                te = g[folds].values == f
                pred, _ = fn(p[~te], y[~te])
                cf[te] = pred(p[te])
            r[f"{method}_{folds}_ece"] = round(ece(cf, y), 4)
            r[f"{method}_{folds}_brier"] = round(float(np.mean((cf - y) ** 2)), 4)
            r[f"{method}_{folds}_ece_flagged"] = round(ece_flagged(cf, y, flag), 4)
            if folds == "fold2":
                r[f"{method}_fold2_mean_flagged"] = round(cf[flag].mean(), 3) if flag.any() else None
    r["raw_ece"] = round(ece(p, y), 4)
    rows.append(r)
out = pd.DataFrame(rows)
pd.set_option("display.width", 250); pd.set_option("display.max_columns", 60)
cols = ["segment", "n", "positives", "flagged", "flag_ppv", "raw_ece"] + [f"{m}_fold2_ece" for m in METHODS] + \
       [f"{m}_fold5_ece" for m in METHODS] + [f"{m}_fold2_brier" for m in METHODS] + [f"{m}_fold2_ece_flagged" for m in METHODS]
print(out[cols].to_string(index=False))
print("mean", {c: round(out[c].mean(), 4) for c in cols[5:]})
out.to_json("/w/fit/metrics.json", orient="records", indent=1)

# anchors
for seg, p in (("prox_lad", 0.137), ("prox_lcx", 0.248), ("mid_lad", 0.758)):
    g = df[df.segment == seg]
    for method, fn in METHODS.items():
        pred, k = fn(g.prob_significant.values, g.y.values.astype(float))
        print(seg, p, method, round(float(pred(np.array([p]))[0]), 3), "knots", len(k[0]) if method in ("isotonic","cir","binned10") else 2)
df.to_pickle("/w/fit/val_clean.pkl")
