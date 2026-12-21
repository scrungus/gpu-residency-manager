#!/bin/sh
set -eu
# Run at repo root. Mount only the public model weights and synthetic tests.
model=$(realpath "${1:?provide path to Qwen GGUF}")
shift
image=ghcr.io/ggml-org/llama.cpp@sha256:1afd6266a63d6eafa73b352109f2cd83e98db2617ee00301a6466516d60ecaa7
test -r "$model"
free=$(nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits)
[ "$free" -ge 2700 ] || { echo "Insufficient spare VRAM" >&2; exit 1; }
make checkpoint/replica >&2
timeout 120 podman run --rm --network=none --cap-drop=ALL \
  --security-opt=no-new-privileges --device=nvidia.com/gpu=all \
  -v "$model:/qwen.gguf:ro" -v "$PWD/checkpoint/replica:/replica:ro" \
  -v "$PWD/checkpoint/probe.py:/probe.py:ro" --entrypoint /replica "$image" "$@"
