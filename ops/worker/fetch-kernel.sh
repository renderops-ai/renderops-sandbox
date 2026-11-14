#!/usr/bin/env bash
# Downloads the guest kernel pinned in ops/worker/kernel.lock from its GitHub
# release (KERNEL_REPO, public: renderops-ai/spawn-kernel publishes each build
# as release <release> with the kernel as asset <release>) and verifies it
# against the pinned sha256.
#
# Usage: fetch-kernel.sh <output-dir>      -> <output-dir>/vmlinux
set -euo pipefail

OUT="${1:?usage: fetch-kernel.sh <output-dir>}"
LOCK="$(dirname "$0")/kernel.lock"

lock_value() { sed -n "s/^$1=//p" "$LOCK"; }
repo="$(lock_value KERNEL_REPO)"
release="$(lock_value KERNEL_RELEASE)"
expected="$(lock_value KERNEL_SHA256)"
[[ "$repo" =~ ^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$ ]] || { echo "invalid KERNEL_REPO: $repo" >&2; exit 1; }
[[ "$release" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || { echo "invalid KERNEL_RELEASE: $release" >&2; exit 1; }
[[ "$expected" =~ ^[0-9a-f]{64}$ ]] || { echo "KERNEL_SHA256 in kernel.lock is not a sha256 digest" >&2; exit 1; }

mkdir -p "$OUT"
curl -fsSL --retry 3 -o "$OUT/vmlinux.partial" \
	"https://github.com/$repo/releases/download/$release/$release"
actual="$(sha256sum "$OUT/vmlinux.partial" | awk '{ print $1 }')"
if [ "$actual" != "$expected" ]; then
	rm -f "$OUT/vmlinux.partial"
	echo "kernel checksum mismatch: expected $expected, got $actual" >&2
	exit 1
fi
mv "$OUT/vmlinux.partial" "$OUT/vmlinux"
echo "fetched $release ($actual)"
