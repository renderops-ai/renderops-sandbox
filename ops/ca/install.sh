#!/usr/bin/env bash
# Installs the pinned step CLI (every host) and, with --ca, step-ca plus the
# service user and directories the CA runs from. Run as root on the target host
# with ca.lock next to this script. Idempotent: re-running with the same lock
# changes nothing.
#
# Usage: install.sh [--ca]
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
LOCK="$HERE/ca.lock"
WITH_CA=false
[ "${1:-}" = "--ca" ] && WITH_CA=true
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }

lock_value() { sed -n "s/^$1=//p" "$LOCK"; }
case "$(uname -m)" in
	aarch64 | arm64) ARCH=arm64 ;;
	x86_64 | amd64) ARCH=amd64 ;;
	*) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
ARCH_UPPER=$(echo "$ARCH" | tr '[:lower:]' '[:upper:]')

# install_release <github repo> <version> <tarball prefix> <path in tarball> <sha256>
install_release() {
	local repo="$1" version="$2" prefix="$3" inner="$4" want="$5"
	local bin="/usr/local/bin/$(basename "$inner")"
	[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "bad version $version" >&2; exit 1; }
	[[ "$want" =~ ^[0-9a-f]{64}$ ]] || { echo "bad sha256 for $prefix" >&2; exit 1; }
	if [ -x "$bin" ] && [ -f "$bin.release" ] && [ "$(cat "$bin.release")" = "$version $want" ]; then
		echo "$bin already $version"
		return
	fi
	local work
	work="$(mktemp -d)"
	trap 'rm -rf "$work"' RETURN
	local tarball="${prefix}_linux_${ARCH}.tar.gz"
	curl -fsSL --retry 3 -o "$work/$tarball" "https://github.com/smallstep/$repo/releases/download/$version/$tarball"
	echo "$want  $work/$tarball" | sha256sum -c --quiet -
	tar -xzf "$work/$tarball" -C "$work" "${prefix}_linux_${ARCH}/$inner"
	install -o root -g root -m 0755 "$work/${prefix}_linux_${ARCH}/$inner" "$bin.new"
	mv -f "$bin.new" "$bin"
	echo "$version $want" > "$bin.release"
	echo "installed $bin $version"
}

install_release cli "$(lock_value STEP_CLI_VERSION)" step bin/step "$(lock_value "STEP_CLI_SHA256_$ARCH_UPPER")"

if $WITH_CA; then
	install_release certificates "$(lock_value STEP_CA_VERSION)" step-ca step-ca "$(lock_value "STEP_CA_SHA256_$ARCH_UPPER")"
	id step >/dev/null 2>&1 || useradd --system --home-dir /var/lib/step-ca --shell /usr/sbin/nologin step
	# Config and certificates: root-owned, readable by the CA. Secrets: the issuing
	# key (encrypted) and TPM-sealed passwords, readable by root only (systemd hands
	# the decrypted password to the service). Database: the CA's own.
	install -d -o root -g step -m 0750 /etc/step-ca /etc/step-ca/config /etc/step-ca/certs
	install -d -o root -g step -m 0750 /etc/step-ca/secrets
	install -d -o step -g step -m 0700 /var/lib/step-ca /var/lib/step-ca/db
	install -o root -g root -m 0644 "$HERE/step-ca.service" /etc/systemd/system/step-ca.service
	systemctl daemon-reload
	echo "step-ca installed; configure /etc/step-ca before enabling step-ca.service"
fi
