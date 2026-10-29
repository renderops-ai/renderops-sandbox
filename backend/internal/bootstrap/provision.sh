#!/usr/bin/env bash
# provision.sh — make a fresh KVM host ready to run RenderOps microVMs.
#
# EMBEDDED in the agent (go:embed) and run as root on startup. It sets up the
# fcvm user, socket/snapshot dirs, asset ACLs, and SLOT_COUNT network slots
# (netns + TAP + veth + nftables), all under $ROOT_DIRECTORY. Self-contained:
# no sudo (the agent already runs as root), no external scripts, no assumptions
# about prior host state. Idempotent — it destroys and recreates so re-runs
# converge on the same state.
set -euo pipefail

ROOT="${ROOT_DIRECTORY:?ROOT_DIRECTORY required}"
SLOT_COUNT="${SLOT_COUNT:-50}"
FC_USER="${FC_USER:-fcvm}"
ASSETS_DIR="${ASSETS_DIR:-$ROOT/assets}"
SOCKET_DIR="${SOCKET_DIR:-$ROOT/sockets}"
SNAPSHOT_DIR="${SNAPSHOT_DIR:-/dev/shm/fc-snapshots}"
TEMPLATE_HOST_IP="172.16.0.1"   # every slot's TAP; matches the guest's baked-in gateway
SLOT_TAP="${SLOT_TAP:?SLOT_TAP required}"             # same TAP name in every slot (bootstrap.SlotTAPName)
SLOT_TAP_MAC="${SLOT_TAP_MAC:?SLOT_TAP_MAC required}" # and the same host-side MAC (bootstrap.SlotTAPMAC)

# Slot i's veth pair is 10.(66 + i/256).(i % 256).1 (host) / .2 (slot), and the
# host side is in the host's routing table. SLOT_NET, the source range the host
# masquerades to the internet, must cover every slot, and no network the host
# talks to (VPC/VNet, peerings, VPNs) may use any of it. 10.64.0.0/10 spans
# 10.64-10.127: slots 0..15871 (10.127.255.x).
SLOT_NET="10.64.0.0/10"
MAX_SLOT_COUNT=15872
if [ "$SLOT_COUNT" -gt "$MAX_SLOT_COUNT" ]; then
    echo "[provision] ERROR: SLOT_COUNT=$SLOT_COUNT is more than the $MAX_SLOT_COUNT slots that fit in $SLOT_NET" >&2
    exit 1
fi

echo "[provision] root=$ROOT slots=$SLOT_COUNT user=$FC_USER"

