# MedGemma 2 4B (chest X-ray), version 2.0.1

Google MedGemma 2 4B (`google/medgemma-2-E4B-it`, Gemma 4 E4B, HAI-DEF terms), packaged next to MedGemma 1.5
for a side-by-side comparison. **MedGemma 1.5 (`med_gemma_1.5`, 1.5.3) remains the default model**; this
container is not registered in api-pacs or cardio-agent by this change.

- Weights: pinned to `google/medgemma-2-E4B-it@394ee9f08c07a240872abc64a7b63e0bb8cbc13b` and verified by
  sha256 at build time (`download_model.py`, BuildKit `hf_token` secret). The NAS copy
  `/media/data1/models/public_models/MedGemma2/medgemma-2-E4B-it` matches this revision file by file.
- Runtime: transformers 5.16.1, bitsandbytes 0.50.2, accelerate 1.16.0, torch 2.11.0+cu128 (CUDA 12.8
  build, runs on the MHI driver and on Blackwell).
- Precision: full BF16 with the per-layer embedding table on the GPU, one GPU (Robert Avram, 2026-12-05): about
  8 times faster than int8 here (5.1 s vs 43.3 s per report) and it found the lobar pneumonia that NF4 missed.
  It needs about 15 GiB (declared peak 16384 MiB, about 24 GiB with MHI's 150% reservation), i.e. a 24 GB card
  of its own at MHI. int8 (`"quantization": "int8"`, `"perLayerEmbeddingsOnCpu": true`, about 6 GiB) and NF4
  remain available for smaller budgets. The output head (tied to the input embedding)
  and the vision encoder stay in BF16. The 5.25 GiB per-layer embedding table, an embedding lookup that
  bitsandbytes does not quantize, stays in host memory (`perLayerEmbeddingsOnCpu`); only the looked-up
  rows go to the GPU. The audio encoder is not built (its weights are skipped). The model runs on the first
  visible GPU (`"splitAcrossGpus": false`: it shares KV states across layers and fits one card); loading
  fails with `GpuMemoryError` rather than offloading if it does not fit (see the 26B README, "GPUs").
- Prompt and decoding: the image comes before the text, `max_soft_tokens=1120` (the single-image budget
  MedGemma 2 was trained at), thinking off, greedy decoding (`do_sample=False`, as 1.5). The checkpoint's
  `generation_config.json` enables sampling, so greedy decoding is requested explicitly. The model-card
  sampling settings (temperature 1.0, top_p 0.95, top_k 64) are available with `"sampling": true` in
  `config.json`; off by default.
- DICOM decoding: same bounded decoder as 1.5 (`utils/dicom_limits.py`, `utils/dicom_pixels.py`).

## Memory and speed (measured)

Smoke test 2026-12-04 on one RTX PRO 5000 Blackwell (torch 2.11.0+cu128), through this container's own
code, on one public CC0 chest radiograph (PA, normal) wrapped in a synthetic DX DICOM, 1,120 image tokens,
greedy decoding, two runs each (identical text):

| Setting | GPU after load | GPU peak (nvidia-smi) | Time per report | Load |
|---|---|---|---|---|
| NF4 + double quant | 4,034 MiB | 4,568 MiB | 6.9-9.2 s (66 tokens) | 12.5 s |
| int8 | 5,874 MiB | 6,420 MiB | 20.4-23.3 s (71 tokens) | 21.9 s |

Both keep the 5.25 GiB per-layer embedding table in host RAM. Since 2.0.1 the default is BF16 with the table
on the GPU (14,558 MiB after load, 15,014 MiB peak allocated, see "Where the time goes"); `data/model_info.json`
declares resident 15360 MiB and peak 16384 MiB, and the gateway reserves `MODEL_GPU_MEMORY_RESERVATION_PERCENT`
(150% at MHI) of the declared peak, about 24 GiB: a 24 GB card of its own at MHI. At MHI (RTX 3090, 2.0.0) int8 took a
median 72 s per case (max 620 s); see "Where the time goes".

### Where the time goes (profile, 2026-12-05)

One request through this container's code on one RTX PRO 5000 Blackwell (host shared, load average about
85 on 64 cores), same radiograph, 1,125 prompt tokens (1,120 image tokens), greedy; decode rate measured on
the language-model forwards; host-device copies and synchronisations counted with torch.profiler over a
32-token generation:

