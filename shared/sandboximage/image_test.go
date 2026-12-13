package sandboximage

import (
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "default", want: Default},
		{name: "normalized", input: " Ubuntu-24.04 ", want: "ubuntu-24.04"},
		{name: "invalid separator", input: "ubuntu:latest", wantErr: true},
		{name: "invalid path", input: "../ubuntu", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Normalize(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Normalize(%q) error = %v, wantErr %t", tt.input, err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("Normalize(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestPoolKeySeparatesImageAndSize(t *testing.T) {
	if got := PoolKey("ubuntu", "2:512:10"); got != "ubuntu:2:512:10" {
		t.Fatalf("PoolKey() = %q", got)
	}
}

func TestSizeAllowed(t *testing.T) {
	cases := []struct {
		image, size string
		want        bool
	}{
		{Default, "nano", true},
		{Default, "medium", true},
		{Default, "large", false},
		{"agents", "large", true}, // the old name of 2cpu-4gb
		{"agents", "2cpu-4gb", true},
		{"agents", "2cpu-8gb", true},
		{"agents", "8cpu-32gb", true},
		{"agents", "nano", false},
		{Default, "2cpu-8gb", false},
		{"debian", "small", true},
		{"ubuntu", "2cpu-8gb", false},
		{"ubuntu-agents", "2cpu-8gb", true},
		{"ubuntu-agents", "8cpu-32gb", true},
		{"ubuntu-agents", "nano", false},
		{"custom-image", "large", true}, // unknown images are left to worker routing
	}
	for _, c := range cases {
		if got := SizeAllowed(c.image, c.size); got != c.want {
			t.Errorf("SizeAllowed(%q, %q) = %v, want %v", c.image, c.size, got, c.want)
		}
	}
}

func TestResolve(t *testing.T) {
	cases := []struct {
		os, template, image string
		want                string
		wantErr             bool
	}{
		{"", "", "", Default, false},              // nothing set: default image
		{"", "", "agents", "agents", false},       // legacy image field
		{"debian", "agents", "", "agents", false}, // new fields
		{"alpine", "agents", "", "agents", false}, // where agents was before it moved to Debian
		{"", "agents", "", "agents", false},       // os defaults to alpine, which agents moved from
		{"alpine", "", "", Default, false},        // template defaults to base
		{"debian", "agents", "agents", "agents", false},
		{"alpine", "agents", "alpine", "", true}, // image conflicts with template
		{"debian", "", "", "debian", false},      // template defaults to base
		{"ubuntu", "base", "", "ubuntu", false},
		{"ubuntu", "agents", "", "ubuntu-agents", false},
		{"ubuntu", "agents", "agents", "", true}, // Debian's agents image isn't Ubuntu's
		{"fedora", "base", "", "", true},         // unknown os
		{"alpine", "aws-cli", "", "", true},      // unknown template
	}
	for _, c := range cases {
		got, err := Resolve(c.os, c.template, c.image)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("Resolve(%q, %q, %q) = %q, %v; want %q, err=%v", c.os, c.template, c.image, got, err, c.want, c.wantErr)
		}
	}
	if os, template := Describe("agents"); os != "debian" || template != "agents" {
		t.Errorf("Describe(agents) = %q, %q", os, template)
	}
	if os, template := Describe("ubuntu-agents"); os != "ubuntu" || template != "agents" {
		t.Errorf("Describe(ubuntu-agents) = %q, %q", os, template)
	}
}

func TestEveryImageSizeIsOnTheMenu(t *testing.T) {
	for image, names := range sizesByImage {
		for _, name := range names {
			if _, err := vmsize.ByName(name); err != nil {
				t.Errorf("image %q lists size %q, which vmsize doesn't have: %v", image, name, err)
			}
		}
	}
}
