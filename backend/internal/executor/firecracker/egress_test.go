package firecracker

import (
	"errors"
	"strings"
	"testing"
)

// Real `nft -j list set inet fc blocked_veths` output (nft 1.0.9), with and
// without elements.
const (
	nftBlockedVethsEmpty = `{"nftables": [{"metainfo": {"version": "1.0.9", "release_name": "Old Doc Yak #3", "json_schema_version": 1}}, {"set": {"family": "inet", "name": "blocked_veths", "table": "fc", "type": "ifname", "handle": 4}}]}`
	nftBlockedVethsSlot3 = `{"nftables": [{"metainfo": {"version": "1.0.9", "release_name": "Old Doc Yak #3", "json_schema_version": 1}}, {"set": {"family": "inet", "name": "blocked_veths", "table": "fc", "type": "ifname", "handle": 4, "elem": ["veth-fc-3"]}}]}`
)

func TestParseBlockedVeths(t *testing.T) {
	blocked, err := parseBlockedVeths([]byte(nftBlockedVethsEmpty))
	if err != nil || len(blocked) != 0 {
		t.Fatalf("empty set: got %v, %v", blocked, err)
	}
	blocked, err = parseBlockedVeths([]byte(nftBlockedVethsSlot3))
	if err != nil || len(blocked) != 1 || !blocked[3] {
		t.Fatalf("slot 3 blocked: got %v, %v", blocked, err)
	}
	for _, bad := range []string{
		`not json`,
		`{"nftables": [{"metainfo": {}}]}`,
		`{"nftables": [{"set": {"name": "blocked_veths", "elem": ["eth0"]}}]}`,
		`{"nftables": [{"set": {"name": "blocked_veths", "elem": [{"elem": {"val": "veth-fc-3"}}]}}]}`,
	} {
		if _, err := parseBlockedVeths([]byte(bad)); err == nil {
			t.Errorf("parseBlockedVeths(%s): want an error", bad)
		}
	}
}

// fakeNft replaces nftCommand: the list call returns listOut/listErr, every other
// call is recorded as "<op> <slot elem>" and succeeds.
func fakeNft(t *testing.T, listOut string, listErr error) *[]string {
	t.Helper()
	var calls []string
	orig := nftCommand
	nftCommand = func(args ...string) ([]byte, error) {
		if args[0] == "-j" {
			return []byte(listOut), listErr
		}
		calls = append(calls, args[0]+" "+args[len(args)-1])
		return nil, nil
	}
	t.Cleanup(func() { nftCommand = orig })
	return &calls
}

func TestSetSlotEgressRunsNftOnlyWhenTheSlotChanges(t *testing.T) {
	calls := fakeNft(t, nftBlockedVethsSlot3, nil)
	f := &FireCrackerManager{}
	steps := []struct {
		slot  int
		allow bool
		want  string // the nft call, or "" for none
	}{
		{5, true, ""},                       // unblocked already: the common create
		{5, true, ""},                       //
		{3, true, `delete { "veth-fc-3" }`}, // stale block from before: removed once
		{3, true, ""},                       //
		{5, false, `add { "veth-fc-5" }`},   // internet=false
		{5, false, ""},                      //
		{5, true, `delete { "veth-fc-5" }`}, // the slot's next sandbox has internet
		{-1, false, ""},                     // cold boot, no slot
	}
	for i, s := range steps {
		before := len(*calls)
		if err := f.SetSlotEgress(s.slot, s.allow); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		got := ""
		if len(*calls) > before {
			got = strings.Join((*calls)[before:], "; ")
		}
		if got != s.want {
			t.Fatalf("step %d: SetSlotEgress(%d, %v) ran %q, want %q", i, s.slot, s.allow, got, s.want)
		}
	}
}

func TestSetSlotEgressRunsNftEveryTimeWhenTheSetCantBeRead(t *testing.T) {
	calls := fakeNft(t, "", errors.New("nft: no such table"))
	f := &FireCrackerManager{}
	for range 3 {
		if err := f.SetSlotEgress(7, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(*calls) != 3 {
		t.Fatalf("ran nft %d times, want 3 (unknown state must never be skipped)", len(*calls))
	}
}
