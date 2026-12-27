package filesystem

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestInstallerExclusiveLockExcludesAllRuntimeLeases(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".auto-mas-install.lock")
	installer, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer installer.Close()
	tryExclusive := func() error {
		return windows.LockFileEx(windows.Handle(installer.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	}
	host, err := sharedInstallLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	child, err := sharedInstallLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if err := tryExclusive(); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("installer didn't conflict with runtime: %v", err)
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tryExclusive(); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("installer didn't conflict with active child: %v", err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tryExclusive(); err != nil {
		t.Fatal(err)
	}
	if f, err := sharedInstallLock(path); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("runtime didn't conflict with installer: %v", err)
	}
}
