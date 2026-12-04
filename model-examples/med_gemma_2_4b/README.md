# MedGemma 2 4B (chest X-ray), version 2.0.0

Google MedGemma 2 4B (`google/medgemma-2-E4B-it`, Gemma 4 E4B, HAI-DEF terms), packaged next to MedGemma 1.5
for a side-by-side comparison. **MedGemma 1.5 (`med_gemma_1.5`, 1.5.3) remains the default model**; this
container is not registered in api-pacs or cardio-agent by this change.

- Weights: pinned to `google/medgemma-2-E4B-it@394ee9f08c07a240872abc64a7b63e0bb8cbc13b` and verified by
  sha256 at build time (`download_model.py`, BuildKit `hf_token` secret). The NAS copy
  `/media/data1/models/public_models/MedGemma2/medgemma-2-E4B-it` matches this revision file by file.
- Runtime: transformers 5.16.1, bitsandbytes 0.50.2, accelerate 1.16.0, torch 2.11.0+cu128 (CUDA 12.8
  build, runs on the MHI driver and on Blackwell).
- Quantization: 8-bit (bitsandbytes LLM.int8) on one GPU. The output head (tied to the input embedding)
  and the vision encoder stay in BF16. The 5.25 GiB per-layer embedding table, an embedding lookup that
  bitsandbytes does not quantize, stays in host memory (`perLayerEmbeddingsOnCpu`); only the looked-up
  rows go to the GPU. The audio encoder is never loaded.
- Prompt and decoding: the image comes before the text, `max_soft_tokens=1120` (the single-image budget
  MedGemma 2 was trained at), thinking off, greedy decoding (`do_sample=False`, as 1.5). The checkpoint's
  `generation_config.json` enables sampling, so greedy decoding is requested explicitly. The model-card
  sampling settings (temperature 1.0, top_p 0.95, top_k 64) are available with `"sampling": true` in
  `config.json`; off by default.
- DICOM decoding: same bounded decoder as 1.5 (`utils/dicom_limits.py`, `utils/dicom_pixels.py`).

## Memory (NOT YET MEASURED)

`data/model_info.json` declares **estimates**, not measurements: resident 6144 MiB, peak 7680 MiB. They
come from the checkpoint tensor sizes (5.32 GiB of weights on the GPU: int8 decoder linears, BF16
embedding/head and vision encoder) plus CUDA context and prefill activations; the per-layer embedding
table takes 5.25 GiB of host RAM. No GPU was free on the development server when this was written.
Replace both numbers with a measured load + one-image run (peak including the 1,120-token image) before
release. The gateway reserves `MODEL_GPU_MEMORY_RESERVATION_PERCENT` (150% at MHI) of the declared peak.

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
