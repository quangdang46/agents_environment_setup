package state

import (
	"os"
	"testing"
	"time"
)

// SaveIfChanged is what lets setup persist progress after every
// verified tool without rewriting the file when nothing changed. The
// contract is about what reached disk, so the test reads the file
// back through a fresh store.
func TestSaveIfChangedWritesOnlyOnChange(t *testing.T) {
	path := statePath(t)
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.Set("jq", Installed{Strategy: "package", Version: "1.7", InstalledAt: "2026-12-11T00:00:00Z"})

	wrote, err := s.SaveIfChanged()
	if err != nil {
		t.Fatalf("SaveIfChanged: %v", err)
	}
	if !wrote {
		t.Fatal("first SaveIfChanged did not write a new state file")
	}
	info1, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	// Nothing changed: no write, and the file's mtime proves it.
	time.Sleep(10 * time.Millisecond)
	wrote, err = s.SaveIfChanged()
	if err != nil {
		t.Fatalf("SaveIfChanged (unchanged): %v", err)
	}
	if wrote {
		t.Error("SaveIfChanged rewrote an unchanged state file")
	}
	info2, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !info2.ModTime().Equal(info1.ModTime()) {
		t.Errorf("mtime moved on an unchanged save: %v -> %v", info1.ModTime(), info2.ModTime())
	}

	// A change writes, and a fresh store reads it back.
	s.Set("bat", Installed{Strategy: "package", Version: "0.24", InstalledAt: "2026-12-11T00:00:00Z"})
	wrote, err = s.SaveIfChanged()
	if err != nil {
		t.Fatalf("SaveIfChanged (changed): %v", err)
	}
	if !wrote {
		t.Fatal("SaveIfChanged skipped a changed state")
	}
	fresh, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, ok := fresh.Get("bat"); !ok {
		t.Error("fresh store does not see bat; the change never reached disk")
	}
	if _, ok := fresh.Get("jq"); !ok {
		t.Error("fresh store lost jq")
	}
}
