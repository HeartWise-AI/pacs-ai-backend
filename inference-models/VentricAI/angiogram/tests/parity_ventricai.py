"""Manual parity check against VentricAI's own scoring (not part of the pytest suite: it needs MHI data).

Input: the private output folder of VentricAI's MHI dry run (external_validation/mhi_dry_run.py --out DIR):
DIR/<outcome>/input_si.csv (the held-out test set as a site CSV) and DIR/<outcome>/out_si/*_probabilities.csv
(VentricAI's predictions for it). Each row goes through this service the way PACS-AI sends it: the form values
as strings in additionalMetadata, one procedure per request. The unrounded probability must equal VentricAI's.

    docker run --rm -v DIR:/out:ro -v $PWD/tests:/app/tests:ro -w /app --entrypoint python \
        pacs-ai-ventricai-<clinical|angiogram>:local tests/parity_ventricai.py --data /out [--limit N]

Prints aggregates only (no identifiers). --write-report PATH saves them as JSON.
"""
import argparse
import glob
import json
import math
import sys
from pathlib import Path

import numpy as np
import pandas as pd

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import logic  # noqa: E402


def as_form(value) -> str:
    return "" if value is None or (isinstance(value, float) and math.isnan(value)) else repr(float(value))


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", required=True)
    ap.add_argument("--limit", type=int, default=0)
    ap.add_argument("--write-report")
    a = ap.parse_args()
    service = logic.CustomPredictionService()
    service.load_model(None)
    report, ok = {"stage": logic.STAGE, "models": {}}, True
    for o in service.registry():
        frame = pd.read_csv(Path(a.data) / o.outcome / "input_si.csv")
        ref_file = glob.glob(str(Path(a.data) / o.outcome / "out_si" / f"tabpfn_{o.model}_*_probabilities.csv"))
        ref = pd.read_csv(ref_file[0]).set_index("patient_id")["predictions"]
        if a.limit:
            frame = frame.head(a.limit)
        diffs, flags = [], 0
        for _, row in frame.iterrows():
            # an angiogram field fills two columns; the test set carries the outcome's version of it
            metadata = {f: as_form(next((row[c] for c in logic.columns(f) if c in o.inputs and c in row), None))
                        for f in logic.form_fields()}
            for f in logic.form_fields():   # a required field this outcome's model does not read
                if metadata[f] == "" and logic.FIELD_BY_ID[f].get("required"):
                    metadata[f] = "0"
            p = service.probabilities(logic.parse_values(metadata), only=o.model)[o.model]
            r = float(ref.loc[row["patient_id"]])
            diffs.append(abs(p - r))
            t = o.thresholds
            flags += any((p >= t[k]) != (r >= t[k]) for k in t)
        d = np.array(diffs)
        entry = {"n": int(d.size), "maxAbsDifference": float(d.max()), "exactlyEqual": int((d == 0).sum()),
                 "thresholdFlagChanges": int(flags)}
        report["models"][o.model] = entry
        ok &= entry["thresholdFlagChanges"] == 0 and entry["maxAbsDifference"] < 1e-6
        print(o.model, entry, flush=True)
    report["pass"] = bool(ok)
    print(json.dumps(report))
    if a.write_report:
        Path(a.write_report).write_text(json.dumps(report, indent=1) + "\n")
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
