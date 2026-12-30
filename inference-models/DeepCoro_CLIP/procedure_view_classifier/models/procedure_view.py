"""DeepCORO-JEPA ProcedureView v2: one video encoder and an attentive probe with seven heads.

Inference code only, vendored from the training tree (source files and SHA-256 in
data/weights_provenance.json): ``CrossBlock`` from compare/train_probe.py, ``Probe`` and ``Model.forward``
from stageC/train_v2.py, ``normalize_clip`` and the encoder settings from deepcoro_model/integrated_model.py,
the frame sampling from deepcoro_model/integrated_data.py and the preprocessing from infer_v2.py.
The checkpoint holds the encoder and the probe, so no base weights are read.
"""

from __future__ import annotations

import os
import tempfile
from collections.abc import Sequence

import cv2
import numpy as np
import torch
import torch.nn.functional as F
from torch import nn

from models.echojepa_vit import VisionTransformer

SOFTMAX_HEADS = {"phase3": 3, "main_structure": 12, "projection": 12}
SIGMOID_HEADS = {"contrast_t": 1, "dominance_t": 1, "stent_soft": 1}
REGRESSION_HEADS = {"angles": 4}  # sin/cos of the primary angle, sin/cos of the secondary angle
HEADS = {**SOFTMAX_HEADS, **SIGMOID_HEADS, **REGRESSION_HEADS}

N_FRAMES = 16
RESOLUTION = 224


def clip_indices(n: int, count: int = N_FRAMES) -> np.ndarray:
    """"uniform16": ``count`` frames spanning the whole video, frames repeated when it is shorter."""
    if n < 1:
        raise ValueError("Empty video")
    return np.rint(np.linspace(0, n - 1, count)).astype(np.int64)


def frames_to_clip(frames: Sequence[np.ndarray] | np.ndarray) -> torch.Tensor:
    """8-bit grayscale frames (F,H,W) -> model input (16,224,224), full frame, in [0, 1]."""
    clip = np.stack([frames[i] for i in clip_indices(len(frames))])
    if clip.dtype != np.uint8 or clip.ndim != 3:
        raise ValueError("Expected 8-bit grayscale frames")
    x = torch.from_numpy(clip).float() / 255
    x = F.interpolate(x[:, None], (RESOLUTION, RESOLUTION), mode="bilinear", align_corners=False)[:, 0]
    return x.half()  # infer_v2.py batches half-precision clips; kept for identical inputs


class VideoEncodingError(RuntimeError):
    """The host could not encode a valid video (for example a full disk): not a fault of the DICOM."""


def to_grayscale(pixels: np.ndarray) -> np.ndarray:
    """(F,H,W) unchanged; (F,H,W,3) RGB -> (F,H,W) luma, as a colour archive video is read.

    ``decode_pixel_array`` returns RGB for YBR_* input too: pydicom converts it.
    """
    if pixels.ndim == 3:
        return pixels
    if pixels.ndim != 4 or pixels.shape[-1] != 3:
        raise ValueError("Expected grayscale or RGB video frames")
    return np.stack([cv2.cvtColor(frame, cv2.COLOR_RGB2GRAY) for frame in pixels])


def to_training_uint8(pixels: np.ndarray, photometric_interpretation: str | None = None) -> np.ndarray:
    """Decoded DICOM pixels -> 8-bit gray levels, as the training videos were made and as infer_v2.py reads a DICOM.

    Above 8 bits: min-max of the whole video, truncated, which is what infer_v2.py does; not the percentile
    window of utils/dicom_pixels.py. MONOCHROME1 is inverted, also as in infer_v2.py.
    """
    if pixels.dtype != np.uint8:
        values = pixels.astype(np.float32)
        if not np.isfinite(values).all():
            raise ValueError("Pixel data has non-finite values")
        low, high = values.min(), values.max()
        if float(high) - float(low) > np.finfo(np.float32).max:  # only float pixel data can span this much
            raise ValueError("Pixel data range is too large")
        pixels = ((values - low) / max(high - low, 1) * 255).astype(np.uint8)
    if str(photometric_interpretation or "").strip().upper() == "MONOCHROME1":
        pixels = 255 - pixels
    return pixels


def training_video_frames(frames: np.ndarray) -> np.ndarray:
    """Grayscale DICOM frames through the MJPG AVI encoding of the training videos (F,H,W uint8).

    The model was trained and evaluated on AVI files, not on DICOM pixels. Encode the whole video, not only the
    16 sampled frames: the encoder's rate control depends on the earlier frames. The output also depends on the
    OpenCV release: re-check the parity with archived videos before changing it.
    """
    if frames.dtype != np.uint8 or frames.ndim != 3 or 0 in frames.shape:
        raise ValueError("Expected 8-bit grayscale frames")
    height, width = frames.shape[1:]
    with tempfile.TemporaryDirectory(prefix="procedure-view-") as directory:
        path = os.path.join(directory, "video.avi")
        writer = cv2.VideoWriter(path, cv2.VideoWriter_fourcc(*"MJPG"), 15, (width, height))
        try:
            if not writer.isOpened():
                raise VideoEncodingError("Cannot encode the video")
            for frame in frames:
                writer.write(cv2.cvtColor(frame, cv2.COLOR_GRAY2BGR))
        finally:
            writer.release()
        capture = cv2.VideoCapture(path)
        decoded = []
        try:
            while True:
                ok, frame = capture.read()
                if not ok:
                    break
                decoded.append(cv2.cvtColor(frame, cv2.COLOR_BGR2GRAY))
        finally:
            capture.release()
    if len(decoded) != len(frames):
        raise VideoEncodingError(f"Video encoding returned {len(decoded)} of {len(frames)} frames")
    return np.stack(decoded)


