# MedGemma 1.5 (google/medgemma-1.5-4b-it, gated). Weights are fetched at a pinned revision with the
# BuildKit hf_token secret and verified by sha256 (download_model.py); nothing is committed to git.
FROM python:3.12.1-slim

ARG PACS_AI_SOURCE_REPOSITORY
ARG PACS_AI_SOURCE_REVISION
ARG PACS_AI_MODEL_VERSION
ARG PACS_AI_MODEL_REPOSITORY
ARG PACS_AI_MODEL_REVISION
ARG PACS_AI_WEIGHTS_PATH
ARG PACS_AI_WEIGHTS_SHA256

RUN apt-get update && apt-get install -y --no-install-recommends nginx supervisor git curl \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app    

# Install huggingface-cli
RUN curl -LsSf https://hf.co/cli/install.sh | bash

# Install uv and huggingface-cli
RUN pip install uv

# Copy requirements first to leverage Docker cache
COPY requirements.txt .

# Use uv to install dependencies
# uv takes a package from the first index that has it, so without best-match the PyTorch index's
# stale copies (for example idna 3.4) would win over newer PyPI releases.
RUN uv pip install --system --index-strategy unsafe-best-match -r requirements.txt

COPY download_model.py .
RUN --mount=type=secret,id=hf_token python download_model.py \
      --repository "${PACS_AI_MODEL_REPOSITORY}" \
      --revision "${PACS_AI_MODEL_REVISION}" \
      --weights-path "${PACS_AI_WEIGHTS_PATH}" \
      --weights-sha256 "${PACS_AI_WEIGHTS_SHA256}" \
      --output-dir /app/models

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

# Override default entrypoint from tensorflow/serving
ENTRYPOINT []

# Start supervisor
CMD ["/usr/bin/supervisord", "-c", "/etc/supervisord.conf"]