# ── 0. Ensure host tooling (fresh-VM friendly) ───────────────────────────────
# A newly allocated VM may not have nftables/acl installed. Best-effort install
# via apt; on other package managers we warn and let the steps below fail loudly.
MISSING=()
command -v ip      >/dev/null 2>&1 || MISSING+=(iproute2)
command -v nft     >/dev/null 2>&1 || MISSING+=(nftables)
command -v setpriv >/dev/null 2>&1 || MISSING+=(util-linux)
command -v setfacl >/dev/null 2>&1 || MISSING+=(acl)
if [ ${#MISSING[@]} -gt 0 ]; then
    if command -v apt-get >/dev/null 2>&1; then
        echo "[provision] installing: ${MISSING[*]}"
        DEBIAN_FRONTEND=noninteractive apt-get update -qq || true
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${MISSING[@]}" || true
    else
        echo "[provision] WARNING: missing ${MISSING[*]} and no apt-get to install them" >&2
    fi
fi

# ── 1. Dedicated non-root user for Firecracker VMMs ──────────────────────────
# VMMs drop from root to this no-login user (via setpriv in the Go launcher), so
# an escaped guest lands as nobody. It must be in the kvm group and own the
# socket/snapshot dirs + the VM assets.
if ! id -u "$FC_USER" >/dev/null 2>&1; then
    echo "[provision] creating user $FC_USER"
    useradd --system --no-create-home --shell /usr/sbin/nologin "$FC_USER"
fi
usermod -aG kvm "$FC_USER" 2>/dev/null || true
FC_RUN_UID="$(id -u "$FC_USER")"
FC_RUN_GID="$(id -g "$FC_USER")"

mkdir -p "$SOCKET_DIR" "$SNAPSHOT_DIR"
chown -R "$FC_RUN_UID:$FC_RUN_GID" "$SOCKET_DIR" "$SNAPSHOT_DIR"

# Least-privilege asset access: traverse on the path to the assets + read on the
# files themselves. POSIX ACL where available, chmod fallback otherwise.
ASSET_FILES=(
    "$ASSETS_DIR/kernel/vmlinux"
    "$ASSETS_DIR/rootfs/rootfs-alpine.ext4"
    "$ASSETS_DIR/initramfs.cpio.gz"
)
if command -v setfacl >/dev/null 2>&1; then
    p="$ASSETS_DIR"; while [ "$p" != "/" ]; do setfacl -m u:"$FC_USER":--x "$p" 2>/dev/null || true; p="$(dirname "$p")"; done
    for f in "${ASSET_FILES[@]}"; do [ -e "$f" ] && setfacl -m u:"$FC_USER":r-- "$f" 2>/dev/null || true; done
else
    p="$ASSETS_DIR"; while [ "$p" != "/" ]; do chmod o+x "$p" 2>/dev/null || true; p="$(dirname "$p")"; done
    for f in "${ASSET_FILES[@]}"; do [ -e "$f" ] && chmod o+r "$f" 2>/dev/null || true; done
fi

# ── 2. Clean up stale TAPs / vsock sockets / per-VM cgroups ───────────────────
for tap in $(ip link show 2>/dev/null | grep -o 'fctap[0-9]*' | sort -u); do ip link delete "$tap" 2>/dev/null || true; done
rm -f "$SOCKET_DIR"/*.sock 2>/dev/null || true
find /sys/fs/cgroup/sandbox -type d -name 'vm-*' -exec rmdir {} + 2>/dev/null || true

# ── 3. Network slots: one netns + TAP + veth per slot ────────────────────────
echo 1 > /proc/sys/net/ipv4/ip_forward
MAIN_IF=$(ip route show default 2>/dev/null | awk '/^default/{for(i=1;i<=NF;i++) if($i=="dev") print $(i+1); exit}')
echo "[provision] outbound interface: ${MAIN_IF:-<none>}"

# Tear down every leftover slot and template-build namespace (covers a
# previously-larger SLOT_COUNT). A namespace made while /run/netns shared /run's
# mount group is attached twice: on the /run/netns bind and, hidden under it, on
# /run itself. Neither `ip netns del` nor umount by path reaches the hidden one,
# so its file can't be removed and the slot can't be rebuilt: that kept worker-1
# down for ~18 hours (2026-10-25). Detaching the /run/netns bind first takes the
# visible attachments with it and uncovers the hidden ones. Re-made below.
if mountpoint -q /var/run/netns; then
    umount -l /var/run/netns || { echo "[provision] ERROR: cannot detach /var/run/netns" >&2; exit 1; }
fi
# remove_netns detaches every attachment of a namespace file, then removes it.
remove_netns() {
    local path="/var/run/netns/$1" tries=0
    while grep -q " /run/netns/$1 " /proc/self/mountinfo && [ "$tries" -lt 5 ]; do
        umount -l "$path" 2>/dev/null || break
        tries=$((tries + 1))
    done
    rm -f "$path" 2>/dev/null || true
}
for ns in $(ls /var/run/netns 2>/dev/null | grep -E '^fc-(ns|build)-' || true); do remove_netns "$ns"; done
for veth in $(ip -o link show 2>/dev/null | grep -oE 'veth-fc-[0-9]+' | sort -u); do ip link del "$veth" 2>/dev/null || true; done
# Fail loudly: a namespace that survived the teardown can't be rebuilt, and each
# worker start would fail on it the same way.
left=$( { grep -oE ' /run/netns/fc-(ns|build)-[^ ]+' /proc/self/mountinfo || true; ls /var/run/netns 2>/dev/null | grep -E '^fc-(ns|build)-' || true; } | sed -e 's|^ *||' -e 's|^/run/netns/||' | sort -u | tr '\n' ' ')
if [ -n "${left// /}" ]; then
    echo "[provision] ERROR: old network namespaces could not be removed: $left" >&2
    grep -E ' /run/netns/fc-(ns|build)-' /proc/self/mountinfo >&2 || true
    exit 1
fi

# Give /run/netns its own mount peer group before any slot netns is added. The
# worker's systemd mount namespace makes /run shared, so the self-bind that
# `ip netns add` makes of /run/netns joins /run's peer group, and every netns
# mount then also lands, hidden, on /run itself: two mounts per slot. Every
# mount namespace copy (one per jailer start) copies them all under the kernel's
# namespace lock. In its own group each slot is one mount. Must run after the
# teardown above, while no netns is mounted, or the hidden copies would linger.
mkdir -p /var/run/netns
mountpoint -q /var/run/netns || mount --bind /var/run/netns /var/run/netns
mount --make-private /var/run/netns
mount --make-shared /var/run/netns

# Egress firewall: one nftables table, default-deny forward, O(1) sets.
# slot_veths is populated below; blocked_veths is toggled at runtime by
# SetSlotEgress (Go) for the per-sandbox internet on/off control. Only the
# skeleton is created here (forward drops everything until filled): the filter
# rules, which keep sandboxes off the VNet, cloud metadata and the host, live
# in provision.go (sandboxFirewall) and are applied after this script and on
# every worker start. Idempotent via `destroy` (no error if the table is absent).
nft -f - <<NFT
destroy table inet fc
table inet fc {
	set slot_veths    { type ifname; }
	set blocked_veths { type ifname; }
	chain forward {
		type filter hook forward priority filter; policy drop;
	}
	chain postrouting {
		type nat hook postrouting priority srcnat;
		ip saddr $SLOT_NET oifname "$MAIN_IF" masquerade
	}
}
NFT

# build_slot fully provisions one slot: netns fc-ns-i, TAP $SLOT_TAP (the same
# name, MAC and 172.16.0.1/30 in every slot, as templates are built with, so a
# restore needs no rename or reconfig), veth-fc-i (host) <-> veth-ns-i
# (10.66.x.y upwards, inside SLOT_NET), default route, and the in-ns masquerade.
build_slot() {
    local i="$1"
    local H_IP="10.$((66 + i/256)).$((i % 256)).1"
    local N_IP="10.$((66 + i/256)).$((i % 256)).2"

    ip netns add fc-ns-$i
    ip netns exec fc-ns-$i ip link set lo up
    ip netns exec fc-ns-$i ip tuntap add "$SLOT_TAP" mode tap user "$FC_RUN_UID" group "$FC_RUN_GID"
    ip netns exec fc-ns-$i ip link set "$SLOT_TAP" address "$SLOT_TAP_MAC"
    ip netns exec fc-ns-$i ip addr add "$TEMPLATE_HOST_IP"/30 dev "$SLOT_TAP"
    ip netns exec fc-ns-$i ip link set "$SLOT_TAP" up

    ip link add veth-fc-$i type veth peer name veth-ns-$i
    ip link set veth-ns-$i netns fc-ns-$i
    ip addr add "$H_IP"/30 dev veth-fc-$i
    ip link set veth-fc-$i up
    ip netns exec fc-ns-$i ip addr add "$N_IP"/30 dev veth-ns-$i
    ip netns exec fc-ns-$i ip link set veth-ns-$i up
    ip netns exec fc-ns-$i ip route add default via "$H_IP"
    ip netns exec fc-ns-$i nft "add table ip fc_ns; add chain ip fc_ns postrouting { type nat hook postrouting priority srcnat; }; add rule ip fc_ns postrouting ip saddr 172.16.0.0/30 masquerade"
}

# teardown_slot removes a slot completely so it can be rebuilt cleanly.
teardown_slot() {
    local i="$1"
    remove_netns fc-ns-$i
    ip link del veth-fc-$i 2>/dev/null || true
}

# slot_ok: a slot is COMPLETE iff its netns has the host-facing veth AND a default
# route out of it. The parallel build below can leave a slot half-built under
# rtnetlink contention (an ip command transiently fails); checking these two is
# enough to catch every partial slot we've seen (missing veth / missing route).
slot_ok() {
    local i="$1"
    ip netns exec fc-ns-$i ip link show "$SLOT_TAP" >/dev/null 2>&1 &&
    ip netns exec fc-ns-$i ip link show veth-ns-$i >/dev/null 2>&1 &&
    ip netns exec fc-ns-$i ip route show default 2>/dev/null | grep -q '^default'
}

# Fast path: build all slots in parallel. Failures here are EXPECTED under load
# (50 concurrent netns/veth/nft ops contend on rtnetlink) and are repaired below,
# so suppress errors and never let a failed background job abort the script.
for i in $(seq 0 $((SLOT_COUNT-1))); do
    ( build_slot "$i" ) >/dev/null 2>&1 &
done
wait

# Verify + repair: rebuild any slot the parallel pass left incomplete, SERIALLY
# (no contention). This is the fix for silent partial provisioning — previously
# a lost race left a slot with no veth/route and the script still reported
# success, so any VM that landed on it had no network. Now "N slots ready" means
# N genuinely complete slots, or we fail loudly.
repaired=0
for i in $(seq 0 $((SLOT_COUNT-1))); do
    slot_ok "$i" && continue
    teardown_slot "$i"
    build_slot "$i" >/dev/null 2>&1 || true
    if slot_ok "$i"; then
        repaired=$((repaired + 1))
    else
        echo "[provision] ERROR: slot $i could not be provisioned after retry" >&2
        exit 1
    fi
done
[ "$repaired" -gt 0 ] && echo "[provision] repaired $repaired slot(s) that failed the parallel pass"

# Register every slot's host veth in the nftables set — one masquerade + forward
# rule serves all slots via @slot_veths.
ELEMS=$(for i in $(seq 0 $((SLOT_COUNT-1))); do printf '"veth-fc-%d", ' "$i"; done | sed 's/, $//')
nft add element inet fc slot_veths "{ $ELEMS }"
echo "[provision] $SLOT_COUNT network slots ready"
