# MedGemma 2 4B (chest X-ray), version 2.0.0

Google MedGemma 2 4B (`google/medgemma-2-E4B-it`, Gemma 4 E4B, HAI-DEF terms), packaged next to MedGemma 1.5
for a side-by-side comparison. **MedGemma 1.5 (`med_gemma_1.5`, 1.5.3) remains the default model**; this
container is not registered in api-pacs or cardio-agent by this change.

- Weights: pinned to `google/medgemma-2-E4B-it@394ee9f08c07a240872abc64a7b63e0bb8cbc13b` and verified by
  sha256 at build time (`download_model.py`, BuildKit `hf_token` secret). The NAS copy
  `/media/data1/models/public_models/MedGemma2/medgemma-2-E4B-it` matches this revision file by file.
- Runtime: transformers 5.16.1, bitsandbytes 0.50.2, accelerate 1.16.0, torch 2.11.0+cu128 (CUDA 12.8
  build, runs on the MHI driver and on Blackwell).
- Quantization: 8-bit (bitsandbytes LLM.int8) on one GPU (Robert Avram, 2026-12-04). NF4 (4-bit) was the
  default briefly and was reverted: on 5 public chest radiographs it called a lobar pneumonia "no evidence of
  pneumonia" while int8 and BF16 found the consolidation (see "Quantization choice" below). NF4 remains available
  with `"quantization": "nf4"`. The output head (tied to the input embedding)
  and the vision encoder stay in BF16. The 5.25 GiB per-layer embedding table, an embedding lookup that
  bitsandbytes does not quantize, stays in host memory (`perLayerEmbeddingsOnCpu`); only the looked-up
  rows go to the GPU. The audio encoder is never loaded.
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
| int8 (default) | 5,874 MiB | 6,420 MiB | 20.4-23.3 s (71 tokens) | 21.9 s |

Both keep the 5.25 GiB per-layer embedding table in host RAM. `data/model_info.json` declares resident
6144 MiB and peak 7168 MiB (the measured int8 peak plus about 0.7 GiB for larger images); the gateway
reserves `MODEL_GPU_MEMORY_RESERVATION_PERCENT` (150% at MHI) of the declared peak, about 10.5 GiB. The int8
kernels of bitsandbytes are about 2.5 times slower here. Not yet measured on the MHI GPUs (A5000, RTX 3090).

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

Official images are built after merge with `scripts/release-model.py` (see `docs/model-image-release.md`).
