# MedGemma 2 26B MoE (chest X-ray), version 2.0.0

Google MedGemma 2 26B MoE (`google/medgemma-2-26B-A4B-it`, Gemma 4 26B A4B, HAI-DEF terms), packaged
next to MedGemma 1.5 for a side-by-side comparison. **MedGemma 1.5 (`med_gemma_1.5`, 1.5.3) remains the
default model**; this container is not registered in api-pacs or cardio-agent by this change.

- Weights: pinned to `google/medgemma-2-26B-A4B-it@7b3cfd24a9016d61812993108993b225c840f38e` and verified
  by sha256 at build time (`download_model.py`, BuildKit `hf_token` secret). The NAS copy
  `/media/data1/models/public_models/MedGemma2/medgemma-2-26B-A4B-it` matches this revision file by file.
- Runtime: transformers 5.16.1, bitsandbytes 0.50.2, accelerate 1.16.0, torch 2.11.0+cu128.
- Quantization: 4-bit NF4 with BF16 compute and double quantization (`"doubleQuant": true`). transformers'
  `BitsAndBytesConfig` only converts `nn.Linear`, and Gemma 4 stores the 128 experts of each layer as
  fused 3-D parameters (45.6 of the 48 GiB), so `model/MedGemma.py` leaves the experts on disk while
  transformers loads the rest, then quantizes each expert to NF4 on its layer's GPU (`Nf4Experts`). The
  output head, vision encoder and MoE router stay in BF16.
- Prompt and decoding: the image comes before the text, `max_soft_tokens=1120`, thinking off, greedy
  decoding. Model-card sampling with `"sampling": true` in `config.json` (off by default).
- DICOM decoding: same bounded decoder as 1.5.

## Memory and speed (measured)

Smoke test 2026-12-04 on one RTX PRO 5000 Blackwell (48 GB), through this container's own code, on one
public CC0 chest radiograph wrapped in a synthetic DX DICOM, 1,120 image tokens, greedy decoding, two runs
(identical text): GPU after load 15,106 MiB, peak 15,806 MiB, 25.1-29.0 s per report (134 tokens), load
28.2 s. `data/model_info.json` declares resident 15360 MiB and peak 16384 MiB for one GPU. With the MHI
gateway's 150% reservation that is about 24 GiB, more than the free memory of either 24 GB MHI card, so at
MHI it runs outside the gateway across both cards (`docker run --gpus all`, the model's layers split by
`device_map`) until api-pacs supports multi-GPU containers. Not yet measured split across two cards.

## GPUs

The container uses every GPU it can see: decoder layers are split across them (`device_map` built in
`model/MedGemma.py`), so `docker run --gpus all` (or `--gpus '"device=0,1"'`) runs it across two cards.

**api-pacs gives each model container exactly one GPU** (`infrastructures/providers/sdk/docker/gpu.go`:
`MODEL_GPU_ASSIGNMENTS` maps one UUID per container and `singleGPUUUID` refuses lists; admission and
placement in `module/inference/infrastructure/modelmanager` assume one GPU per model). A two-card
deployment through the gateway needs multi-GPU support in api-pacs (gpu.go, docker.go, modelmanager),
which is not part of this change. `data/model_info.json` declares the single-GPU peak.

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

Official images are built after merge with `scripts/release-model.py` (see `docs/model-image-release.md`).
