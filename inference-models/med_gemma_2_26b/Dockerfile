# MedGemma 2 26B MoE (google/medgemma-2-26B-A4B-it, gated, HAI-DEF terms). Weights are fetched at a pinned revision
# with the BuildKit hf_token secret and verified by sha256 (download_model.py); nothing is committed to git.
# Optional local weights: by default this stage is empty and the build downloads from Hugging Face. To build
# from the lab NAS copy of the same pinned revision (no download, no token), pass
#   --build-context nas-weights=/mnt/data1/models/public_models/MedGemma2/<model folder>
# Every file is still checked against its pinned sha256.
FROM scratch AS nas-weights

FROM python:3.12.1-slim

ARG PACS_AI_SOURCE_REPOSITORY
ARG PACS_AI_SOURCE_REVISION
ARG PACS_AI_MODEL_VERSION
ARG PACS_AI_MODEL_REPOSITORY
ARG PACS_AI_MODEL_REVISION
ARG PACS_AI_WEIGHTS_PATH
ARG PACS_AI_WEIGHTS_SHA256

RUN apt-get update && apt-get install -y --no-install-recommends nginx supervisor \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

RUN pip install uv==0.12.19

# Copy requirements first to leverage Docker cache
COPY requirements.txt .

# uv takes a package from the first index that has it, so without best-match the PyTorch index's
# stale copies would win over newer PyPI releases.
RUN uv pip install --system --index-strategy unsafe-best-match -r requirements.txt

COPY download_model.py .
RUN --mount=type=secret,id=hf_token --mount=type=bind,from=nas-weights,target=/nas-weights python download_model.py \
      --repository "${PACS_AI_MODEL_REPOSITORY}" \
      --revision "${PACS_AI_MODEL_REVISION}" \
      --weights-path "${PACS_AI_WEIGHTS_PATH}" \
      --weights-sha256 "${PACS_AI_WEIGHTS_SHA256}" \
      --output-dir /app/models \
      --source-dir /nas-weights

# Copy application files
COPY main.py .
COPY logic.py .
COPY config.json .
COPY data/ ./data/
COPY docs/ ./docs/
COPY model/ ./model/
COPY utils/ ./utils/
COPY nginx.conf /etc/nginx/nginx.conf
COPY supervisord.conf /etc/supervisord.conf

ENV PACS_AI_SOURCE_REVISION="${PACS_AI_SOURCE_REVISION}"
ENV PACS_AI_MODEL_VERSION="${PACS_AI_MODEL_VERSION}"
ENV HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1

LABEL ai.heartwise.model.repository="${PACS_AI_MODEL_REPOSITORY}" \
      ai.heartwise.model.revision="${PACS_AI_MODEL_REVISION}" \
      ai.heartwise.model.weights.path="${PACS_AI_WEIGHTS_PATH}" \
      ai.heartwise.model.weights.sha256="${PACS_AI_WEIGHTS_SHA256}"

EXPOSE 8000

ENTRYPOINT []

CMD ["/usr/bin/supervisord", "-c", "/etc/supervisord.conf"]
