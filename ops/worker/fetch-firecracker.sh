#!/usr/bin/env bash
# Downloads the Firecracker release pinned in ops/worker/firecracker.lock from
# GitHub, verifies the tarball, firecracker and the jailer against the pinned
# sha256 values, and leaves both binaries for install.sh to ship.
#
# Usage: fetch-firecracker.sh <output-dir>      -> <output-dir>/{firecracker,jailer}
set -euo pipefail

OUT="${1:?usage: fetch-firecracker.sh <output-dir>}"
LOCK="$(dirname "$0")/firecracker.lock"

lock_value() { sed -n "s/^$1=//p" "$LOCK"; }
release="$(lock_value FIRECRACKER_RELEASE)"
tgz_sha="$(lock_value FIRECRACKER_TGZ_SHA256)"
jailer_sha="$(lock_value JAILER_SHA256)"
fc_sha="$(lock_value FIRECRACKER_SHA256)"
[[ "$release" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "invalid FIRECRACKER_RELEASE: $release" >&2; exit 1; }
for digest in "$tgz_sha" "$jailer_sha" "$fc_sha"; do
	[[ "$digest" =~ ^[0-9a-f]{64}$ ]] || { echo "firecracker.lock has a value that is not a sha256 digest" >&2; exit 1; }
done

name="firecracker-${release}-x86_64"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 3 -o "$work/$name.tgz" \
	"https://github.com/firecracker-microvm/firecracker/releases/download/${release}/${name}.tgz"
actual="$(sha256sum "$work/$name.tgz" | awk '{ print $1 }')"
if [ "$actual" != "$tgz_sha" ]; then
	echo "firecracker release checksum mismatch: expected $tgz_sha, got $actual" >&2
	exit 1
fi

tar -xzf "$work/$name.tgz" -C "$work" \
	"release-${release}-x86_64/jailer-${release}-x86_64" \
	"release-${release}-x86_64/firecracker-${release}-x86_64"
mkdir -p "$OUT"
for pair in "jailer:$jailer_sha" "firecracker:$fc_sha"; do
	bin="${pair%%:*}" want="${pair#*:}"
	install -m 0755 "$work/release-${release}-x86_64/${bin}-${release}-x86_64" "$OUT/$bin"
	actual="$(sha256sum "$OUT/$bin" | awk '{ print $1 }')"
	if [ "$actual" != "$want" ]; then
		echo "$bin checksum mismatch: expected $want, got $actual" >&2
		exit 1
	fi
	echo "fetched $bin $release ($actual)"
done
