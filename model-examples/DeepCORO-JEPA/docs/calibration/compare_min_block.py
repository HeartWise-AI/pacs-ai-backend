"""Centred isotonic regression with a minimum block size of 1, 50, 100, 200 and 400 segments: patient-split cross-fitted
calibration error (all segments and 'possible' segments) and the anchors. Run after compare_methods.py, same mounts."""
import json, numpy as np, pandas as pd
from sklearn.isotonic import IsotonicRegression
df = pd.read_pickle("/w/fit/val_clean.pkl")
SEV = json.load(open("/be/data/severe_display_thresholds.json"))["segments"]
def cir(p, y, m):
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
def ece(pred, y, k):
    o = np.argsort(pred); return float(sum(len(b)/len(pred)*abs(pred[b].mean()-y[b].mean()) for b in np.array_split(o, k) if len(b)))
for m in (1, 50, 100, 200, 400):
    allp, ally, segE, segEp = [], [], [], []; nk = []
    for seg, g in df.groupby("segment"):
        p, y = g.prob_significant.values, g.y.values.astype(float); flag = p > g.prob_significant_threshold.values
        t = SEV[seg]["severe_threshold"]; poss = flag & ~(p > t) if t is not None else flag
        pr = np.zeros(len(g))
        for fo in (0, 1):
            te = g.fold2.values == fo; xs, rs = cir(p[~te], y[~te], m); pr[te] = np.interp(p[te], xs, rs)
        segE.append(ece(pr, y, 10)); 
        if poss.sum() >= 25: segEp.append(ece(pr[poss], y[poss], 5))
        allp.append(pr[poss]); ally.append(y[poss]); nk.append(len(cir(p, y, m)[0]))
    P, Y = np.concatenate(allp), np.concatenate(ally)
    rel = pd.DataFrame({"p": P, "y": Y}).assign(b=lambda d: pd.cut(d.p, [0,.1,.2,.3,.4,.5,1.01], right=False)).groupby("b", observed=True).agg(n=("y","size"), c=("p","mean"), o=("y","mean")).round(3)
    print(f"m={m} mean ece_all={np.mean(segE):.4f} mean ece_possible={np.mean(segEp):.4f} max ece_possible={np.max(segEp):.4f} knots={min(nk)}-{max(nk)}")
    print(rel.T.to_string())
    for seg, q in (("prox_lad", 0.137), ("prox_lcx", 0.248), ("mid_lad", 0.758)):
        g = df[df.segment == seg]; xs, rs = cir(g.prob_significant.values, g.y.values.astype(float), m); print("  anchor", seg, round(float(np.interp(q, xs, rs)), 3))
