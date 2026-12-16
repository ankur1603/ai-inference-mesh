#!/bin/bash
set -euo pipefail

usage() {
    echo "Usage: bash scripts/setup-macos.sh [--start] [--index-url URL]"
}

fail() {
    echo "Mesh setup: $*" >&2
    exit 1
}

if [[ "${1:-}" == --help || "${1:-}" == -h ]]; then
    usage
    exit
fi

[[ "$(uname -s)" == Darwin ]] || fail "This setup script is for Apple Silicon Macs."
if [[ "$(uname -m)" != arm64 ]]; then
    if [[ "$(/usr/sbin/sysctl -in sysctl.proc_translated 2>/dev/null || true)" == 1 ]]; then
        exec /usr/bin/arch -arm64 /bin/bash "$0" "$@"
    fi
    fail "Apple Silicon is required for the MLX worker."
fi

start=false
index_url=""
while (( $# )); do
    case "$1" in
        --start)
            start=true
            shift
            ;;
        --index-url)
            [[ $# -ge 2 && "$2" != --* ]] || fail "--index-url requires a URL."
            index_url="$2"
            shift 2
            ;;
        *)
            usage >&2
            fail "Unknown option $1."
            ;;
    esac
done

cd "$(dirname "${BASH_SOURCE[0]}")/.."
brew=/opt/homebrew/bin/brew
export PATH="/opt/homebrew/bin:$PATH"

ensure_brew() {
    if [[ ! -x "$brew" ]]; then
        echo "Installing Homebrew. Its installer may prompt before making changes."
        local installer
        installer="$(/usr/bin/curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
        /bin/bash -c "$installer"
    fi
    [[ -x "$brew" ]] || fail "Homebrew setup did not complete."
}

find_python() {
    local candidate
    for candidate in python3.12 python3.11 python3; do
        if command -v "$candidate" >/dev/null 2>&1 &&
            "$candidate" -I -c 'import platform, sys; sys.exit(not (platform.machine() == "arm64" and sys.implementation.name == "cpython" and (3, 11) <= sys.version_info[:2] < (3, 15)))' >/dev/null 2>&1; then
            command -v "$candidate"
            return
        fi
    done
    return 1
}

if ! python="$(find_python)"; then
    ensure_brew
    "$brew" install python@3.12
    python="$(find_python)" || fail "A compatible native Python was unavailable after installation."
fi

go_required="$(awk '$1 == "go" { print $2; exit }' go.mod)"
go_works() {
    local actual
    actual="$("$1" version 2>/dev/null)" || return 1
    "$python" -I -c '
import re
import sys
version = re.fullmatch(r"go version go(\d+)\.(\d+)(?:\.(\d+))? darwin/arm64", sys.argv[1])
required = tuple(map(int, sys.argv[2].split(".")))
sys.exit(not version or tuple(int(part or 0) for part in version.groups()) < required)
' "$actual" "$go_required"
}

go_executable="$(command -v go || true)"
if [[ -z "$go_executable" ]] || ! go_works "$go_executable"; then
    ensure_brew
    if [[ -n "$("$brew" list --versions go 2>/dev/null || true)" ]]; then
        "$brew" upgrade go
    else
        "$brew" install go
    fi
    go_executable="/opt/homebrew/bin/go"
    go_works "$go_executable" || fail "Go $go_required or a newer native version is required."
fi

export PATH="$(dirname "$go_executable"):$PATH"
echo "Installing the MLX worker with $("$python" --version) and $("$go_executable" version)."
set --
if [[ -n "$index_url" ]]; then
    set -- --index-url "$index_url"
fi
"$python" scripts/install.py "$@"

if [[ "$start" == true ]]; then
    exec "$go_executable" run ./cmd/mesh portal
fi
echo "Setup complete. Start Mesh from this checkout with: $go_executable run ./cmd/mesh portal"
