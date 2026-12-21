#!/bin/sh
set -eu
mkdir -p build
CGO_ENABLED=0 go build -trimpath -o build/grm .
curl -fsSL https://dl.k8s.io/release/v1.37.4/bin/linux/amd64/kubectl -o build/kubectl
echo "dbb78632a3ce9f64c5dbe98bf4200d3063ef67f806745cdf95caf0e1497f4ca8  build/kubectl" | sha256sum -c -
chmod 755 build/kubectl
podman build -t localhost/grm-observer .
