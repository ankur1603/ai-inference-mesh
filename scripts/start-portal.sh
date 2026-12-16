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
exec .mesh-runtime/bin/mesh portal "$@"
