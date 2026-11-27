#!/usr/bin/env bash
# Verifies kube-compose and kc-ctrl are cgo-free static builds.
#
# 1. Host binaries in $1 must report CGO_ENABLED=0 in their build info.
# 2. Linux amd64/arm64 cross-builds must be statically linked ELF files.
#    macOS has no fully static executables (libSystem is always dynamic), so
#    Linux is the static-linking target that ships in Containerfile.ctrl.
set -euo pipefail

bin_dir=${1:-bin}
tmp=$(mktemp -d "${TMPDIR:-/tmp}/kc-static.XXXXXX")
cleanup() { find "$tmp" -type f -delete; rmdir "$tmp"; }
trap cleanup EXIT

fail=0
for b in kube-compose kc-ctrl; do
  path="$bin_dir/$b"
  if [[ ! -x "$path" ]]; then
    echo "FAIL: $path missing" >&2
    fail=1
    continue
  fi
  if go version -m "$path" | grep -qE '^[[:space:]]+build[[:space:]]+CGO_ENABLED=0$'; then
    echo "ok:   $path built with CGO_ENABLED=0"
  else
    echo "FAIL: $path not built with CGO_ENABLED=0" >&2
    fail=1
  fi
  for arch in amd64 arm64; do
    out="$tmp/$b-linux-$arch"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o "$out" "./cmd/$b"
    desc=$(file -b "$out")
    if [[ "$desc" == *ELF* && "$desc" == *"statically linked"* ]]; then
      echo "ok:   $b linux/$arch statically linked"
    else
      echo "FAIL: $b linux/$arch: $desc" >&2
      fail=1
    fi
  done
done
exit "$fail"
