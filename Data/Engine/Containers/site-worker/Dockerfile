FROM python:3.12-slim-bookworm

LABEL io.borealis.worker-auth="derived-token-v1"

ARG BOREALIS_ENGINE_RUNTIME_UID=64646
ARG BOREALIS_ENGINE_RUNTIME_GID=64646

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        git \
        iproute2 \
        openssh-client \
        procps \
        rsync \
        sshpass \
        wireguard-tools \
    && groupadd -K SYS_GID_MAX=65534 --system --gid "${BOREALIS_ENGINE_RUNTIME_GID}" borealis-engine \
    && useradd -K SYS_UID_MAX=65534 --system --uid "${BOREALIS_ENGINE_RUNTIME_UID}" --gid "${BOREALIS_ENGINE_RUNTIME_GID}" --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin borealis-engine \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /opt/Borealis

COPY Data/Engine/Containers/site-worker/data/engine-requirements.txt /tmp/engine-requirements.txt
COPY Data/Engine/Containers/site-worker/data/engine-worker-requirements.txt /tmp/engine-worker-requirements.txt
RUN python -m pip install --upgrade pip \
    && python -m pip install -r /tmp/engine-worker-requirements.txt

COPY Data/Engine/Containers/site-worker/data /opt/Borealis/Data/Engine
COPY Data/Agent /opt/Borealis/Data/Agent
COPY Data/Engine/Containers/site-worker/entrypoint.sh /usr/local/bin/borealis-site-worker

ARG BOREALIS_BUILD_VARIANT=default
RUN set -eu; \
    entry=/usr/local/bin/borealis-site-worker; \
    case "$BOREALIS_BUILD_VARIANT" in \
      default) ;; \
      borealis_c2) \
        test "$(tail -n 1 "$entry")" = "exec python -m Data.Engine.services.job_scheduler.worker"; \
        sed -i '$s/$/_c2/' "$entry"; \
        test "$(tail -n 1 "$entry")" = "exec python -m Data.Engine.services.job_scheduler.worker_c2" ;; \
      *) exit 2 ;; \
    esac; \
    chmod 0755 "$entry"

ENTRYPOINT ["/usr/local/bin/borealis-site-worker"]
