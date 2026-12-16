package handoff

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func exclusive(t *testing.T, path string) func() {
	t.Helper()
	name, e := windows.UTF16PtrFromString(path)
	if e != nil {
		t.Fatal(e)
	}
	h, e := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if e != nil {
		t.Fatal(e)
	}
	return func() { windows.CloseHandle(h) }
}
func TestDirectoryOccupiedAndSettlementRetry(t *testing.T) {
	f := setup(t)
	release := exclusive(t, f.l.VenvDir())
	_, e := f.run(t, "swap")
	release()
	requireCode(t, e, "DIRECTORY_OCCUPIED")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
	f.success(t, "swap")
	f.m.Stage = "completed"
	f.m.Status = "ready"
	release = exclusive(t, filepath.Join(f.prev, "version"))
	r := f.success(t, "settle")
	release()
	if r["cleanupPending"] != true {
		t.Fatal(r)
	}
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
	if r = f.success(t, "settle"); r["cleanupPending"] != false {
		t.Fatal(r)
	}
	if _, e := os.Stat(f.prev); !os.IsNotExist(e) {
		t.Fatalf("previous still exists: %v", e)
	}
}

func TestHotUpdateSourceOnlyOccupied(t *testing.T) {
	f := setupSourceOnly(t)
	release := exclusive(t, filepath.Join(f.l.VenvDir(), "pyvenv.cfg"))
	_, err := f.run(t, "swap")
	release()
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "DIRECTORY_OCCUPIED" || !failure.Retryable {
		t.Fatalf("got %v, want retryable DIRECTORY_OCCUPIED", err)
	}
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
	f.success(t, "swap")
}
