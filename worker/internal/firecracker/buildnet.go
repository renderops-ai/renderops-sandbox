package firecracker

// Jailed template builds run in a network namespace of their own holding the slot
// TAP: the same name, address and MAC every slot's TAP has (bootstrap.SlotTAPName,
// bootstrap.SlotTAPMAC). The snapshot records the TAP's name, so a template built
// this way restores on any slot without renaming the TAP.

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/bootstrap"
)

// buildNetnsPrefix names template-build namespaces in /var/run/netns.
const buildNetnsPrefix = "fc-build-"

// createBuildNetns makes the namespace for the template build of VM vmID, with
// the slot TAP owned by uid (the build's jail user).
func createBuildNetns(vmID string, uid int) (string, error) {
	ns := buildNetnsPrefix + vmID
	if out, err := exec.Command("ip", "netns", "add", ns).CombinedOutput(); err != nil {
		return "", fmt.Errorf("create netns %s: %w: %s", ns, err, out)
	}
	tap := bootstrap.SlotTAPName
	for _, step := range [][]string{
		{"link", "set", "lo", "up"},
		{"tuntap", "add", tap, "mode", "tap", "user", strconv.Itoa(uid), "group", strconv.Itoa(uid)},
		{"link", "set", tap, "address", bootstrap.SlotTAPMAC},
		{"addr", "add", slotTAPHostIP + "/30", "dev", tap},
		{"link", "set", tap, "up"},
	} {
		if out, err := ipIn(ns, step...).CombinedOutput(); err != nil {
			deleteBuildNetns(ns)
			return "", fmt.Errorf("netns %s: ip %s: %w: %s", ns, strings.Join(step, " "), err, out)
		}
	}
	return ns, nil
}

// deleteBuildNetns removes a template build's namespace and the TAP in it.
func deleteBuildNetns(ns string) {
	if out, err := exec.Command("ip", "netns", "del", ns).CombinedOutput(); err != nil {
		slog.Warn("delete template build netns", "component", "worker", "netns", ns, "err", err, "output", strings.TrimSpace(string(out)))
	}
}

// clearStaleBuildNetns removes build namespaces a previous worker left behind.
func clearStaleBuildNetns() {
	entries, err := os.ReadDir("/var/run/netns")
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("list netns for stale template builds", "component", "worker", "err", err)
		}
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), buildNetnsPrefix) {
			deleteBuildNetns(e.Name())
		}
	}
}
