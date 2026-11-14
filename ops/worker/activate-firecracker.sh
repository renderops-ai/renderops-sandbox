#!/usr/bin/env bash
# Installs one Firecracker release (its firecracker and jailer) next to the
# others and atomically points the worker's stable paths at it:
#
#   assets/firecracker-releases/<release>/{firecracker,jailer}
#   assets/firecracker -> firecracker-releases/<release>/firecracker
#   assets/jailer      -> firecracker-releases/<release>/jailer
#
# The worker resolves those links when it starts, so a running worker keeps
# its release until it is restarted, and it keeps the older releases: a
# sandbox paused by one resumes only with it (each release has its own
# snapshot format). The active release and the two before it are kept.
#
# Usage: activate-firecracker.sh <firecracker> <jailer> <release> <firecracker-sha256> <jailer-sha256>
# Rollback: run it again with an installed release's files.
set -euo pipefail

FC_FILE="${1:?usage: activate-firecracker.sh <firecracker> <jailer> <release> <firecracker-sha256> <jailer-sha256>}"
JAILER_FILE="${2:?}"
RELEASE="${3:?}"
FC_SHA="${4:?}"
JAILER_SHA="${5:?}"
ROOT="${ROOT_DIRECTORY:-/opt/renderops/worker}"
ASSETS="$ROOT/assets"
RELEASES="$ASSETS/firecracker-releases"
MANIFEST="$ASSETS/manifest.sha256"
KEEP=3

[[ "$RELEASE" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "invalid firecracker release: $RELEASE" >&2; exit 1; }
for digest in "$FC_SHA" "$JAILER_SHA"; do
	[[ "$digest" =~ ^[0-9a-f]{64}$ ]] || { echo "invalid firecracker/jailer sha256" >&2; exit 1; }
done
if [ ! -f "$MANIFEST" ]; then
	# A new host whose asset bundle the worker hasn't unpacked yet: the next
	# deploy activates the release, after the worker's first start.
	echo "assets not unpacked yet; firecracker $RELEASE is activated on the next deploy"
	exit 0
fi
echo "$FC_SHA  $FC_FILE" | sha256sum -c --quiet -
echo "$JAILER_SHA  $JAILER_FILE" | sha256sum -c --quiet -

install -d -m 0755 "$RELEASES"
# The release the host ran before releases were kept side by side (plain files
# from the asset bundle) becomes a kept release like any other.
if [ -f "$ASSETS/firecracker" ] && [ ! -L "$ASSETS/firecracker" ]; then
	legacy="$("$ASSETS/firecracker" --version | head -1 | awk '{ print $2 }')"
	[[ "$legacy" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "can't tell the installed firecracker's release: $legacy" >&2; exit 1; }
	if [ ! -e "$RELEASES/$legacy/firecracker" ]; then
		install -d -m 0755 "$RELEASES/$legacy"
		# Renames keep the inodes running VMs and jailers use.
		mv "$ASSETS/firecracker" "$RELEASES/$legacy/firecracker"
		if [ -f "$ASSETS/jailer" ] && [ ! -L "$ASSETS/jailer" ]; then
			mv "$ASSETS/jailer" "$RELEASES/$legacy/jailer"
		fi
		echo "kept the installed firecracker $legacy in $RELEASES/$legacy"
	fi
fi

target="$RELEASES/$RELEASE"
if [ -e "$target/firecracker" ]; then
	for pair in "firecracker:$FC_SHA" "jailer:$JAILER_SHA"; do
		file="${pair%%:*}" want="${pair#*:}"
		have="$(sha256sum "$target/$file" 2>/dev/null | awk '{ print $1 }')"
		if [ "$have" != "$want" ]; then
			echo "installed firecracker release $RELEASE has a different $file" >&2
			exit 1
		fi
	done
else
	stage="$(mktemp -d "$RELEASES/.stage.XXXXXX")"
	trap 'rm -rf "$stage"' EXIT
	install -m 0755 "$FC_FILE" "$stage/firecracker"
	install -m 0755 "$JAILER_FILE" "$stage/jailer"
	chmod 0755 "$stage"
	mv "$stage" "$target"
	trap - EXIT
fi

for file in firecracker jailer; do
	ln -sfn "firecracker-releases/$RELEASE/$file" "$ASSETS/.$file.next"
	mv -fT "$ASSETS/.$file.next" "$ASSETS/$file"
done

# Worker startup verifies every asset against the manifest, so the
# firecracker line changes together with the link.
next="$ASSETS/.manifest.sha256.next"
awk -v sum="$FC_SHA" '
	$2 == "firecracker" { printf "%s  %s\n", sum, $2; next }
	{ print }
' "$MANIFEST" > "$next"
chmod 0644 "$next"
mv -f "$next" "$MANIFEST"
# The original all-assets bundle contains the old release. Keeping it would
# let a deleted marker reinstall it over the links on a later restart.
rm -f "$ROOT/renderops-assets.tar.gz" "$ASSETS/.installed-bundle"

# Keep the active release and the KEEP-1 most recently installed others.
# shellcheck disable=SC2012
ls -1dt "$RELEASES"/v*/ 2>/dev/null | sed 's:/$::' | while read -r dir; do
	[ "$dir" = "$target" ] && continue
	echo "$dir"
done | tail -n +"$KEEP" | while read -r old; do
	rm -rf "$old"
	echo "removed old firecracker release ${old##*/}"
done
sync
echo "activated firecracker $RELEASE"
