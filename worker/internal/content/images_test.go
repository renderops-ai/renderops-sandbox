package content

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
)

func TestParseWorkerImages(t *testing.T) {
	sum := strings.Repeat("a", 64)
	images, err := parseWorkerImages(" agents=agents-20261014-abc1234@" + sum + " ,")
	if err != nil || len(images) != 1 || images[0].Name != "agents" || images[0].Version != "agents-20261014-abc1234" || images[0].SHA256 != sum {
		t.Fatalf("parse = %+v, %v", images, err)
	}
	if images, err := parseWorkerImages(""); err != nil || len(images) != 0 {
		t.Fatalf("empty = %+v, %v", images, err)
	}
	for _, bad := range []string{"agents=v1", "agents=v1@short", "alpine=v1@" + sum, "../x=v1@" + sum} {
		if _, err := parseWorkerImages(bad); err == nil {
			t.Errorf("parseWorkerImages(%q) accepted", bad)
		}
	}
}

func TestWriteSparseRoundTrip(t *testing.T) {
	data := make([]byte, 300<<10) // zero blocks with data in the middle and a partial tail
	copy(data[70<<10:], "middle")
	data[len(data)-1] = 7
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSparse(f, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("round trip mismatch: got %d bytes", len(got))
	}
}

func TestImageSizesServedByThisWorker(t *testing.T) {
	names := func(sizes []vmsize.Size) []string {
		var out []string
		for _, s := range sizes {
			out = append(out, s.Name)
		}
		return out
	}
	t.Setenv("WORKER_AGENT_SIZES", "")
	if got := names(imageSizes("agents", parseAgentSizes(workerconfig.Load().Images.AgentSizes))); strings.Join(got, ",") != "2cpu-4gb,2cpu-8gb" {
		t.Errorf("default agent sizes = %v", got)
	}
	t.Setenv("WORKER_AGENT_SIZES", " large, 8cpu-32gb ,bogus")
	if got := names(imageSizes("agents", parseAgentSizes(workerconfig.Load().Images.AgentSizes))); strings.Join(got, ",") != "2cpu-4gb,8cpu-32gb" {
		t.Errorf("configured agent sizes = %v", got)
	}
	if got := names(imageSizes(sandboximage.Default, map[string]bool{})); strings.Join(got, ",") != "nano,small,medium" {
		t.Errorf("the default image keeps the standard menu: %v", got)
	}
	for _, image := range []string{"debian", "ubuntu"} {
		if got := names(imageSizes(image, parseAgentSizes(workerconfig.Load().Images.AgentSizes))); strings.Join(got, ",") != "nano,small,medium" {
			t.Errorf("WORKER_AGENT_SIZES must not filter %s's standard sizes: %v", image, got)
		}
	}
}
