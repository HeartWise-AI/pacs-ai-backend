# DeepECG-SSL inference service: the WCR heads of DeepECG_Docker on DICOM ECG waveforms.
# Same Python, PyTorch and fairseq-signals as the DeepECG_Docker image whose outputs it reproduces.
FROM python:3.11

ARG PACS_AI_SOURCE_REPOSITORY
ARG PACS_AI_SOURCE_REVISION
ARG PACS_AI_MODEL_VERSION
ARG PACS_AI_MODEL_REPOSITORY
ARG PACS_AI_MODEL_REVISION
ARG PACS_AI_WEIGHTS_PATH
ARG PACS_AI_WEIGHTS_SHA256

RUN apt-get update && apt-get install -y --no-install-recommends git build-essential nginx supervisor \
    && rm -rf /var/lib/apt/lists/*

RUN pip install uv

WORKDIR /app

COPY requirements.txt .
RUN uv pip install --system --index-url https://download.pytorch.org/whl/cu128 torch==2.11.0 && \
    uv pip install --system -r requirements.txt

# torch resolves the inductor cache directory from the login name; give it a fixed, writable place.
ENV TORCHINDUCTOR_CACHE_DIR=/tmp/torchinductor

# DeepECG_Docker's pinned fairseq-signals (Python 3.11 fixes); its setup.py still declares the old
# Hydra/OmegaConf bounds, replaced by the versions of requirements.txt, as DeepECG_Docker does; requirements.txt
# also constrains its dependencies to the versions of the tested DeepECG_Docker image.
RUN git clone https://github.com/HeartWise-AI/fairseq-signals /opt/fairseq-signals && \
    cd /opt/fairseq-signals && \
    git checkout 980e705ce957c6f46b62f0ca2cfa2d846e112bae && \
    sed -i 's/"hydra-core<1.1"/"hydra-core==1.3.2"/; s/"omegaconf<2.1"/"omegaconf==2.3.1"/' setup.py && \
    uv pip install --system --constraint /app/requirements.txt --editable ./

# The downloader reads the pinned checkpoints (repository, revision, file, SHA-256) from models/config.json.
# The four WCR repositories are public; the hf_token secret is optional.
COPY models/ ./models/
COPY download_model.py .
RUN --mount=type=secret,id=hf_token \
    python download_model.py \
      --token-file /run/secrets/hf_token \
      --repository "${PACS_AI_MODEL_REPOSITORY}" \
      --revision "${PACS_AI_MODEL_REVISION}" \
      --weights-path "${PACS_AI_WEIGHTS_PATH}" \
      --weights-sha256 "${PACS_AI_WEIGHTS_SHA256}"

COPY main.py .
COPY logic.py .
COPY report_input.py .
COPY config.json .
COPY data/ ./data/
COPY docs/ ./docs/
COPY utils/ ./utils/
COPY nginx.conf /etc/nginx/nginx.conf
COPY supervisord.conf /etc/supervisord.conf

ENV PACS_AI_SOURCE_REVISION="${PACS_AI_SOURCE_REVISION}"
ENV PACS_AI_MODEL_VERSION="${PACS_AI_MODEL_VERSION}"
ENV HF_HUB_OFFLINE=1

LABEL org.opencontainers.image.title="DeepECG-SSL" \
      org.opencontainers.image.version="${PACS_AI_MODEL_VERSION}" \
      org.opencontainers.image.revision="${PACS_AI_SOURCE_REVISION}" \
      org.opencontainers.image.source="https://github.com/${PACS_AI_SOURCE_REPOSITORY}" \
      ai.heartwise.model.repository="${PACS_AI_MODEL_REPOSITORY}" \
      ai.heartwise.model.revision="${PACS_AI_MODEL_REVISION}" \
      ai.heartwise.model.weights.path="${PACS_AI_WEIGHTS_PATH}" \
      ai.heartwise.model.weights.sha256="${PACS_AI_WEIGHTS_SHA256}" \
      ai.heartwise.model.license="research use only; WCR weights Apache-2.0"

EXPOSE 8000

ENTRYPOINT []
CMD ["/usr/bin/supervisord", "-c", "/etc/supervisord.conf"]
