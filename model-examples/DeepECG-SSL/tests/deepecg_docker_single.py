"""Step 1 of the parity check (tests/parity_deepecg_docker.py), run inside the DeepECG_Docker image.

Reads the 50-ECG reproducibility fixture the way the DeepECG_Docker pipeline does (XMLProcessor / NPYProcessor,
(12, X) -> (X, 12), integer-step decimation to 2500 samples), then scores the four WCR heads on CPU two ways:

- batch: the 50 ECGs preprocessed together (AnalysisPipeline.preprocess_signals) and scored by 8, as the
  pipeline does. This path must equal DeepECG_Docker's committed torch211-cpu reference exactly; it checks
  that this script reads and runs the models as the pipeline does.
- single: each ECG preprocessed alone (a batch of one) and scored alone, as PACS-AI does.

Writes /work/out.json ({"batch": {head: {ecg: probs}}, "single": {...}}) and /work/raw_signals.npz (the arrays
that enter preprocessing). Patient-derived arrays: keep them out of git.

    docker run --rm -v $WORK:/work -v /mnt/data1/datasets/unit_tests/ECGs:/ecgs:ro \
      -v $WEIGHTS:/weights:ro -w /app --entrypoint python deepecg-docker:<tag> /work/deepecg_docker_single.py

$WORK holds this script, input.csv (tests/fixtures/reproducibility/data_rows_reproducibility_50.csv) and
reference.json (data_rows_reproducibility_50.torch211-cpu.reference.json) of DeepECG_Docker; $WEIGHTS holds the
four WCR snapshots (any layout under /weights/<head>/ with base_ssl.pt next to <head>.pt).
"""
import json
import sys
from pathlib import Path

sys.path.insert(0, "/app")
import numpy as np  # noqa: E402
import pandas as pd  # noqa: E402
import torch  # noqa: E402

torch.set_num_threads(1)
torch.use_deterministic_algorithms(True)

from models.wcr_ecg_transformer import WCREcgTransformer  # noqa: E402
from utils.analysis_pipeline import AnalysisPipeline  # noqa: E402
from utils.constants import WCR_COLUMN_CONVERSION  # noqa: E402
from utils.files_handler import NPYProcessor, XMLProcessor  # noqa: E402

HEADS = ["wcr_77_classes", "wcr_afib_5y", "wcr_lvef_equal_under_40", "wcr_lvef_under_50"]


def load(name: str) -> np.ndarray:
    if name.endswith(".xml"):
        _, _, array = XMLProcessor().process_single_file(f"/ecgs/xml/{name}")
    else:
        _, _, array = NPYProcessor().process_single_file(f"/ecgs/npy/{name}")
    if array.shape[0] == 12:
        array = array.transpose(1, 0)
    if array.shape[0] != 2500:
        array = array[:: array.shape[0] // 2500, :]
    return array


def score(model, name: str, signals: dict, batch_size: int) -> dict:
    keys, out = list(signals), {}
    with torch.no_grad():
        for i in range(0, len(keys), batch_size):
            x = torch.stack([torch.from_numpy(np.asarray(signals[k], dtype=np.float32).transpose(1, 0))
                             for k in keys[i:i + batch_size]])
            p = model(x)
            if "77" in name:
                p = p[:, WCR_COLUMN_CONVERSION]
            for k, row in zip(keys[i:i + batch_size], p.cpu().numpy()):
                out[k] = row.tolist()
    return out


def main() -> int:
    reference = json.loads(Path("/work/reference.json").read_text())
    rows = pd.read_csv("/work/input.csv")
    files = list(dict.fromkeys(rows["77_classes_ecg_file_name"]))
    key = lambda f: Path(f).stem + ".base64"  # noqa: E731
    raw = {key(f): load(f) for f in files}
    batch = AnalysisPipeline.preprocess_signals(
        pd.DataFrame({"ecg_path": list(raw), "ecg_signal": list(raw.values())}), 4, 0)
    batch_signals = dict(zip(batch["ecg_path"], batch["ecg_signal"]))
    single_signals = {
        k: AnalysisPipeline.preprocess_signals(pd.DataFrame({"ecg_path": [k], "ecg_signal": [v]}), 4, 0)
        ["ecg_signal"].iloc[0] for k, v in raw.items()}
    result, ok = {"batch": {}, "single": {}}, True
    for name in HEADS:
        model = WCREcgTransformer.__new__(WCREcgTransformer)
        model._load_model(str(next(Path(f"/weights/{name}").rglob("base_ssl.pt")).parent), torch.device("cpu"))
        model.model.eval()
        result["batch"][name] = score(model, name, batch_signals, 8)
        result["single"][name] = score(model, name, single_signals, 1)
        expected = reference["models"][name]["predictions"]
        same = all(np.array_equal(np.float32(expected[k]), np.float32(result["batch"][name][k])) for k in expected)
        ok &= same
        print(name, "batch path equals the DeepECG_Docker reference:", same, flush=True)
    Path("/work/out.json").write_text(json.dumps(result))
    np.savez("/work/raw_signals.npz", **raw)
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
