package bootstrap

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// lineIndex is the index of the first line of script containing all of parts,
// or -1.
func lineIndex(script string, parts ...string) int {
	for i, line := range strings.Split(script, "\n") {
		ok := true
		for _, p := range parts {
			if !strings.Contains(line, p) {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func TestSandboxFirewallSealsSandboxesBeforeTheAccept(t *testing.T) {
	s := sandboxFirewall
	flush := lineIndex(s, "flush chain inet fc forward")
	established := lineIndex(s, "add rule inet fc forward", "ct state established,related accept")
	private := lineIndex(s, "add rule inet fc forward", "iifname @slot_veths ip daddr", "drop")
	ipv6 := lineIndex(s, "add rule inet fc forward", "iifname @slot_veths meta nfproto ipv6", "drop")
	accept := lineIndex(s, "add rule inet fc forward iifname @slot_veths accept")
	for name, i := range map[string]int{"flush": flush, "established": established, "private": private, "ipv6": ipv6, "accept": accept} {
		if i < 0 {
			t.Fatalf("forward chain is missing its %s rule:\n%s", name, s)
		}
	}
	if !(flush < established && established < private && private < accept && ipv6 < accept) {
		t.Fatalf("the seal must come after the flush and before the slot accept: flush=%d established=%d private=%d ipv6=%d accept=%d",
			flush, established, private, ipv6, accept)
	}
	if n := strings.Count(s, "iifname @slot_veths accept"); n != 1 {
		t.Fatalf("slot traffic is accepted %d times; want exactly once, after the drops", n)
	}
}

func TestSandboxFirewallBlocksTheVNetMetadataAndHost(t *testing.T) {
	for _, dst := range []string{
		"10.0.0.0/8",     // the VNet: control plane, Postgres, orchestrator, workers; and other slots
		"169.254.0.0/16", // Azure IMDS
		"168.63.129.16",  // Azure wireserver
		"172.16.0.0/12",  // private
		"192.168.0.0/16", // private
		"100.64.0.0/10",  // CGNAT
		"127.0.0.0/8",    // loopback
	} {
		if !strings.Contains(sandboxBlockedDestinations, dst) {
			t.Errorf("sandboxBlockedDestinations does not block %s", dst)
		}
	}
	flush := lineIndex(sandboxFirewall, "flush chain inet fc input")
	replies := lineIndex(sandboxFirewall, "add rule inet fc input", "iifname @slot_veths ct state established,related accept")
	drop := lineIndex(sandboxFirewall, "add rule inet fc input", "iifname @slot_veths counter drop")
	if flush < 0 || replies < 0 || drop < 0 || !(flush < replies && replies < drop) {
		t.Fatalf("input chain must flush, let replies in, then drop everything else from slots: flush=%d replies=%d drop=%d", flush, replies, drop)
	}
	if !strings.Contains(sandboxFirewall, "add chain inet fc input { type filter hook input priority filter; policy accept; }") {
		t.Fatal("input chain must hook input with policy accept (it only filters slot traffic)")
	}
}

func TestApplySandboxFirewallRunsTheScript(t *testing.T) {
	saved := runNft
	t.Cleanup(func() { runNft = saved })

	var got string
	runNft = func(script string) error { got = script; return nil }
	if err := applySandboxFirewall(); err != nil {
		t.Fatalf("applySandboxFirewall: %v", err)
	}
	if got != sandboxFirewall {
		t.Fatal("applySandboxFirewall did not apply sandboxFirewall")
	}

	runNft = func(string) error { return errors.New("nft: syntax error") }
	err := applySandboxFirewall()
	if err == nil || !strings.Contains(err.Error(), "sandbox firewall") || !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("a failed apply must be an error that says what failed, got %v", err)
	}
}

// slotVethIPs mirrors provision.sh's build_slot: slot i's host and slot veth
// addresses.
func slotVethIPs(i int) (host, slot net.IP) {
	return net.IPv4(10, byte(66+i/256), byte(i%256), 1), net.IPv4(10, byte(66+i/256), byte(i%256), 2)
}

func TestSlotNetCoversEverySlotAndNotTheVNet(t *testing.T) {
	value := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `="?([^"\s]+)"?$`).FindStringSubmatch(provisionScript)
		if m == nil {
			t.Fatalf("provision.sh does not set %s", name)
		}
		return m[1]
	}
	_, slotNet, err := net.ParseCIDR(value("SLOT_NET"))
	if err != nil {
		t.Fatalf("SLOT_NET: %v", err)
	}
	maxSlots, err := strconv.Atoi(value("MAX_SLOT_COUNT"))
	if err != nil {
		t.Fatalf("MAX_SLOT_COUNT: %v", err)
	}
	if !strings.Contains(provisionScript, `ip saddr $SLOT_NET oifname "$MAIN_IF" masquerade`) {
		t.Fatal("the internet masquerade must cover SLOT_NET, or slots outside it lose internet")
	}
	// Slots past 255 left 10.66.0.0/16, the old masquerade range, and silently
	// lost internet; every slot up to the limit must be inside SLOT_NET.
	for _, i := range []int{0, 255, 256, 2559, maxSlots - 1} {
		host, slot := slotVethIPs(i)
		if !slotNet.Contains(host) || !slotNet.Contains(slot) {
			t.Errorf("slot %d (%s/%s) is outside SLOT_NET %s", i, host, slot, slotNet)
		}
	}
	if host, _ := slotVethIPs(maxSlots); slotNet.Contains(host) {
		t.Errorf("MAX_SLOT_COUNT %d is lower than SLOT_NET allows (slot %d is %s)", maxSlots, maxSlots, host)
	}
	// The slots' host-side addresses are routes on the host, so SLOT_NET must
	// stay clear of the networks the workers live in (Azure VNet and AWS VPC).
	for _, vnet := range []string{"10.0.0.0/16"} {
		_, n, _ := net.ParseCIDR(vnet)
		if slotNet.Contains(n.IP) || n.Contains(slotNet.IP) {
			t.Errorf("SLOT_NET %s overlaps the host network %s", slotNet, vnet)
		}
	}
}

func TestSlotMountsOnceRejectsDoubledSlots(t *testing.T) {
	slot := func(id, parent, ns, slot int) string {
		return fmt.Sprintf("%d %d 0:4 net:[%d] /run/netns/fc-ns-%d rw shared:%d - nsfs nsfs rw\n", id, parent, ns, slot, 40+slot)
	}
	other := "34 27 0:28 / /run rw,nosuid,nodev shared:12 - tmpfs tmpfs rw\n" +
		"60 34 0:28 /netns /run/netns rw,nosuid,nodev shared:12 - tmpfs tmpfs rw\n"
	once := other + slot(256, 60, 4026532390, 0) + slot(93, 60, 4026532395, 1) + slot(95, 60, 4026532399, 10)
	if !slotMountsOnce(once, 2) {
		t.Fatal("slots 0 and 1 each attached once: want true")
	}
	// Worker-1, 2026-10-25: each slot also attached, hidden, on /run (parent 34).
	doubled := once + slot(257, 34, 4026532390, 0)
	if slotMountsOnce(doubled, 2) {
		t.Fatal("slot 0 attached twice: want false")
	}
	if slotMountsOnce(once, 3) {
		t.Fatal("slot 2 not attached (fc-ns-10 is not fc-ns-2): want false")
	}
	if slotMountsOnce("", 1) {
		t.Fatal("no mounts: want false")
	}
}

func TestSlotVethsPresentNeedsEverySlot(t *testing.T) {
	links := "1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536 qdisc noqueue state UNKNOWN\n" +
		"2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc mq state UP\n" +
		"201: veth-fc-0@if200: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP\n" +
		"191: veth-fc-1@if190: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP\n" +
		"193: veth-fc-12@if192: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP\n"
	if !slotVethsPresent(links, 2) {
		t.Fatal("slots 0 and 1 both have a veth: want present")
	}
	// Namespace files can outlive their namespaces; a missing veth must force a rebuild.
	if slotVethsPresent(links, 3) {
		t.Fatal("slot 2 has no veth (veth-fc-12 is not veth-fc-2): want missing")
	}
	if slotVethsPresent("", 1) {
		t.Fatal("no links: want missing")
	}
}
