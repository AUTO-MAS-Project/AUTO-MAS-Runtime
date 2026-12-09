package filesystem

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

func TestWriteManagedFile_CreatesOverwritesAndRejectsOutsideRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "AUTO-MAS")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatal(err)
	}

	target, err := layout.OperationEvidenceFile("01K9T7W000A1B2C3D4E5F6G7H8")
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteManagedFile(t.Context(), layout, target, []byte("v1\n")); err != nil {
		t.Fatalf("WriteManagedFile(create) error = %v", err)
	}
	if err := WriteManagedFile(t.Context(), layout, target, []byte("v2\n")); err != nil {
		t.Fatalf("WriteManagedFile(overwrite) error = %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "v2\n" {
		t.Fatalf("ReadFile() = (%q, %v), want v2", string(got), err)
	}

	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := WriteManagedFile(t.Context(), layout, outside, []byte("nope")); err == nil {
		t.Fatalf("WriteManagedFile(outside) = nil, want rejection")
	}
}
