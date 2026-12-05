# MedGemma 2 26B MoE (chest X-ray), version 2.0.1

Google MedGemma 2 26B MoE (`google/medgemma-2-26B-A4B-it`, Gemma 4 26B A4B, HAI-DEF terms), packaged
next to MedGemma 1.5 for a side-by-side comparison. **MedGemma 1.5 (`med_gemma_1.5`, 1.5.3) remains the
default model**; this container is not registered in api-pacs or cardio-agent by this change.

- Weights: pinned to `google/medgemma-2-26B-A4B-it@7b3cfd24a9016d61812993108993b225c840f38e` and verified
  by sha256 at build time (`download_model.py`, BuildKit `hf_token` secret). The NAS copy
  `/media/data1/models/public_models/MedGemma2/medgemma-2-26B-A4B-it` matches this revision file by file.
- Runtime: transformers 5.16.1, bitsandbytes 0.50.2, accelerate 1.16.0, torch 2.11.0+cu128.
- Quantization: 4-bit NF4 with BF16 compute and double quantization (`"doubleQuant": true`). transformers'
  `BitsAndBytesConfig` only converts `nn.Linear`, and Gemma 4 stores the 128 experts of each layer as
  fused 3-D parameters (45.6 of the 48 GiB), so `model/MedGemma.py` builds the decoder layers with an
  empty stand-in for the experts (`ExpertsPlaceholder`, the fused tensors are skipped while transformers
  loads the rest), then reads each expert from the safetensors files and quantizes it to NF4 on its
  layer's GPU (`Nf4Experts`). Nothing is mapped to "disk" or "cpu". The output head, vision encoder and
  MoE router stay in BF16.
- Prompt and decoding: the image comes before the text, `max_soft_tokens=1120`, thinking off, greedy
  decoding. Model-card sampling with `"sampling": true` in `config.json` (off by default).
- DICOM decoding: same bounded decoder as 1.5.

## Memory and speed (measured)

2026-12-04/05, RTX PRO 5000 Blackwell (48 GB) capped to the budget of one 24 GB MHI card
(`"maxGpuMemoryMiB": 24564`), through this container's own code, one public CC0 chest radiograph wrapped in a
synthetic DX DICOM, 1,120 image tokens, greedy decoding, two runs each (identical text, 134 tokens):

| Placement | Weights after load (allocated) | Peak allocated | Peak nvidia-smi | Time per report |
|---|---|---|---|---|
| 1 card (2.0.0, before) | 14,622 MiB | 15,101 MiB | 15,806 MiB | 71.7-75.1 s |
| 1 card (2.0.1) | 14,622 MiB | 15,101 MiB | 15,806 MiB | 64.9-65.6 s |
| 2 cards (2.0.1, simulated) | 6,973 + 7,648 MiB | about 7,450 + 7,770 MiB | about 7,950 + 8,250 MiB | 74.7-80.8 s* |

The planner estimated 14.23 GiB of weights for one card and 6,919 + 7,648 MiB for two (layers 0-10 on the
first card with the embeddings and vision encoder, 11-29 on the second); measured 14.28 GiB and 6,973 +
7,648 MiB. Only one GPU was free on the test server, so the two-card case was simulated: the container
planned the placement for two 24,564 MiB cards and both were then mapped to the one physical GPU; per-card
weights are the measured tensor bytes, per-card peaks add the largest per-layer transient (117 MiB) to the
second card and the 1-card activation peak to the first, and nvidia-smi adds about 480 MiB of CUDA context
per card. *Timings include per-layer synchronisation for the measurement. The host was shared (load
average about 85 on 64 cores) during all runs; an earlier run on a quiet host took 25-29 s per report.
The decode loop of `Nf4Experts` is CPU-bound (one Python iteration per selected expert, 8 per layer), so the
speed depends on the host CPU more than on the GPU.

Five more public radiographs of different sizes (normal, pneumothorax, effusion, lobar pneumonia,
cardiomegaly) on one card: peak 15,100 MiB allocated, 15,374 MiB reserved, 15,808 MiB nvidia-smi, 52-80 s
per report. The 22.4 GB peak reported at MHI on one A5000 was not reproduced here (Blackwell, same code);
whether it was the card's total including other processes or an Ampere-specific attention path is not
known.

`data/model_info.json` declares resident 15360 MiB and peak 16384 MiB for one GPU (unchanged: the
measurements above stay within it). With the MHI
gateway's 150% reservation that is about 24 GiB, more than the free memory of either 24 GB MHI card, so at
MHI it runs outside the gateway across both cards (`docker run --gpus all`) until api-pacs supports
multi-GPU containers.

Long reports: `maxNewTokens` is 2000. At the 1.8-2 tokens/s measured here (or the speed seen at MHI, median
58 s for about 130 tokens), a report that does not stop runs 7-15 minutes; the 429 s case at MHI is in
that range. nginx (`proxy_read_timeout`) and the idle watchdog now allow that (see "Timeouts").

