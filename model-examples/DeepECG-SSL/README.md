# DeepECG-SSL

Research inference service for the four WCR heads of
[DeepECG_Docker](https://github.com/HeartWise-AI/DeepECG_Docker) (self-supervised DeepECG-SSL backbone),
run on one DICOM 12-lead ECG waveform per request. Research use only.

| Output | Checkpoint | Threshold | Source of the threshold |
| --- | --- | --- | --- |
| LVEF ≤ 40% | `heartwise/wcr_lvef_equal_under_40` | 0.002 | `models/digital_biomarker_final.json`, `SSL_sens_spec_threshold` |
| LVEF < 50% | `heartwise/wcr_lvef_under_50` | 0.032 | same file, SSL column |
| Atrial fibrillation within 5 years | `heartwise/wcr_afib_5y` | 0.231 | same file, SSL column |
| 77 ECG patterns (6 categories) | `heartwise/wcr_77_classes` | one per pattern; Brugada none | `models/wcr_77_classes_ecg_machine_diagnosis.json` |

The `SL` column of `digital_biomarker_final.json` belongs to the supervised EfficientNetV2, which is not served.
Positive means probability at or above the threshold.

## Input

- DICOM 12-lead or general ECG waveform (`Modality` ECG). Images and PDFs are not read: DeepECG-CLIP-DINOv3
  reads those.
- The earliest readable waveform of the study is scored (acquisition time, then SOP Instance UID).
- Rhythm group of at least 10 s, sampled at a multiple of 250 Hz (every k-th sample is kept, as DeepECG_Docker
  does for 500 Hz MUSE XML); other rates are refused rather than resampled.
- Leads I, II and V1-V6 are required. III, aVR, aVL and aVF are always derived from I and II with
  DeepECG_Docker's formulas, as for MUSE XML.
- Values are converted to MUSE counts (4.88 µV each). A MUSE export (4.88 µV per stored value, baseline 0) passes
  its stored integers unchanged.

## Preprocessing and model

`logic.preprocess` is DeepECG_Docker `AnalysisPipeline.preprocess_signals` on a batch of one ECG:
`utils/ecg_signal_processor.py` (vendored unchanged) scales the signal to the PTB-XL spectral power
(`PTBXL_POWER_RATIO` 3.003154) and removes line-noise peaks, then the signal is cast to float32 as
DeepECG_Docker stores it. `models/wcr.py` loads each head as DeepECG_Docker's `WCREcgTransformer` does
(fairseq-signals `load_model_and_task` with `base_ssl.pt`) and returns `sigmoid(get_logits)`; the 77-pattern
columns are reordered with `WCR_COLUMN_CONVERSION` (`models/ecg_patterns.json`).

DeepECG_Docker scales and cleans a whole batch together (the power factor and the noise peaks come from the
batch's mean spectrum). This service scores one ECG per request, so its outputs equal DeepECG_Docker run on
that ECG alone; the same ECG inside a larger DeepECG_Docker batch can give different outputs.

## Parity with DeepECG_Docker

On the 50-ECG reproducibility fixture of DeepECG_Docker (`/mnt/data1/datasets/unit_tests/ECGs`, 25 XML and
25 NPY), on CPU:

1. `tests/deepecg_docker_single.py`, in the DeepECG_Docker image, scores each ECG alone and saves its raw
   array; its batch-of-50 path must equal the committed DeepECG_Docker reference (a check of the harness).
2. `tests/parity_deepecg_docker.py`, in this image, writes each raw array as a DICOM waveform, decodes it and
   scores it. Every probability must equal step 1 at tolerance 0.

Result (2026-12-13): 50 of 50 decoded signals equal DeepECG_Docker's input sample for sample, and every probability
equals DeepECG_Docker on the same ECG alone (maximum difference 0.0). `tests/fixtures/parity_report.json` also
records how far DeepECG_Docker's own outputs move between one-ECG and batch-of-50 preprocessing (median about
1e-5, at most 0.08 for LVEF < 50% and 0.10 for one pattern; no LVEF or AFib flag changed, 2 of 3,800 pattern flags did).

## Resources and latency (2026-12-13, RTX 3090)

- GPU memory: about 1.95 GB resident with the four heads loaded, 1.96 GB peak while scoring
  (`model_info.json` reserves 2000 / 2200 MiB).
- Preprocessing is the vendored DeepECG_Docker line-noise cleaning, kept unchanged for parity. On the 50 fixture
  ECGs it took a median 0.1 s, but at least 5 of 50 took 84–87 s (one CPU worker pool of 4). Model inference is
  well under a second. A slow ECG holds its request for about 1.5 min; PACS-AI's model timeout must allow it.
  Speeding up `clean_and_process_ecg_leads` belongs in DeepECG_Docker first, so the two stay equal.

## Build

```bash
# Official images: after merge, through scripts/release-model.py / the Publish inference model image workflow.
# Development, from local checkpoints (see the header of Dockerfile.local):
docker build -f Dockerfile.local -t pacs-ai-deepecg-ssl:local .
docker run --rm --gpus device=0 -p 8000:8000 pacs-ai-deepecg-ssl:local
```

The four Hugging Face repositories are public (Apache-2.0); the build's `hf_token` secret is optional.
`download_model.py` downloads `base_ssl.pt` once (it is byte-identical in the four repositories) and checks
the SHA-256 of all five files against `models/config.json`.

## Tests

```bash
docker run --rm -v "$PWD/tests:/app/tests:ro" --entrypoint sh pacs-ai-deepecg-ssl:local -c \
  "pip install -q pytest httpx && cd /app && python -m pytest -q -p no:cacheprovider tests"
```
