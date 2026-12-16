package cli

import (
	"path/filepath"
	"testing"
)

func TestStartupLeaseReleasesWithoutUnlink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operation.lock")
	first, err := openOperationLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, e := openOperationLock(path); e == nil {
		second.Close()
		first.Close()
		t.Fatal("duplicate lease")
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := openOperationLock(path)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}
