#!/usr/bin/env bash
# Builds the worker's sandbox disk from the host's local NVMe disks and mounts it
# at /mnt/renderops-active. Runs at every boot (renderops-nvme.service), before
# the worker; installed by setup.sh with NVME_DISK=1.
#
# Local NVMe (Azure "Microsoft NVMe Direct Disk", AWS "Amazon EC2 NVMe Instance
# Storage") is fast but not durable: it survives a reboot and is wiped when the
# VM is stopped, resized or moved. So:
#   already mounted                     -> nothing to do
#   our filesystem found (plain reboot) -> mount it
#   every local NVMe disk blank (wiped) -> RAID0 them, mkfs.xfs, mount
#   anything else                       -> refuse: never format a disk that holds data
# Nothing durable lives on it. Templates and images are fetched or built again,
# and paused sandboxes come back from Blob (paused-sessions.json stays on the OS
# disk, in SOCKET_DIR).
#
# The filesystem is plain mkfs.xfs on the array, as E2B does. On a striped device
# XFS picks ~32 allocation groups and a ~1 GB log for 2 TB, where a single 256 GB
# disk got 4 and 128 MB. AGCOUNT and LOG_SIZE override them for experiments.
set -euo pipefail

MOUNT_POINT="${MOUNT_POINT:-/mnt/renderops-active}"
LABEL=rops-nvme # XFS labels are at most 12 characters
MD_NAME=renderops-nvme

log() { echo "nvme-setup: $*"; }
die() {
	echo "nvme-setup: $*" >&2
	exit 1
}

[ "$(id -u)" -eq 0 ] || die "run as root"
for cmd in mdadm mkfs.xfs blkid lsblk findmnt mountpoint udevadm; do
	command -v "$cmd" >/dev/null || die "$cmd is missing (apt-get install mdadm xfsprogs)"
done

mount_ours() {
	mkdir -p "$MOUNT_POINT"
	mount -t xfs -o noatime "LABEL=$LABEL" "$MOUNT_POINT"
	chmod 0755 "$MOUNT_POINT"
	log "mounted $(blkid -L "$LABEL") at $MOUNT_POINT"
}

if mountpoint -q "$MOUNT_POINT"; then
	[ "$(findmnt -no LABEL "$MOUNT_POINT")" = "$LABEL" ] ||
		die "$MOUNT_POINT is mounted but is not the $LABEL filesystem"
	log "$MOUNT_POINT already mounted"
	exit 0
fi

# After a plain reboot the disks still hold the array; it may need assembling.
if ! blkid -L "$LABEL" >/dev/null 2>&1; then
	mdadm --assemble --scan >/dev/null 2>&1 || true
	udevadm settle
fi
if blkid -L "$LABEL" >/dev/null 2>&1; then
	mount_ours
	exit 0
fi

# Local NVMe only, by model: network disks show as "MSFT NVMe Accelerator"
# (Azure) or "Amazon Elastic Block Store" (AWS EBS).
mapfile -t disks < <(lsblk -dnpo NAME,MODEL | awk '/Microsoft NVMe Direct Disk|Amazon EC2 NVMe Instance Storage/ { print $1 }' | sort)
[ "${#disks[@]}" -gt 0 ] || die "no local NVMe disks found"
for d in "${disks[@]}"; do
	# Blank: no partitions, no array on top, no filesystem or RAID signature.
	[ "$(lsblk -nro NAME "$d" | wc -l)" -eq 1 ] || die "$d has partitions or is in an array; refusing to format"
	if blkid -p "$d" >/dev/null 2>&1; then
		die "$d holds a filesystem or RAID signature; refusing to format"
	fi
done

dev="${disks[0]}"
if [ "${#disks[@]}" -gt 1 ]; then
	log "creating RAID0 from ${disks[*]}"
	mdadm --create "/dev/md/$MD_NAME" --run --level=0 --metadata=1.2 --name="$MD_NAME" \
		--raid-devices="${#disks[@]}" "${disks[@]}"
	dev="/dev/md/$MD_NAME"
fi

mkfs_args=(-f -L "$LABEL" -b size=4096 -m reflink=1)
if [ -n "${AGCOUNT:-}" ]; then mkfs_args+=(-d "agcount=$AGCOUNT"); fi
if [ -n "${LOG_SIZE:-}" ]; then mkfs_args+=(-l "size=$LOG_SIZE"); fi
log "formatting $dev: mkfs.xfs ${mkfs_args[*]}"
mkfs.xfs "${mkfs_args[@]}" "$dev" >/dev/null
udevadm settle # so blkid sees the new label
mount_ours
