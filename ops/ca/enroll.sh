#!/usr/bin/env bash
# Enrolls this server with the internal CA: installs the pinned step CLI, trusts
# the CA only through the pinned root fingerprint, gets this VM's first
# certificate with its Azure managed identity, and starts the renewal service.
# Run as root with ca.lock, install.sh and step-rekey.service next to it.
# Idempotent: a server with a valid certificate is left as it is.
#
# Writes /etc/renderops/tls/{root_ca.crt,server.crt,server.key}. The certificate
# is named after the Azure VM (the CA allows no other name); it lasts 24 h and
# step-rekey.service replaces it, with a new key, every 16 h.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
LOCK="$HERE/ca.lock"
TLS=/etc/renderops/tls
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
lock_value() { sed -n "s/^$1=//p" "$LOCK"; }
CA_URL="$(lock_value CA_URL)"
FINGERPRINT="$(lock_value CA_ROOT_FINGERPRINT)"
[[ "$FINGERPRINT" =~ ^[0-9a-f]{64}$ ]] || { echo "bad CA_ROOT_FINGERPRINT in ca.lock" >&2; exit 1; }

bash "$HERE/install.sh"
install -d -o root -g root -m 0755 "$TLS"
export STEPPATH=/var/lib/step-rekey
install -d -o root -g root -m 0700 "$STEPPATH"

# Root: downloaded from the CA and kept only if it is the pinned one.
if [ ! -s "$TLS/root_ca.crt" ]; then
	step ca root "$TLS/root_ca.crt.new" --ca-url "$CA_URL" --fingerprint "$FINGERPRINT" --force >/dev/null
	chmod 0644 "$TLS/root_ca.crt.new"
	mv -f "$TLS/root_ca.crt.new" "$TLS/root_ca.crt"
fi
if [ "$(step certificate fingerprint "$TLS/root_ca.crt")" != "$FINGERPRINT" ]; then
	echo "$TLS/root_ca.crt is not the pinned root" >&2
	exit 1
fi

# The CA names certificates after the VM in the Azure identity token.
NAME="$(curl -fsS -m 5 -H Metadata:true \
	'http://169.254.169.254/metadata/instance/compute/name?api-version=2021-02-01&format=text')"
[[ "$NAME" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || { echo "unexpected VM name from Azure metadata: $NAME" >&2; exit 1; }

if [ -s "$TLS/server.crt" ] && step certificate verify "$TLS/server.crt" --roots "$TLS/root_ca.crt" >/dev/null 2>&1; then
	echo "valid certificate already present for $(step certificate inspect "$TLS/server.crt" --format json | python3 -c 'import json,sys; print(json.load(sys.stdin)["subject"]["common_name"][0])')"
else
	# A VM gets one certificate from its identity (trust on first use); later ones
	# come from renewal. A VM whose certificate expired must be reset on the CA.
	umask 077
	step ca certificate "$NAME" "$TLS/server.crt.new" "$TLS/server.key.new" \
		--provisioner azure-vms --ca-url "$CA_URL" --root "$TLS/root_ca.crt" \
		--kty EC --curve P-256 --force >/dev/null
	chmod 0644 "$TLS/server.crt.new"
	mv -f "$TLS/server.key.new" "$TLS/server.key"
	mv -f "$TLS/server.crt.new" "$TLS/server.crt"
	echo "enrolled as $NAME"
fi

install -o root -g root -m 0644 "$HERE/step-rekey.service" /etc/systemd/system/step-rekey.service
systemctl daemon-reload
systemctl enable step-rekey.service >/dev/null 2>&1
systemctl restart step-rekey.service
