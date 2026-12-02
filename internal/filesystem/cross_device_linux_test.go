package filesystem_test

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

func TestLinuxFilesystem_CrossDevice(t *testing.T) {
	var root, child unix.Stat_t
	if err := unix.Stat("/dev", &root); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat("/dev/pts", &child); err != nil {
		t.Fatal(err)
	}
	if root.Dev == child.Dev {
		t.Fatal("cross-device gate requires a distinct /dev/pts mount")
	}
	layout, err := config.NewLayout("/dev", "/")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := filesystem.OpenManagedDirectory(t.Context(), layout, "/dev/pts")
	if err == nil {
		_ = lease.Close()
		t.Fatal("got cross-device lease, want EXDEV rejection")
	}
	if !errors.Is(err, unix.EXDEV) {
		t.Fatalf("got %v, want EXDEV", err)
	}
}
