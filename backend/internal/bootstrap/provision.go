package bootstrap

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strconv"
	"strings"
)

//go:embed provision.sh
var provisionScript string

// fcUser is the dedicated non-root user Firecracker VMMs drop to.
const fcUser = "fcvm"

// Every slot's TAP has the same name and host-side MAC; each is alone in its
// slot's network namespace, so they can't clash (E2B does the same). Templates
// are built with this name too, so a snapshot restores on any slot without
// renaming the TAP: a rename holds the kernel's global rtnl lock (~1.4 ms, two
// per restore), which capped creates at ~200 a second. The same MAC keeps a
// resumed guest's cached gateway ARP entry valid on whichever slot it lands,
// where a new MAC cut its network for ~55 s.
const (
	SlotTAPName = "tap0"
	SlotTAPMAC  = "02:fc:00:00:00:01"
)

// sandboxBlockedDestinations are the addresses no sandbox may reach. A sandbox
// gets the public internet and nothing else: not the VNet (control plane,
// Postgres, the orchestrator, other workers), not other slots on this host
// (10.64.0.0/10, provision.sh's SLOT_NET), not loopback, not Azure's metadata
// service (169.254.169.254) or wireserver (168.63.129.16), and not CGNAT,
// multicast or reserved space.
// Its model and git proxies listen on 172.16.0.1 inside its own netns (see
// slotnet.Listen), so they never cross the host and stay reachable.
const sandboxBlockedDestinations = "0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, " +
	"168.63.129.16, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/3"

// sandboxFirewall is the filter half of the `inet fc` table (provision.sh
// creates the table, its sets and the NAT chain). It is applied on every
// worker start, fast path included, as one atomic nft transaction: both
// chains are flushed and refilled, so it is idempotent, existing hosts pick up
// changes without re-provisioning their slots, and rules added by hand are
// replaced. Order matters: the drops come before `iifname @slot_veths accept`.
//
//   - forward: traffic a sandbox sends through the host. Established
//     connections pass; new ones may only go to the public internet over IPv4.
//   - input: traffic a sandbox sends to the host itself (its veth address, its
//     VNet address, its SSH and worker API). Only replies to connections the
//     host opened get in.
const sandboxFirewall = `add table inet fc
add set inet fc slot_veths { type ifname; }
add set inet fc blocked_veths { type ifname; }
add chain inet fc forward { type filter hook forward priority filter; policy drop; }
add chain inet fc input { type filter hook input priority filter; policy accept; }
flush chain inet fc forward
flush chain inet fc input
add rule inet fc forward iifname @blocked_veths drop
add rule inet fc forward oifname @blocked_veths drop
add rule inet fc forward ct state established,related accept
add rule inet fc forward ct state invalid drop
add rule inet fc forward iifname @slot_veths ip daddr { ` + sandboxBlockedDestinations + ` } counter drop comment "sandbox: no private networks or cloud metadata"
add rule inet fc forward iifname @slot_veths meta nfproto ipv6 counter drop comment "sandbox: no ipv6"
add rule inet fc forward iifname @slot_veths accept
add rule inet fc input iifname @slot_veths ct state established,related accept
add rule inet fc input iifname @slot_veths counter drop comment "sandbox: no access to the host"
`

// runNft feeds an nft script to `nft -f -`. A variable so tests can see what
// would be applied without root.
var runNft = func(script string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

// applySandboxFirewall (re)applies sandboxFirewall. A host where it fails must
// not run sandboxes: they would reach the VNet and cloud metadata.
func applySandboxFirewall() error {
	if err := runNft(sandboxFirewall); err != nil {
		return fmt.Errorf("bootstrap: apply sandbox firewall: %w", err)
	}
	return nil
}

// ProvisionParams are the host-specific paths the embedded provision.sh needs.
// They come straight from the agent's resolved config so the script and the Go
// runtime agree on exactly which dirs to own.
type ProvisionParams struct {
	Root        string
	SlotCount   int
	SocketDir   string
	SnapshotDir string
	AssetsDir   string
}

// Provision makes the host able to run microVMs with no external setup: the
// fcvm user, socket/snapshot dirs, asset ACLs, and SlotCount network slots
// (netns + TAP + veth + nftables). It runs the embedded provision.sh as root.
// Idempotent, with a verify fast-path so an agent restart does not tear down
// slots that are already in place. Returns the fcvm uid/gid the VMMs drop to.
func Provision(p ProvisionParams) (uid, gid int, err error) {
	if os.Geteuid() != 0 {
		return 0, 0, fmt.Errorf("bootstrap: provisioning requires root (start the agent via sudo)")
	}
	if u, g, ok := alreadyProvisioned(p.SlotCount); ok {
		if err := applySandboxFirewall(); err != nil {
			return 0, 0, err
		}
		return u, g, nil
	}

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(provisionScript)
	cmd.Env = append(os.Environ(),
		"ROOT_DIRECTORY="+p.Root,
		"SLOT_COUNT="+strconv.Itoa(p.SlotCount),
		"FC_USER="+fcUser,
		"ASSETS_DIR="+p.AssetsDir,
		"SOCKET_DIR="+p.SocketDir,
		"SNAPSHOT_DIR="+p.SnapshotDir,
		"SLOT_TAP="+SlotTAPName,
		"SLOT_TAP_MAC="+SlotTAPMAC,
	)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		return 0, 0, fmt.Errorf("bootstrap: provision.sh failed: %w\n%s", runErr, out)
	}
	if err := applySandboxFirewall(); err != nil {
		return 0, 0, err
	}
	return fcvmIDs()
}

