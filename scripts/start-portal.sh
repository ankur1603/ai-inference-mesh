#!/bin/bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

if ! command -v go >/dev/null 2>&1 && [[ -x /opt/homebrew/bin/go ]]; then
    export PATH="/opt/homebrew/bin:$PATH"
fi
if ! command -v go >/dev/null 2>&1; then
    echo "Go is required to build Mesh. On Apple Silicon, run bash scripts/setup-macos.sh first." >&2
    exit 1
fi

mkdir -p .mesh-runtime/bin
go build -o .mesh-runtime/bin/mesh ./cmd/mesh
if [[ ${1:-} == --observability ]]; then
    shift
    python3 scripts/cluster-portal/observability.py up
    export MESH_GRAFANA_URL="http://127.0.0.1:${MESH_GRAFANA_PORT:-3000}"
    set -- "$@" -metrics-listen "127.0.0.1:${MESH_PORTAL_METRICS_PORT:-9091}" -metrics-host host.docker.internal
fi
exec .mesh-runtime/bin/mesh portal "$@"
