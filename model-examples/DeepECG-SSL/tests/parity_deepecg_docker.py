"""Parity with DeepECG_Docker on its 50-ECG reproducibility fixture (run by hand; needs the NAS ECGs and the weights).

1. In the DeepECG_Docker image (commit a4791308 or later with the same pipeline), tests/deepecg_docker_single.py
   reads each fixture ECG the way the pipeline does, preprocesses it alone (a batch of one) and runs the four WCR
   heads on CPU; it saves the raw (2500, 12) arrays (raw_signals.npz) and the probabilities (single.json).
2. Here, in the DeepECG-SSL image, each raw array is written as a DICOM 12-lead waveform (leads I, II and V1-V6,
   int16 with 4.88 uV per value, as MUSE exports), read back with utils/ecg_waveform.py, preprocessed with
   logic.preprocess and scored with models/wcr.py on CPU.

Pass: the decoded signal equals the raw array sample for sample wherever DeepECG_Docker derived the limb leads
(MUSE XML), and every probability equals single.json exactly (tolerance 0). The report (tests/fixtures/
parity_report.json) holds no signal, only file names and differences.

    python tests/parity_deepecg_docker.py --raw raw_signals.npz --reference single.json --out report.json
"""
from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

import numpy as np
import torch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import ecg_fixtures as fx  # noqa: E402
from logic import preprocess  # noqa: E402
from models.wcr import WcrHeads  # noqa: E402
from utils.ecg_waveform import LEAD_ORDER, MEASURED_LEADS, read_signal  # noqa: E402

HEADS = ["wcr_77_classes", "wcr_lvef_equal_under_40", "wcr_lvef_under_50", "wcr_afib_5y"]


def as_dicom(raw: np.ndarray):
    """The 8 measured leads of a (2500, 12) LEAD_ORDER array as a 250 Hz MUSE-style waveform."""
    leads = {name: raw[:, LEAD_ORDER.index(name)] for name in MEASURED_LEADS}
    for name, values in leads.items():
        if not np.array_equal(values, np.round(values)) or np.abs(values).max() > 32767:
            raise ValueError(f"lead {name} is not int16 MUSE counts")
    return fx.waveform_dicom(leads, fs=250)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--raw", type=Path, required=True)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    torch.set_num_threads(1)
    torch.use_deterministic_algorithms(True)
    raws = dict(np.load(args.raw))
    reference = json.loads(args.reference.read_text())
    model = WcrHeads(torch.device("cpu"))
    report = {"ecgs": {}, "heads": HEADS}
    worst = 0.0
    decoder_equal = 0
    for key in sorted(raws):
        raw = raws[key]   # float32, as DeepECG_Docker decodes MUSE XML
        signal, _ = read_signal(as_dicom(raw))
        same_signal = bool(np.array_equal(signal, raw))
        decoder_equal += same_signal
        # Score what the decoder returns; when the source stored its own limb leads (NPY), also score the raw array
        # itself so the model path is compared on DeepECG_Docker's exact input.
        scored = {"decoded": signal} if same_signal else {"decoded": signal, "raw": raw}
        entry = {"decoderEqualsRaw": same_signal}
        for name, array in scored.items():
            outputs = model(torch.from_numpy(preprocess(array)).unsqueeze(0))
            diffs = {}
            for head in HEADS:
                ours = outputs[head].reshape(-1).numpy()
                theirs = np.asarray(reference["single"][head][key], dtype=np.float32)
                diffs[head] = float(np.max(np.abs(ours - theirs)))
            entry[name] = diffs
            if name == "raw" or same_signal:
                worst = max(worst, *diffs.values())
        if not same_signal:
            entry["maxLimbLeadDifference"] = float(np.max(np.abs(signal - raw)))
        report["ecgs"][key] = entry
        print(key, entry, flush=True)
    report["summary"] = {"ecgs": len(raws), "decoderEqualsRaw": decoder_equal,
                         "maxDifferenceOnDeepECGDockerInput": worst, "pass": worst == 0.0}
    args.out.write_text(json.dumps(report, indent=1) + "\n")
    print(json.dumps(report["summary"]))
    return 0 if worst == 0.0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
