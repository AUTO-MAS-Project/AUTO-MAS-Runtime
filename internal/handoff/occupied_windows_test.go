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
	interruptLegacySourceSwap(t, f)
	f.success(t, "swap")
}

func TestPartialSwapWhileCheckoutOccupied(t *testing.T) {
	f := setup(t)
	f.m.Kind = "same_sdk_hot_update"
	f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
	staged := filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir)
	f.m.Target.TargetSourceCommit = initRepo(t, staged, "target")
	// 允许读取并核验暂存仓库，阻止重命名。这样可在 venv 已换入、源码尚未换入时复核真实现场。
	name, err := windows.UTF16PtrFromString(staged)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer windows.CloseHandle(h)
		_, err = f.run(t, "swap")
		requireCode(t, err, "DIRECTORY_OCCUPIED")
		r := f.success(t, "verify-takeover")
		if r["venvState"] != "installed" || r["sourceState"] != "previous_saved" || r["nextStep"] != "resume_swap" {
			t.Fatal(r)
		}
		checkText(t, filepath.Join(f.prev, "version"), "old")
		checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
	}()
	f.success(t, "swap")
	f.success(t, "swap")
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "target")
	checkText(t, filepath.Join(filepath.Dir(f.prev), "repo", "file"), "baseline")
}
