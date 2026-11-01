#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

ROOT="$TMP/worker"
ASSETS="$ROOT/assets"
mkdir -p "$ASSETS/kernel"
printf 'old-initramfs' > "$ASSETS/initramfs.cpio.gz"
printf 'kernel' > "$ASSETS/kernel/vmlinux"
OLD_SUM="$(sha256sum "$ASSETS/initramfs.cpio.gz" | awk '{ print $1 }')"
KERNEL_SUM="$(sha256sum "$ASSETS/kernel/vmlinux" | awk '{ print $1 }')"
printf '%s  kernel/vmlinux\n%s  initramfs.cpio.gz\n' "$KERNEL_SUM" "$OLD_SUM" > "$ASSETS/manifest.sha256"
printf 'stale-bundle' > "$ROOT/renderops-assets.tar.gz"
printf 'stale-marker' > "$ASSETS/.installed-bundle"

printf 'new-initramfs' > "$TMP/initramfs.cpio.gz"
NEW_SUM="$(sha256sum "$TMP/initramfs.cpio.gz" | awk '{ print $1 }')"

ROOT_DIRECTORY="$ROOT" "$SCRIPT_DIR/activate-initramfs.sh" "$TMP/initramfs.cpio.gz" "$NEW_SUM" abc123

test -L "$ASSETS/initramfs.cpio.gz"
test "$(cat "$ASSETS/initramfs.cpio.gz")" = 'new-initramfs'
test -f "$ASSETS/initramfs/versions/initramfs-abc123.cpio.gz"
test -f "$ASSETS/initramfs/versions/initramfs-legacy-${OLD_SUM:0:12}.cpio.gz"
grep -q "^${NEW_SUM}  initramfs.cpio.gz$" "$ASSETS/manifest.sha256"
grep -q "^${KERNEL_SUM}  kernel/vmlinux$" "$ASSETS/manifest.sha256"
test "$(grep -c 'initramfs.cpio.gz' "$ASSETS/manifest.sha256")" -eq 1
(cd "$ASSETS" && sha256sum -c --quiet manifest.sha256)
test ! -e "$ROOT/renderops-assets.tar.gz"
test ! -e "$ASSETS/.installed-bundle"

# Reinstalling the same immutable version is idempotent.
ROOT_DIRECTORY="$ROOT" "$SCRIPT_DIR/activate-initramfs.sh" "$TMP/initramfs.cpio.gz" "$NEW_SUM" abc123
test "$(grep -c 'initramfs.cpio.gz' "$ASSETS/manifest.sha256")" -eq 1

# Rollback re-activates the preserved legacy initramfs.
LEGACY="$ASSETS/initramfs/versions/initramfs-legacy-${OLD_SUM:0:12}.cpio.gz"
ROOT_DIRECTORY="$ROOT" "$SCRIPT_DIR/activate-initramfs.sh" "$LEGACY" "$OLD_SUM" "legacy-${OLD_SUM:0:12}"
test "$(cat "$ASSETS/initramfs.cpio.gz")" = 'old-initramfs'
grep -q "^${OLD_SUM}  initramfs.cpio.gz$" "$ASSETS/manifest.sha256"
(cd "$ASSETS" && sha256sum -c --quiet manifest.sha256)

# A host whose manifest doesn't list the initramfs gets the line added.
printf '%s  kernel/vmlinux\n' "$KERNEL_SUM" > "$ASSETS/manifest.sha256"
ROOT_DIRECTORY="$ROOT" "$SCRIPT_DIR/activate-initramfs.sh" "$TMP/initramfs.cpio.gz" "$NEW_SUM" abc123
grep -q "^${NEW_SUM}  initramfs.cpio.gz$" "$ASSETS/manifest.sha256"
(cd "$ASSETS" && sha256sum -c --quiet manifest.sha256)

if ROOT_DIRECTORY="$ROOT" "$SCRIPT_DIR/activate-initramfs.sh" \
	"$TMP/initramfs.cpio.gz" "$(printf '%064d' 0)" bad.1; then
	echo 'activation accepted a bad checksum' >&2
	exit 1
fi
if ROOT_DIRECTORY="$ROOT" "$SCRIPT_DIR/activate-initramfs.sh" \
	"$TMP/initramfs.cpio.gz" "$NEW_SUM" '../escape'; then
	echo 'activation accepted a path in the version' >&2
	exit 1
fi

echo 'activate-initramfs tests passed'
