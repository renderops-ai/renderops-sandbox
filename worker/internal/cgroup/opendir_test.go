package cgroup

import "testing"

func TestOpenDirOpensTheCgroupDirectory(t *testing.T) {
	c := &Cgroup{path: t.TempDir()}
	dir, err := c.OpenDir()
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if info, err := dir.Stat(); err != nil || !info.IsDir() {
		t.Fatalf("opened %v, %v", info, err)
	}
	if _, err := (&Cgroup{path: c.path + "/missing"}).OpenDir(); err == nil {
		t.Fatal("opened a missing cgroup")
	}
}