| Setting | GPU after load | Peak allocated | Decode | Report | Syncs / 32 tokens |
|---|---|---|---|---|---|
| int8, PLE on CPU | 5,399 MiB | 5,856 MiB | 1.7 tokens/s | 43.3 s (73 tokens) | 18,132 |
| int8, PLE on GPU | 10,775 MiB | 11,231 MiB | 2.2 tokens/s | 34.2 s (73 tokens) | 18,068 |
| int8 without outlier split (threshold 0, not adopted) | 5,399 MiB | 5,855 MiB | 6.5 tokens/s | 13.1 s (76 tokens) | 164 |
| NF4, PLE on CPU | 3,752 MiB | 4,209 MiB | 9.6 tokens/s | 8.3 s (68 tokens) | 164 |
| BF16, PLE on CPU | 9,182 MiB | 9,638 MiB | 11.9 tokens/s | 7.1 s (70 tokens) | 164 |
| BF16, PLE on GPU (default) | 14,558 MiB | 15,014 MiB | 18.0 tokens/s | 5.1 s (70 tokens) | 100 |

- DICOM decode 0.07 s, processor 0.25-0.4 s, vision encoder 0.12-0.22 s and prefill 0.1-0.85 s are small;
  decoding is the whole cost.
- The per-layer embedding lookup on the CPU costs 0.11 s per report (1.5 ms per token, one small host-to-
  device copy per token); it is not the bottleneck. Moving it to the GPU adds 5.25 GiB.
- The int8 cost is bitsandbytes' LLM.int8 outlier decomposition (threshold 6.0): every int8 matmul looks for
  outlier columns with `nonzero` and `item`, i.e. a host-device synchronisation per linear layer, about 560
  per generated token. The speed then depends on how busy the host CPU is, which is consistent with the
  slower MHI timings (median 72 s on the RTX 3090). Turning the decomposition off (threshold 0) removes the
  synchronisations but changes the outputs (different text here) and was not adopted.
- bitsandbytes 0.50.2 also logged "MatMul8bitLt: inputs will be cast ..." on every int8 matmul (about 300
  lines per token); 2.0.1 silences that logger.
- `torch.inference_mode` is already used for generation; no device mismatch was found.

Default since 2.0.1: BF16 with the per-layer table on the GPU (Robert Avram, 2026-12-05), 15.0 GiB peak
allocated, about 8 times faster than int8 here. NF4 is about 5 times faster than int8 but missed a lobar
pneumonia (below).

### Quantization choice

5 public Wikimedia Commons chest radiographs (normal, pneumothorax, pleural effusion, lobar pneumonia,
cardiomegaly), live prompt, greedy: NF4 missed the lobar pneumonia that int8 and BF16 both reported as a
right-lung consolidation; all three 4B settings missed the pneumothorax, effusion and cardiomegaly. A
demo, not an evaluation; the decision rests on the MHI side-by-side.

## Build and run

```
docker build --secret id=hf_token,src=./hf_token.txt \
  --build-arg PACS_AI_MODEL_REPOSITORY=google/medgemma-2-E4B-it \
  --build-arg PACS_AI_MODEL_REVISION=394ee9f08c07a240872abc64a7b63e0bb8cbc13b \
  --build-arg PACS_AI_WEIGHTS_PATH=model.safetensors \
  --build-arg PACS_AI_WEIGHTS_SHA256=f6e91c28d320047ccdb62d5a066671ef66bf7674736671aa61d80899a900d291 \
  -t medgemma_2_4b:dev .
docker run -p 8000:8000 --gpus all medgemma_2_4b:dev
```

From the lab NAS copy of the same pinned revision (no download, no token; every file is still checked
against its pinned sha256), on the MHI server:

```
docker build --build-context nas-weights=/mnt/data1/models/public_models/MedGemma2/medgemma-2-E4B-it \
  --build-arg PACS_AI_MODEL_REPOSITORY=google/medgemma-2-E4B-it \
  --build-arg PACS_AI_MODEL_REVISION=394ee9f08c07a240872abc64a7b63e0bb8cbc13b \
  --build-arg PACS_AI_WEIGHTS_PATH=model.safetensors \
  --build-arg PACS_AI_WEIGHTS_SHA256=f6e91c28d320047ccdb62d5a066671ef66bf7674736671aa61d80899a900d291 \
  -t medgemma_2_4b:2.0.1-dev .
docker run -p 8000:8000 --gpus '"device=0"' medgemma_2_4b:2.0.1-dev
```

## Timeouts

- nginx `proxy_read_timeout`/`proxy_send_timeout` 1800 s (the 60 s default cut off any report longer
  than a minute through nginx; api-pacs calls port 80 and itself waits 5 minutes).
- The idle restart (`idleTimeoutSeconds`, 600 s) counts from the end of the last model request and never
  fires while one runs (`utils/idle_watchdog.py`). In 2.0.0 it counted from the start: at MHI a 620 s
  report was followed by a uvicorn restart and 7 "connection reset" failures for the requests queued
  behind it. A 2,000-token report at 1.7 tokens/s takes about 20 minutes.

Official images are built after merge with `scripts/release-model.py` (see `docs/model-image-release.md`).
