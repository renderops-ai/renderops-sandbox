package firecracker

import (
	"fmt"
	"log/slog"
)

// renameTAP renames a slot's TAP inside the slot's network namespace. A restore
// does it twice (to the name the snapshot expects, then back), and doing it with
// nsenter + ip started two programs per rename: in a burst of 1,000 restores,
// about two thirds of a restore's time was spent in those renames. It renames
// from this process (renameLinkIn); if that fails it falls back to ip, as
// before, and logs why.
func renameTAP(netns, from, to string) error {
	err := renameLinkIn(netns, from, to)
	if err == nil {
		return nil
	}
	slog.Warn("in-process TAP rename failed, using ip", "component", "worker", "netns", netns, "from", from, "to", to, "err", err)
	if out, ipErr := ipIn(netns, "link", "set", from, "name", to).CombinedOutput(); ipErr != nil {
		return fmt.Errorf("%w; ip: %v: %s", err, ipErr, out)
	}
	return nil
}
