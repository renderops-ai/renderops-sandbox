#!/usr/bin/env bash
# Writes the CA's configuration and provisioners. Run as root on the CA host after
# install.sh --ca, once /etc/step-ca/certs holds root_ca.crt and intermediate_ca.crt
# (signed offline by the root) and /etc/step-ca/secrets holds the issuing key and its
# TPM-sealed password. Refuses to overwrite an existing configuration.
#
# Env: CA_ADDRESS (e.g. 10.0.0.8:9000), CA_DNS_NAMES (comma-separated),
#      AZURE_TENANT_ID, AZURE_SUBSCRIPTION_ID, AZURE_RESOURCE_GROUP
set -euo pipefail
umask 077

: "${CA_ADDRESS:?}" "${CA_DNS_NAMES:?}" "${AZURE_TENANT_ID:?}" "${AZURE_SUBSCRIPTION_ID:?}" "${AZURE_RESOURCE_GROUP:?}"
CONF=/etc/step-ca/config/ca.json
SECRETS=/etc/step-ca/secrets
CERTS=/etc/step-ca/certs
[ -e "$CONF" ] && { echo "$CONF exists; not overwriting" >&2; exit 1; }
for f in "$CERTS/root_ca.crt" "$CERTS/intermediate_ca.crt" "$SECRETS/intermediate_ca_key" "$SECRETS/intermediate-password.cred"; do
	[ -s "$f" ] || { echo "missing $f" >&2; exit 1; }
done
step certificate verify "$CERTS/intermediate_ca.crt" --roots "$CERTS/root_ca.crt" >/dev/null
# step edits ca.json directly only when no CA answers at --ca-url, so this must run
# before step-ca is first started.
OFFLINE=(--ca-config "$CONF" --ca-url "https://$CA_ADDRESS" --root "$CERTS/root_ca.crt")

dns_json=$(printf '%s' "$CA_DNS_NAMES" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read().split(",")))')
cat > "$CONF" <<JSON
{
  "root": "$CERTS/root_ca.crt",
  "crt": "$CERTS/intermediate_ca.crt",
  "key": "$SECRETS/intermediate_ca_key",
  "address": "$CA_ADDRESS",
  "dnsNames": $dns_json,
  "logger": {"format": "json"},
  "db": {"type": "badgerv2", "dataSource": "/var/lib/step-ca/db"},
  "authority": {
    "enableAdmin": false,
    "claims": {
      "minTLSCertDuration": "5m",
      "maxTLSCertDuration": "24h",
      "defaultTLSCertDuration": "24h",
      "disableRenewal": false,
      "allowRenewalAfterExpiry": false
    },
    "provisioners": []
  },
  "tls": {
    "minVersion": 1.2,
    "maxVersion": 1.3,
    "renegotiation": false,
    "cipherSuites": [
      "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
      "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
      "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256"
    ]
  }
}
JSON

# Servers: enroll with their Azure managed identity. Only VMs in our tenant,
# subscription and resource group; certificate names come from the VM identity,
# and each VM gets its first certificate once (then renews with it).
step ca provisioner add azure-vms --type Azure "${OFFLINE[@]}" \
	--azure-tenant "$AZURE_TENANT_ID" \
	--azure-subscription-id "$AZURE_SUBSCRIPTION_ID" \
	--azure-resource-group "$AZURE_RESOURCE_GROUP" \
	--disable-custom-sans \
	--x509-min-dur 5m --x509-max-dur 24h --x509-default-dur 24h >/dev/null

# Break-glass: a JWK provisioner whose key password is sealed to this host's TPM,
# so only root on the CA host can use it.
P=$(mktemp -p /run)
trap 'shred -u "$P" 2>/dev/null || rm -f "$P"' EXIT
head -c 48 /dev/urandom | base64 | tr -d '\n=' > "$P"
systemd-creds encrypt --with-key=host+tpm2 --name=admin-password "$P" "$SECRETS/admin-password.cred"
chmod 0600 "$SECRETS/admin-password.cred"
step ca provisioner add admin-break-glass --type JWK --create --password-file "$P" "${OFFLINE[@]}" \
	--x509-min-dur 5m --x509-max-dur 24h --x509-default-dur 1h >/dev/null

chown root:step "$CONF" && chmod 0640 "$CONF"
chown root:step "$CERTS"/*.crt && chmod 0644 "$CERTS"/*.crt
echo "wrote $CONF with provisioners: $(python3 -c 'import json; print(", ".join(p["name"] for p in json.load(open("'"$CONF"'"))["authority"]["provisioners"]))')"
