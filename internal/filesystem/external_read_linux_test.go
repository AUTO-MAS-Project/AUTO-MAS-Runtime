package filesystem_test

import (
	"errors"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"os"
	"path/filepath"
	"testing"
)

func TestLinuxExternalRead_OrdinaryAndLinks(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "capabilities.json")
	if err := os.WriteFile(path, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := filesystem.ReadExternalFile(t.Context(), path, 4)
	if err != nil || string(data) != "safe" {
		t.Fatalf("got %q, %v, want safe", data, err)
	}
	if _, err := filesystem.ReadExternalFile(t.Context(), path, 3); !errors.Is(err, filesystem.ErrStateFileTooLarge) {
		t.Fatalf("got %v, want size rejection", err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := filesystem.ReadExternalFile(t.Context(), link, 10); err == nil {
		t.Fatal("got nil, want symlink rejection")
	}
}
