#!/usr/bin/env bash
# Installs one immutable guest initramfs version (the guest's init: mounts and
# /tmp, see guest-agent/initramfs/init) and atomically points the worker's
# stable initramfs path at it. The worker must be restarted after this script
# succeeds; it rebuilds its templates on start, so new sandboxes boot with it.
# Paused sandboxes resume with the init they booted with.
#
# Rollback: run it again with an already-installed version, e.g.
#   activate-initramfs.sh assets/initramfs/versions/initramfs-legacy-<sum>.cpio.gz <sha256> legacy-<sum>
set -euo pipefail

INITRAMFS_FILE="${1:?usage: activate-initramfs.sh <initramfs.cpio.gz> <sha256> <version>}"
EXPECTED="${2:?usage: activate-initramfs.sh <initramfs.cpio.gz> <sha256> <version>}"
VERSION="${3:?usage: activate-initramfs.sh <initramfs.cpio.gz> <sha256> <version>}"
ROOT="${ROOT_DIRECTORY:-/opt/renderops/worker}"
ASSETS="$ROOT/assets"
VERSIONS_DIR="$ASSETS/initramfs/versions"
# The worker reads this path (workerplane config InitrdPath); it is not configurable.
ACTIVE_PATH="$ASSETS/initramfs.cpio.gz"
MANIFEST="$ASSETS/manifest.sha256"

case "$VERSION" in
	*[!A-Za-z0-9._-]* | '' | .*)
		echo "invalid initramfs version: $VERSION" >&2
		exit 1
		;;
esac

case "$EXPECTED" in
	*[!0-9a-f]* | '')
		echo "invalid initramfs checksum" >&2
		exit 1
		;;
esac
if [ "${#EXPECTED}" -ne 64 ]; then
	echo "invalid initramfs checksum" >&2
	exit 1
fi

[ -f "$MANIFEST" ] || {
	echo "$MANIFEST is missing: this worker's assets aren't installed (run the worker setup)" >&2
	exit 1
}
test -f "$INITRAMFS_FILE"
ACTUAL="$(sha256sum "$INITRAMFS_FILE" | awk '{ print $1 }')"
if [ "$ACTUAL" != "$EXPECTED" ]; then
	echo "initramfs checksum mismatch: expected $EXPECTED, got $ACTUAL" >&2
	exit 1
fi

install -d -m 0755 "$VERSIONS_DIR"
TARGET="$VERSIONS_DIR/initramfs-$VERSION.cpio.gz"
if [ -e "$TARGET" ]; then
	INSTALLED="$(sha256sum "$TARGET" | awk '{ print $1 }')"
	if [ "$INSTALLED" != "$EXPECTED" ]; then
		# A redeploy of the same commit builds the initramfs again, and the build
		# isn't byte-for-byte reproducible. Versions are immutable: keep the
		# installed copy, verified when it was installed and at every worker start.
		echo "initramfs version $VERSION is already installed ($INSTALLED); keeping it"
		EXPECTED="$INSTALLED"
	fi
else
	# A plain copy, not cp -p: the jailer's shared copy of the initramfs is
	# keyed by path, size and mtime, so a new file must get a new mtime.
	STAGE="$(mktemp "$VERSIONS_DIR/.initramfs-stage.XXXXXX")"
	trap 'rm -f "$STAGE"' EXIT
	cp "$INITRAMFS_FILE" "$STAGE"
	chmod 0644 "$STAGE"
	mv "$STAGE" "$TARGET"
fi

# Preserve the pre-versioning initramfs as an immutable rollback target. Renaming
# is safe for running Firecracker processes because their open inode remains valid.
if [ -e "$ACTIVE_PATH" ] && [ ! -L "$ACTIVE_PATH" ]; then
	LEGACY_SUM="$(sha256sum "$ACTIVE_PATH" | awk '{ print $1 }')"
	LEGACY="$VERSIONS_DIR/initramfs-legacy-${LEGACY_SUM:0:12}.cpio.gz"
	if [ ! -e "$LEGACY" ]; then
		mv "$ACTIVE_PATH" "$LEGACY"
	else
		rm -f "$ACTIVE_PATH"
	fi
fi

LINK="$ASSETS/.initramfs.cpio.gz.next"
ln -sfn "initramfs/versions/initramfs-$VERSION.cpio.gz" "$LINK"
mv -f "$LINK" "$ACTIVE_PATH"

# Worker startup verifies every asset listed in the manifest, so the initramfs
# line must change together with the file. Hosts set up from the asset bundle
# list it; one that doesn't gets the line added.
MANIFEST_NEXT="$ASSETS/.manifest.sha256.next"
awk -v sum="$EXPECTED" '
	$2 == "initramfs.cpio.gz" { printf "%s  %s\n", sum, $2; found = 1; next }
	{ print }
	END { if (!found) printf "%s  %s\n", sum, "initramfs.cpio.gz" }
' "$MANIFEST" > "$MANIFEST_NEXT"
chmod 0644 "$MANIFEST_NEXT"
mv -f "$MANIFEST_NEXT" "$MANIFEST"

# The original all-assets bundle contains the old initramfs. Keeping it would
# allow a deleted marker to silently reinstall it on a later restart.
rm -f "$ROOT/renderops-assets.tar.gz" "$ASSETS/.installed-bundle"
sync
echo "activated initramfs $VERSION ($EXPECTED)"