// alreadyProvisioned reports whether the fcvm user, the nftables `inet fc`
// table, exactly slotCount fc-ns-* namespaces and every slot's host veth
// already exist — the signal that a prior run provisioned this host, so we skip
// the destructive re-run. Counting namespace files alone is not enough: a file
// outlives its namespace (one mounted only in a previous worker's private mount
// namespace dies with that worker), but veth-fc-N lives only as long as slot
// N's namespace does.
func alreadyProvisioned(slotCount int) (uid, gid int, ok bool) {
	u, g, err := fcvmIDs()
	if err != nil {
		return 0, 0, false
	}
	if exec.Command("nft", "list", "table", "inet", "fc").Run() != nil {
		return 0, 0, false
	}
	out, err := exec.Command("ip", "netns", "list").Output()
	if err != nil {
		return 0, 0, false
	}
	n := 0
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "fc-ns-") {
			n++
		}
	}
	if n != slotCount {
		return 0, 0, false
	}
	links, err := exec.Command("ip", "-o", "link", "show").Output()
	if err != nil || !slotVethsPresent(string(links), slotCount) {
		return 0, 0, false
	}
	// Slots built before SlotTAPName named their TAP per slot: rebuild them.
	if slotCount > 0 && exec.Command("nsenter", "--net=/var/run/netns/fc-ns-0", "--", "ip", "link", "show", SlotTAPName).Run() != nil {
		return 0, 0, false
	}
	// A slot attached more than once can't be reused or torn down normally;
	// provision.sh's teardown handles it (see there).
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || !slotMountsOnce(string(mounts), slotCount) {
		return 0, 0, false
	}
	return u, g, true
}

// slotMountPattern matches a slot namespace's mount point in /proc/self/mountinfo
// (the fifth field), e.g. "… 0:4 net:[4026532390] /run/netns/fc-ns-0 rw …".
var slotMountPattern = regexp.MustCompile(`^/run/netns/fc-ns-(\d+)$`)

// slotMountsOnce reports whether mountinfo (/proc/self/mountinfo) shows every
// slot 0..slotCount-1 attached exactly once. A slot made while /run/netns shared
// /run's mount group is attached twice, once hidden under /run/netns.
func slotMountsOnce(mountinfo string, slotCount int) bool {
	count := make(map[int]int, slotCount)
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if m := slotMountPattern.FindStringSubmatch(fields[4]); m != nil {
			if i, err := strconv.Atoi(m[1]); err == nil {
				count[i]++
			}
		}
	}
	for i := 0; i < slotCount; i++ {
		if count[i] != 1 {
			return false
		}
	}
	return true
}

// slotVethPattern matches a slot's host veth in `ip -o link show` output,
// e.g. "7: veth-fc-3@if2: <BROADCAST,...".
var slotVethPattern = regexp.MustCompile(`(?m)^\d+: veth-fc-(\d+)[@:]`)

// slotVethsPresent reports whether links (`ip -o link show` output) lists the
// host veth of every slot 0..slotCount-1.
func slotVethsPresent(links string, slotCount int) bool {
	present := make(map[int]bool, slotCount)
	for _, m := range slotVethPattern.FindAllStringSubmatch(links, -1) {
		if i, err := strconv.Atoi(m[1]); err == nil {
			present[i] = true
		}
	}
	for i := 0; i < slotCount; i++ {
		if !present[i] {
			return false
		}
	}
	return true
}

func fcvmIDs() (uid, gid int, err error) {
	u, err := user.Lookup(fcUser)
	if err != nil {
		return 0, 0, err
	}
	if uid, err = strconv.Atoi(u.Uid); err != nil {
		return 0, 0, err
	}
	if gid, err = strconv.Atoi(u.Gid); err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}
