package backend

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOperationCleanup_UnconfirmedTreeKeepsTransaction(t *testing.T) {
	f := newBackendFixture(t)
	supervisor := f.supervisor()
	dir := filepath.Join(supervisor.layout.StateDir(), "operations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	f.health.err = errors.New("health check failed")
	f.proc.waitEmptyErr = errors.New("job membership unknown")
	if err := supervisor.Supervise(t.Context(), f.request()); err == nil {
		t.Fatal("unconfirmed shutdown succeeded")
	}
	if f.state.removeCalls != 0 {
		t.Fatalf("removed backend transaction %d times after ambiguous tree exit", f.state.removeCalls)
	}
}

func TestOperationPaths_SeparateDataAndSource(t *testing.T) {
	root, repo := t.TempDir(), t.TempDir()
	t.Setenv("AUTO_MAS_OPERATION_ID", "01K9T1B000A1B2C3D4E5F6G7H8")
	t.Setenv("AUTO_MAS_DATA_ROOT", root)
	got, entry, err := operationPaths(t.Context(), "", repo, "main.py")
	if err != nil || got != root || entry != filepath.Join(repo, "main.py") {
		t.Fatalf("launch paths = %q, %q, %v", got, entry, err)
	}
	t.Setenv("AUTO_MAS_DATA_ROOT", "relative")
	if _, _, err := operationPaths(t.Context(), "", repo, "main.py"); err == nil {
		t.Fatal("accepted relative data root")
	}
	t.Setenv("AUTO_MAS_DATA_ROOT", "")
	if cwd, _, err := operationPaths(t.Context(), root, repo, "main.py"); err != nil || cwd != root {
		t.Fatalf("default cwd = %q, %v", cwd, err)
	}
}
