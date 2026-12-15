"""Where the SCAD score comes from: per-series contributions and a coarse heat map per series.

The model mean-pools the encoder tokens of every video (over tokens, then over the valid videos) and applies one
linear head. The SCAD logit is therefore exactly

    logit = b + sum over valid videos n and tokens l of  w . x[n, l] / (L * n_valid)

so each token's share of the logit, c[n, l] = w . x[n, l] / (L * n_valid), is an exact decomposition, not an
approximation. A series' contribution is the sum of its tokens. The MViT encoder emits one summary token followed
by an 8 x 7 x 7 (time x height x width) grid for the 16 x 224 x 224 input; the grid tokens give the map: averaged
over the clip (the contribution hardly changes over time) and centred on the series' mean cell (a large shared part
is the same everywhere and says nothing about location), drawn on the clip's most opacified sampled frame.

Tokens come out of self-attention, so a cell's value also carries context from the rest of the clip: the map shows
where the model's signal sits, not a validated lesion localisation.

The stored form (``predictions.attribution``) is checked by :func:`stored_attribution` before render-report draws
it: exact keys, bounded numbers, a known structure name, and a JPEG for each image.
"""
from __future__ import annotations

import base64
import binascii
import html
from typing import Optional, Sequence

import numpy as np

from report_input import fail, member, number

METHOD = "token-contribution/1"
GRID = (8, 7, 7)  # MViT-v2-S output tokens for 16 frames at 224 px, after the summary token
FRAMES = 16
MAX_SERIES = 4
STRUCTURES = ("Left Coronary", "Right Coronary")
STRUCTURE_FR = {"Left Coronary": "Coronaire gauche", "Right Coronary": "Coronaire droite"}
IMAGE_SIDE = 384  # longest side of a stored image, px
JPEG_QUALITY = 82
MAX_IMAGE_BASE64 = 120_000  # characters of one stored image
CONTRIBUTION_LIMIT = 1000.0
SERIES_KEYS = {"seriesNumber", "structure", "contribution", "frame", "image"}


# -- computation ---------------------------------------------------------------------------------------------------

def token_contributions(tokens: np.ndarray, weight: np.ndarray, n_valid: int) -> np.ndarray:
    """c[n, l] = w . x[n, l] / (L * n_valid) for the valid videos. ``tokens`` is [N, L, D], ``weight`` [D]."""
    n, length, _ = tokens.shape
    return (tokens @ weight) / float(length * max(n_valid, 1))


def spatial_map(grid: np.ndarray) -> np.ndarray:
    """[H, W] map of a series' [T, H, W] contribution grid: averaged over the clip, then centred on the series' own
    mean cell, so it shows where in the image the series contributes more than its average."""
    spatial = grid.mean(axis=0)
    return spatial - spatial.mean()


def most_opacified_frame(frames: np.ndarray) -> int:
    """Index of the sampled frame with the most contrast filling: the one with the most thin dark structure
    (black-hat of the grey frame at 256 px), which is where the injected vessels are best seen."""
    import cv2 as cv

    grey = frames.astype(np.float32)
    if grey.ndim == 4:
        grey = grey.mean(axis=3)
    kernel = cv.getStructuringElement(cv.MORPH_ELLIPSE, (15, 15))
    scores = [
        float(cv.morphologyEx(cv.resize(np.clip(f, 0, 255).astype(np.uint8), (256, 256), interpolation=cv.INTER_AREA),
                              cv.MORPH_BLACKHAT, kernel).mean())
        for f in grey
    ]
    return int(np.argmax(scores))


def overlay(frame: np.ndarray, heat: np.ndarray) -> np.ndarray:
    """Frame (H x W x 3 or H x W, uint8) with a 0..1 heat grid upsampled over it (red = high). RGB uint8 out."""
    import cv2 as cv

    if frame.ndim == 2:
        frame = np.repeat(frame[..., None], 3, axis=2)
    h, w = frame.shape[:2]
    scale = IMAGE_SIDE / max(h, w)
    if scale < 1:
        frame = cv.resize(frame, (max(1, round(w * scale)), max(1, round(h * scale))), interpolation=cv.INTER_AREA)
        h, w = frame.shape[:2]
    up = np.clip(cv.resize(heat.astype(np.float32), (w, h), interpolation=cv.INTER_CUBIC), 0.0, 1.0)
    colour = cv.cvtColor(cv.applyColorMap((up * 255).astype(np.uint8), cv.COLORMAP_JET), cv.COLOR_BGR2RGB)
    # Only the upper part of the map is coloured, lightly, so the vessels stay readable.
    alpha = (0.55 * np.clip((up - 0.25) / 0.75, 0.0, 1.0))[..., None]
    return (frame.astype(np.float32) * (1 - alpha) + colour.astype(np.float32) * alpha).clip(0, 255).astype(np.uint8)


