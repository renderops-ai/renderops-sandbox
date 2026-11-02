package firecracker

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// nftCommand runs nft with args. A variable so tests can see the calls without root.
var nftCommand = func(args ...string) ([]byte, error) {
	return exec.Command("nft", args...).CombinedOutput()
}

// slotEgress remembers which slots' host veths are in the nftables `blocked_veths`
// set, so SetSlotEgress runs nft only when a slot's state changes. nft changes run
// one at a time on the host, and deleting an absent element aborts its transaction
// and waits out an RCU grace period (11 ms idle, ~30 ms during a burst): running it
// on every create capped creates at ~33 per second. The set is read once, on first
// use; nothing else changes it while the worker runs. If it can't be read, every
// call runs nft as before.
type slotEgress struct {
	once    sync.Once
	mu      sync.Mutex
	known   bool
	blocked map[int]bool // slot -> its veth is in blocked_veths
}

func (e *slotEgress) load() {
	e.once.Do(func() {
		out, err := nftCommand("-j", "list", "set", "inet", "fc", "blocked_veths")
		if err != nil {
			slog.Warn("egress: cannot read blocked_veths, running nft on every create",
				"err", err, "output", strings.TrimSpace(string(out)))
			return
		}
		blocked, err := parseBlockedVeths(out)
		if err != nil {
			slog.Warn("egress: cannot parse blocked_veths, running nft on every create", "err", err)
			return
		}
		e.mu.Lock()
		e.blocked, e.known = blocked, true
		e.mu.Unlock()
		slog.Info("egress: blocked slots loaded", "blocked", len(blocked))
	})
}

// state returns whether the slot's veth is blocked, and whether that is known.
func (e *slotEgress) state(slot int) (blocked, known bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.blocked[slot], e.known
}

// record notes the slot's new state after nft applied it.
func (e *slotEgress) record(slot int, blocked bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.known {
		e.blocked[slot] = blocked
	}
}

// parseBlockedVeths reads `nft -j list set inet fc blocked_veths`. nft leaves out
// "elem" when the set is empty.
func parseBlockedVeths(out []byte) (map[int]bool, error) {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Name string            `json:"name"`
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("decode nft json: %w", err)
	}
	for _, item := range doc.Nftables {
		if item.Set == nil || item.Set.Name != "blocked_veths" {
			continue
		}
		blocked := make(map[int]bool, len(item.Set.Elem))
		for _, raw := range item.Set.Elem {
			var name string
			if err := json.Unmarshal(raw, &name); err != nil {
				return nil, fmt.Errorf("blocked_veths element %s is not an interface name", raw)
			}
			n, err := strconv.Atoi(strings.TrimPrefix(name, "veth-fc-"))
			if !strings.HasPrefix(name, "veth-fc-") || err != nil || n < 0 {
				return nil, fmt.Errorf("unexpected blocked_veths element %q", name)
			}
			blocked[n] = true
		}
		return blocked, nil
	}
	return nil, fmt.Errorf("no blocked_veths set in nft output")
}
