FROM golang:1.26.12-bookworm AS mesh-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG MESH_VERSION=development
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${MESH_VERSION}" -o /mesh ./cmd/mesh

FROM python:3.12-slim-bookworm AS runtime-build
RUN apt-get update && apt-get install -y --no-install-recommends \
        build-essential ca-certificates cmake git \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /opt/mesh
COPY scripts/install.py ./scripts/install.py
COPY worker ./worker
RUN python scripts/install.py --runtime llama.cpp --destination /opt/mesh/runtime \
    && cp runtime/llama-src/LICENSE runtime/native/llama.cpp-LICENSE.txt \
    && rm -rf runtime/llama-src runtime/llama-build

FROM python:3.12-slim-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libgomp1 libstdc++6 \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -m 0700 -o 10001 -g 10001 /var/lib/mesh
COPY --from=mesh-build /mesh /usr/local/bin/mesh
COPY --from=runtime-build /opt/mesh/worker /opt/mesh/worker
COPY --from=runtime-build /opt/mesh/runtime /opt/mesh/runtime
ENV MESH_DATA_DIR=/var/lib/mesh \
    MESH_RUNTIME_CONFIG=/opt/mesh/runtime/runtime.json \
    PYTHONDONTWRITEBYTECODE=1
USER 10001:10001
ENTRYPOINT ["mesh"]
CMD ["version"]