def jpeg_base64(image: np.ndarray) -> str:
    """JPEG in base64 within MAX_IMAGE_BASE64 characters (lower quality, then smaller, when a frame is noisy)."""
    import cv2 as cv

    bgr = cv.cvtColor(image, cv.COLOR_RGB2BGR)
    while True:
        for quality in (JPEG_QUALITY, 70, 55, 40):
            ok, buf = cv.imencode(".jpg", bgr, [cv.IMWRITE_JPEG_QUALITY, quality])
            if not ok:
                raise ValueError("JPEG encoding failed")
            encoded = base64.b64encode(buf.tobytes()).decode("ascii")
            if len(encoded) <= MAX_IMAGE_BASE64:
                return encoded
        h, w = bgr.shape[:2]
        if max(h, w) <= 64:
            raise ValueError("JPEG too large")
        bgr = cv.resize(bgr, (max(1, w * 3 // 4), max(1, h * 3 // 4)), interpolation=cv.INTER_AREA)


def build(
    tokens: np.ndarray,
    weight: np.ndarray,
    frames: Sequence[np.ndarray],
    series: Sequence[dict],
) -> Optional[dict]:
    """The stored attribution for the valid videos, or None when the token layout is not the expected grid.

    ``tokens`` [n_valid, L, D] (valid videos only), ``weight`` [D] of the scad head, ``frames[n]`` the 16 sampled
    display frames of video n (uint8, model order), ``series[n]`` {"seriesNumber", "structure"}.
    """
    n_valid, length, _ = tokens.shape
    cells = int(np.prod(GRID))
    if n_valid < 1 or n_valid > MAX_SERIES or length not in (cells, cells + 1) or len(frames) != n_valid:
        return None
    contrib = token_contributions(tokens, weight, n_valid)  # [n_valid, L]
    grids = contrib[:, length - cells:].reshape((n_valid,) + GRID)
    # Every cell carries a large shared component, which says nothing about where the signal is, and the
    # contribution hardly changes over the clip. So each map is the clip average centred on the series' own mean
    # cell (red = this region contributes more than the rest of the image); the scale is shared by all series. The
    # per-series totals stay the exact, uncentred sums.
    maps = [np.clip(spatial_map(g), 0, None) for g in grids]
    vmax = max(float(m.max()) for m in maps)
    out = []
    for i in range(n_valid):
        heat = maps[i] / vmax if vmax > 0 else np.zeros(GRID[1:])
        frame_index = most_opacified_frame(np.asarray(frames[i]))
        info = series[i] if i < len(series) else {}
        number_ = info.get("seriesNumber")
        structure = info.get("structure")
        out.append({
            "seriesNumber": int(number_) if isinstance(number_, int) and 0 <= number_ <= 99999 else None,
            "structure": structure if structure in STRUCTURES else None,
            "contribution": round(float(contrib[i].sum()), 3),
            "frame": int(frame_index),
            "image": jpeg_base64(overlay(np.asarray(frames[i][frame_index]), heat)),
        })
    return {"method": METHOD, "grid": list(GRID), "series": out}


# -- stored form ---------------------------------------------------------------------------------------------------

def stored_attribution(node) -> dict:
    """A clean copy of a stored ``predictions.attribution``; anything this model would not write raises ResultError."""
    path = "predictions.attribution"
    if not isinstance(node, dict) or set(node) != {"method", "grid", "series"}:
        fail(path, "must have exactly the keys method, grid, series")
    if node["method"] != METHOD:
        fail(f"{path}.method", f"must be {METHOD}")
    if not isinstance(node["grid"], list) or [type(v) for v in node["grid"]] != [int] * 3 or tuple(node["grid"]) != GRID:
        fail(f"{path}.grid", f"must be {list(GRID)}")
    rows = node["series"]
    if not isinstance(rows, list) or not 1 <= len(rows) <= MAX_SERIES:
        fail(f"{path}.series", f"must list 1 to {MAX_SERIES} series")
    clean = []
    for index, row in enumerate(rows):
        where = f"{path}.series[{index}]"
        if not isinstance(row, dict) or set(row) != SERIES_KEYS:
            fail(where, f"must have exactly the keys {', '.join(sorted(SERIES_KEYS))}")
        series_number = row["seriesNumber"]
        if series_number is not None and (type(series_number) is not int or not 0 <= series_number <= 99999):
            fail(f"{where}.seriesNumber", "must be null or a whole number from 0 to 99999")
        if row["structure"] is not None and row["structure"] not in STRUCTURES:
            fail(f"{where}.structure", f"must be null or one of {', '.join(STRUCTURES)}")
        frame = row["frame"]
        if type(frame) is not int or not 0 <= frame < FRAMES:
            fail(f"{where}.frame", f"must be a whole number from 0 to {FRAMES - 1}")
        image = row["image"]
        if not isinstance(image, str) or not 0 < len(image) <= MAX_IMAGE_BASE64:
            fail(f"{where}.image", f"must be a JPEG in base64 of at most {MAX_IMAGE_BASE64} characters")
        try:
            raw = base64.b64decode(image, validate=True)
        except (binascii.Error, ValueError):
            fail(f"{where}.image", "must be base64")
        if not (raw.startswith(b"\xff\xd8\xff") and raw.rstrip(b"\x00").endswith(b"\xff\xd9")):
            fail(f"{where}.image", "must be a JPEG")
        clean.append({
            "seriesNumber": series_number,
            "structure": row["structure"],
            "contribution": number(row["contribution"], f"{where}.contribution",
                                   -CONTRIBUTION_LIMIT, CONTRIBUTION_LIMIT, 3),
            "frame": frame,
            "image": image,
        })
    return {"method": METHOD, "grid": list(GRID), "series": clean}


# -- report section ------------------------------------------------------------------------------------------------

def _label(row: dict, lang: str) -> str:
    n = row["seriesNumber"]
    name = (f"Series {n}" if lang == "en" else f"Série {n}") if n is not None else ("Series" if lang == "en" else "Série")
    structure = row["structure"]
    if structure:
        name += " · " + (structure if lang == "en" else STRUCTURE_FR[structure])
    return name


def render_section(attribution: Optional[dict]) -> str:
    """HTML for the report; empty when the result has no attribution. Every value was checked or is a constant."""
    if not attribution:
        return ""
    rows = attribution["series"]
    top = max(abs(r["contribution"]) for r in rows) or 1.0
    leader = max(range(len(rows)), key=lambda i: rows[i]["contribution"])
    bars = []
    for i, r in enumerate(rows):
        width = max(2.0, 100.0 * abs(r["contribution"]) / top)
        cls = "bar-pos" if r["contribution"] >= 0 else "bar-neg"
        mark = " lead" if i == leader and r["contribution"] > 0 else ""
        bars.append(
            f'<div class="arow{mark}"><div class="alabel"><span lang="en">{html.escape(_label(r, "en"))}</span>'
            f'<span class="translation" lang="fr">{html.escape(_label(r, "fr"))}</span></div>'
            f'<div class="atrack"><div class="{cls}" style="width:{width:.1f}%"></div></div>'
            f'<div class="avalue">{r["contribution"]:+.2f}</div></div>'
        )
    tiles = []
    for i, r in enumerate(rows):
        mark = " lead" if i == leader and r["contribution"] > 0 else ""
        tiles.append(
            f'<figure class="amap{mark}"><img alt="{html.escape(_label(r, "en"))}" '
            f'src="data:image/jpeg;base64,{r["image"]}">'
            f'<figcaption><strong>{html.escape(_label(r, "fr"))}</strong> · image {r["frame"] + 1}/{FRAMES} · '
            f'{r["contribution"]:+.2f}</figcaption></figure>'
        )
    return f"""
 <div class="attr"><h2>Where the score comes from / Origine du score</h2>
 <p lang="en">Contribution of each series to the SCAD score (log-odds; positive pushes toward SCAD). The contributions
 add up, with the model's constant, to the score.</p>
 <p lang="fr" class="translation">Contribution de chaque série au score de DCS (log-cote ; positif = vers une DCS). Les
 contributions, avec la constante du modèle, s'additionnent pour donner le score.</p>
 <div class="abars">{''.join(bars)}</div>
 <p lang="en">Heat map: the regions of each series that push the score toward SCAD more than the rest of its image,
 averaged over the clip and drawn on its frame with the most contrast (red = strongest, same scale for all series).
 Coarse 7 × 7 grid.</p>
 <p lang="fr" class="translation">Carte de chaleur : les régions de chaque série qui poussent le score vers une DCS
 plus que le reste de l'image, moyennées sur la séquence et affichées sur l'image la plus opacifiée (rouge = plus
 fort, même échelle pour toutes les séries). Grille grossière 7 × 7.</p>
 <div class="amaps">{''.join(tiles)}</div>
 <p class="anote" lang="en">The model was not trained to localise lesions and the map is not validated for
 localisation; each cell also carries context from the rest of the clip. Research use only.</p>
 <p class="anote translation" lang="fr">Le modèle n'a pas été entraîné à localiser les lésions et la carte n'est pas
 validée pour la localisation ; chaque cellule tient aussi compte du reste de la séquence. Usage en recherche
 seulement.</p></div>"""


SECTION_CSS = """
 .attr{margin-top:22px} .attr p{margin:6px 0}
 .abars{margin:10px 0 14px} .arow{display:grid;grid-template-columns:minmax(0,1.3fr) minmax(0,2fr) 64px;gap:10px;align-items:center;padding:5px 0}
 .arow.lead .alabel{font-weight:600} .atrack{background:#eef1f4;border-radius:4px;height:12px;overflow:hidden}
 .bar-pos{background:#c0392b;height:100%} .bar-neg{background:#27ae60;height:100%} .avalue{text-align:right;font-variant-numeric:tabular-nums}
 .amaps{display:grid;grid-template-columns:repeat(auto-fill,minmax(200px,1fr));gap:12px;margin:10px 0}
 .amap{margin:0;border:1px solid #e3e7eb;border-radius:8px;overflow:hidden;background:#000}
 .amap.lead{border:2px solid #c0392b} .amap img{display:block;width:100%;height:auto}
 .amap figcaption{background:#fff;padding:6px 8px;font-size:13px} .anote{color:#687482;font-size:.9em}
"""
