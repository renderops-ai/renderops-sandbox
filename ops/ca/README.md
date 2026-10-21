# Internal certificate authority (step-ca)

Issues short-lived X.509 certificates that identify our servers to each other
(mutual TLS between the control plane, orchestrator and workers). Not used for
anything browser-facing.

## Layout

| Piece | Where | Notes |
|---|---|---|
| Root CA "RenderOps Root CA" | **offline** (admin's password manager / encrypted backup) | 10 years. Only `root_ca.crt` is ever copied anywhere. |
| Issuing CA "RenderOps Issuing CA N" | CA host `/etc/step-ca/` | 1 year, `pathlen:0` (cannot create CAs). Key generated on the host, never leaves it. |
| Issuing key password | `/etc/step-ca/secrets/intermediate-password.cred` | Sealed with `systemd-creds --with-key=host+tpm2`: only this VM's TPM (+ host key) can unseal it. systemd hands it to the service at start (`LoadCredentialEncrypted`). |
| CA service | `step-ca.service`, user `step`, listens on the private address only (`10.0.0.8:9000`) | Hardened unit (`systemd-analyze security`: 1.4). |
| Server certificates | issued to servers | 24 h, renewed automatically. |

The CA host: `vm-spawn-testing-prod-01`, private `10.0.0.8`, Trusted Launch with
vTPM. Sandboxes cannot reach it (worker firewall drops sandbox traffic to
`10.0.0.0/8` and `169.254.0.0/16`).

### Provisioners (ways to get a certificate)

- `azure-vms`: a VM proves itself with its Azure managed-identity token. Accepted
  only for our tenant, subscription and resource group; certificate names come
  from the VM identity (`disableCustomSANs`); a VM gets its first certificate once
  (trust-on-first-use) and renews with it afterwards. VMs need a system-assigned
  managed identity with **no** role assignments.
- `admin-break-glass`: JWK provisioner whose key password is sealed to the CA
  host's TPM (`admin-password.cred`), so only root on the CA host can use it.

## Building a CA host

1. `install.sh --ca` (as root, with `ca.lock` and `step-ca.service` next to it):
   pinned, checksum-verified `step` and `step-ca`, the `step` user, directories.
2. Issuing key + CSR on the host (key password sealed to the TPM):
   ```
   P=$(mktemp -p /run); head -c 48 /dev/urandom | base64 | tr -d '\n=' > "$P"
   systemd-creds encrypt --with-key=host+tpm2 --name=intermediate-password "$P" /etc/step-ca/secrets/intermediate-password.cred
   step certificate create "RenderOps Issuing CA N" /etc/step-ca/certs/intermediate_ca.csr \
     /etc/step-ca/secrets/intermediate_ca_key --csr --kty EC --crv P-256 --password-file "$P"
   shred -u "$P"; chown root:step /etc/step-ca/secrets/intermediate_ca_key; chmod 0640 /etc/step-ca/secrets/intermediate_ca_key
   ```
3. Sign it **offline** with the root (admin's machine), copy back the certificate:
   ```
   step certificate sign intermediate_ca.csr root_ca.crt root_ca_key \
     --profile intermediate-ca --path-len 0 --not-after 8760h > intermediate_ca.crt
   ```
   Install `root_ca.crt` and `intermediate_ca.crt` in `/etc/step-ca/certs/`
   (`root:step 0644`).
4. `configure.sh` (as root, **before** step-ca first starts) with `CA_ADDRESS`,
   `CA_DNS_NAMES`, `AZURE_TENANT_ID`, `AZURE_SUBSCRIPTION_ID`,
   `AZURE_RESOURCE_GROUP`. Then set `enableSSHCA` to false on each provisioner
   (we run no SSH CA) and `systemctl enable --now step-ca`.

Checks: `curl --cacert root_ca.crt https://10.0.0.8:9000/health` from a server
returns `{"status":"ok"}`; the same from inside a sandbox must fail.

## Enrolling a server

Requires a system-assigned managed identity on the VM (no role assignments).
Copy `ca.lock`, `install.sh`, `enroll.sh` and `step-rekey.service` to the server
and run `enroll.sh` as root. It:

1. installs the pinned `step` CLI;
2. fetches the root from the CA and keeps it only if it matches
   `CA_ROOT_FINGERPRINT` in `ca.lock`;
3. gets the VM's first certificate from the `azure-vms` provisioner, named after
   the VM (the CA allows no other name), into `/etc/renderops/tls/server.crt` +
   `server.key` (`0600`);
4. starts `step-rekey.service`, which replaces the certificate **and key** every
   16 h (`step ca rekey --daemon`).

A VM's identity yields one certificate (trust on first use); afterwards only
renewal works. If a server's certificate expires (e.g. it was off for more than
a day) or a VM is rebuilt with the same name, renewal and re-enrollment both
fail until its trust-on-first-use record is reset on the CA (or it is issued a
certificate with the break-glass provisioner).

Enrolled 2026-10-22: `vmrenderopsnp01`, `vm-renderops-sandbox-testing-machine-nonprod-01`,
`vm-renderops-api-scheduler-nonprod-01`, `vm-renderops-sandbox-orchestration-machine-nonprod-01`.

## Operations

- **Trusting the CA** (clients): pin the root fingerprint, never fetch the root
  over the network unverified:
  `step ca bootstrap --ca-url https://10.0.0.8:9000 --fingerprint <root sha256>`.
- **Break-glass certificate** (root on the CA host):
  ```
  systemd-creds decrypt --name=admin-password /etc/step-ca/secrets/admin-password.cred pw
  step ca certificate <name> c.crt c.key --provisioner admin-break-glass --password-file pw \
    --ca-url https://10.0.0.8:9000 --root /etc/step-ca/certs/root_ca.crt; shred -u pw
  ```
- **Issuing CA renewal**: before `notAfter` of `intermediate_ca.crt` (first one:
  2027-10-21), repeat steps 2-3 with a new name ("Issuing CA N+1") and restart.
  Servers keep trusting the same root, so nothing else changes.
- **Compromised CA host**: stop step-ca, build a new host with a new issuing key
  signed by the root. Certificates from the old issuing CA expire within 24 h.
- **Backups**: `/etc/step-ca/config/ca.json`, `/etc/step-ca/certs/`, and the
  database `/var/lib/step-ca/db`. The sealed `.cred` files and the issuing key
  only work on this VM; a rebuilt host gets a new issuing key instead.
- **Root key**: keep `root_ca_key` and its password in separate safe places; it is
  needed only to sign a new issuing CA.