def normalize_clip(frames: torch.Tensor) -> torch.Tensor:
    """(B,T,H,W) grayscale [0,1] -> EchoJEPA (B,3,T,H,W)."""
    x = frames[:, None].expand(-1, 3, -1, -1, -1)
    mean = x.new_tensor((0.485, 0.456, 0.406)).view(1, 3, 1, 1, 1)
    std = x.new_tensor((0.229, 0.224, 0.225)).view(1, 3, 1, 1, 1)
    return (x - mean) / std


class CrossBlock(nn.Module):
    def __init__(self, d, h, drop):
        super().__init__()
        self.nq, self.nk = nn.LayerNorm(d), nn.LayerNorm(d)
        self.att = nn.MultiheadAttention(d, h, dropout=drop, batch_first=True)
        self.n2 = nn.LayerNorm(d)
        self.mlp = nn.Sequential(nn.Linear(d, 4 * d), nn.GELU(), nn.Dropout(drop), nn.Linear(4 * d, d))

    def forward(self, q, kv):
        k = self.nk(kv)
        q = q + self.att(self.nq(q), k, k, need_weights=False)[0]
        return q + self.mlp(self.n2(q))


class Probe(nn.Module):
    def __init__(self, d_in=1024, ns=196, d=512, depth=2, drop=0.1):
        super().__init__()
        self.inp = nn.Sequential(nn.LayerNorm(d_in), nn.Linear(d_in, d))
        self.pos_s = nn.Parameter(torch.zeros(1, 1, ns, d))
        self.pos_t = nn.Parameter(torch.zeros(1, 4, 1, d))
        self.q = nn.Parameter(torch.zeros(1, len(HEADS), d))
        self.blocks = nn.ModuleList([CrossBlock(d, 8, drop) for _ in range(depth)])
        self.norm = nn.LayerNorm(d)
        self.out = nn.ModuleDict({k: nn.Linear(d, n) for k, n in HEADS.items()})
        self.ns = ns

    def forward(self, tok):
        b = tok.shape[0]
        x = (self.inp(tok.float()).view(b, 4, self.ns, -1) + self.pos_s + self.pos_t).flatten(1, 2)
        q = self.q.expand(b, -1, -1)
        for blk in self.blocks:
            q = blk(q, x)
        q = self.norm(q)
        return {k: self.out[k](q[:, i]) for i, k in enumerate(HEADS)}


class ProcedureViewNetwork(nn.Module):
    def __init__(self):
        super().__init__()
        self.enc, self.probe = VisionTransformer(), Probe()

    def forward(self, x):
        t = self.enc(normalize_clip(x))
        b = t.shape[0]
        return self.probe(t.reshape(b, 4, 2, 196, 1024).mean(2).reshape(b, 784, 1024))


def store_autocast_weights(network: nn.Module) -> None:
    """Keep Linear and Conv weights in bfloat16, the type autocast converts them to at every call: same outputs, about
    half the GPU memory. Norms, embeddings and the attention of the probe (read outside autocast's cast) stay in float32."""
    for module in network.modules():
        if type(module) in (nn.Linear, nn.Conv2d, nn.Conv3d):
            module.to(torch.bfloat16)


class ProcedureViewModel:
    """The checkpoint on one device; a batch of clips in, probabilities (and angle sin/cos) out."""

    def __init__(self, model_path: str, device: str | None = None):
        self.device = device or ("cuda" if torch.cuda.is_available() else "cpu")
        with torch.device("meta"):
            network = ProcedureViewNetwork()
        state = torch.load(model_path, map_location="cpu", weights_only=True)
        network.load_state_dict(state, strict=True, assign=True)
        if self.device.startswith("cuda"):
            store_autocast_weights(network)
        self.network = network.to(self.device).eval()

    @torch.no_grad()
    def __call__(self, batch: torch.Tensor) -> dict[str, np.ndarray]:
        batch = batch.to(self.device).float()
        # Trained and evaluated in bfloat16 autocast on GPU; a CPU run (development only) stays in float32.
        with torch.autocast("cuda", dtype=torch.bfloat16, enabled=self.device.startswith("cuda")):
            output = self.network(batch)
        return probabilities(output)


def probabilities(output: dict[str, torch.Tensor]) -> dict[str, np.ndarray]:
    """Head outputs as float32 arrays, as infer_v2.py writes them."""
    result = {}
    for name in HEADS:
        value = output[name].float()
        if name in SOFTMAX_HEADS:
            value = value.softmax(-1)
        elif name in SIGMOID_HEADS:
            value = value.sigmoid()[:, 0]
        result[name] = value.cpu().numpy()
    return result