## GPUs

`"splitAcrossGpus": true` (config.json): decoder layers are split across every visible GPU, in proportion
to each GPU's budget, so `docker run --gpus all` (or `--gpus '"device=0,1"'`) runs it across two cards
and `--gpus '"device=0"'` on one. The placement is computed in `model/MedGemma.py` (`plan_placement`):

- every decoder layer is one device-map entry on one GPU, with its NF4 experts, router and `layer_scalar`;
  the embeddings, vision encoder, final norm and head are on the first GPU;
- weights are counted at their quantized size (NF4 0.516 bytes per weight with double quantization, BF16
  for the head, vision encoder, router and norms) against each GPU's budget: free memory, optionally
  capped by `"maxGpuMemoryMiB"`, minus 3,072 MiB on the first GPU (vision encoder at 1,120 tokens,
  prefill, CUDA context) and 1,536 MiB on the others;
- if the weights do not fit, loading stops with `GpuMemoryError`; nothing is offloaded to disk or CPU.
  After loading, a weight left on the meta device, a layer spread over two devices or a GPU over its
  budget also stops the load.

Why 2.0.0 failed on two cards (MHI, 2026-12-04, all 25 requests HTTP 500 after 2 s): 2.0.0 mapped the
experts to "disk" while loading, which forced it to list the other children of each layer (and the
`layer_scalar` buffer, hence the accelerate warning) instead of the layer itself. accelerate only moves
inputs to a module that has its own device-map entry, so no hook moved the hidden states into the first
layer on the second GPU and the residual addition mixed two devices. Reproduced on a tiny Gemma 4 MoE
with the CPU standing in for the second GPU; the 2.0.1 map runs there. On one GPU every tensor was on the
same device, which is why the single-card run worked despite the same warnings.

**api-pacs gives each model container exactly one GPU** (`infrastructures/providers/sdk/docker/gpu.go`:
`MODEL_GPU_ASSIGNMENTS` maps one UUID per container and `singleGPUUUID` refuses lists; admission and
placement in `module/inference/infrastructure/modelmanager` assume one GPU per model). A two-card
deployment through the gateway needs multi-GPU support in api-pacs (gpu.go, docker.go, modelmanager),
which is not part of this change. `data/model_info.json` declares the single-GPU peak.

## Timeouts

- nginx `proxy_read_timeout`/`proxy_send_timeout` 1800 s (the 60 s default cut off any report longer
  than a minute; api-pacs calls the container through nginx on port 80 and itself waits 5 minutes).
- The idle restart (`idleTimeoutSeconds`, 600 s in `data/model_info.json`) counts from the end of the last
  model request and never fires while one is running (`utils/idle_watchdog.py`). In 2.0.0 it counted from
  the start, so a request longer than 600 s was followed by a restart of uvicorn that reset the
  connections of the requests queued behind it (observed with the 4B at MHI: a 620 s report, then 7
  "connection reset" failures).

## Build and run

```
docker build --secret id=hf_token,src=./hf_token.txt \
  --build-arg PACS_AI_MODEL_REPOSITORY=google/medgemma-2-26B-A4B-it \
  --build-arg PACS_AI_MODEL_REVISION=7b3cfd24a9016d61812993108993b225c840f38e \
  --build-arg PACS_AI_WEIGHTS_PATH=model-00001-of-00002.safetensors \
  --build-arg PACS_AI_WEIGHTS_SHA256=8f584873ccc417950d8bb52d500d6164ceffbf987ccebb0de133f267ba5b7bb2 \
  -t medgemma_2_26b:dev .
docker run -p 8000:8000 --gpus all medgemma_2_26b:dev
```

From the lab NAS copy of the same pinned revision (no download, no token; every file is still checked
against its pinned sha256), on the MHI server:

```
docker build --build-context nas-weights=/mnt/data1/models/public_models/MedGemma2/medgemma-2-26B-A4B-it \
  --build-arg PACS_AI_MODEL_REPOSITORY=google/medgemma-2-26B-A4B-it \
  --build-arg PACS_AI_MODEL_REVISION=7b3cfd24a9016d61812993108993b225c840f38e \
  --build-arg PACS_AI_WEIGHTS_PATH=model-00001-of-00002.safetensors \
  --build-arg PACS_AI_WEIGHTS_SHA256=8f584873ccc417950d8bb52d500d6164ceffbf987ccebb0de133f267ba5b7bb2 \
  -t medgemma_2_26b:2.0.1-dev .
docker run -p 8000:8000 --gpus all medgemma_2_26b:2.0.1-dev
```

Official images are built after merge with `scripts/release-model.py` (see `docs/model-image-release.md`).
