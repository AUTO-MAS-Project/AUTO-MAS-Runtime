//go:build linux

package filesystem_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

type posixAuditor struct {
	records []filesystem.DeleteAuditRecord
}

func (a *posixAuditor) RecordDeletion(_ context.Context, r filesystem.DeleteAuditRecord) error {
	a.records = append(a.records, r)
	return nil
}
func TestPOSIXDelete_RejectsRootSymlink(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	audit := &posixAuditor{}
	op, err := filesystem.New(t.Context(), layout, audit)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "keep")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(layout.UVCacheDir()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, layout.UVCacheDir()); err != nil {
		t.Fatal(err)
	}
	request := filesystem.DeleteRequest{Kind: filesystem.DeleteUVCache, Target: layout.UVCacheDir(), OperationID: "op", Reason: "test"}
	if _, err = op.RemoveTree(t.Context(), request); err == nil {
		t.Fatal("got successful root link replacement, want rejection")
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("outside file changed: %q %v", data, err)
	}
	if info, err := os.Lstat(layout.UVCacheDir()); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("root link = %v, %v, want preserved", info, err)
	}
	request.Target = layout.DataDir()
	if _, err = op.RemoveTree(t.Context(), request); err == nil {
		t.Fatal("got successful user data deletion, want rejection")
	}
}

func TestPOSIXDelete_OnlyUVCacheAllowsLeafSymlinks(t *testing.T) {
	layout, err := config.NewLayout(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "keep")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	op, err := filesystem.New(t.Context(), layout, &posixAuditor{})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(layout.UVCacheDir(), 0700); err != nil {
		t.Fatal(err)
	}
	cacheLink := filepath.Join(layout.UVCacheDir(), "archive-link")
	if err := os.Symlink(outside, cacheLink); err != nil {
		t.Fatal(err)
	}
	result, err := op.RemoveTree(t.Context(), filesystem.DeleteRequest{
		Kind: filesystem.DeleteUVCache, Target: layout.UVCacheDir(), OperationID: "uv-cache", Reason: "test",
	})
	if err != nil || !result.Removed {
		t.Fatalf("RemoveTree(UVCache) = %+v, %v, want removed", result, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("external target changed: %q, %v", data, err)
	}

	if err := os.MkdirAll(layout.BuildCacheDir(), 0700); err != nil {
		t.Fatal(err)
	}
	buildLink := filepath.Join(layout.BuildCacheDir(), "archive-link")
	if err := os.Symlink(outside, buildLink); err != nil {
		t.Fatal(err)
	}
	if _, err := op.RemoveTree(t.Context(), filesystem.DeleteRequest{
		Kind: filesystem.DeleteBuildCache, Target: layout.BuildCacheDir(), OperationID: "build-cache", Reason: "test",
	}); err == nil {
		t.Fatal("got successful build cache leaf link removal, want rejection")
	}
	if info, err := os.Lstat(buildLink); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("build cache link = %v, %v, want preserved", info, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("external target changed after rejection: %q, %v", data, err)
	}
}

func TestPOSIXDelete_ProtectUserData(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	audit := &posixAuditor{}
	op, err := filesystem.New(t.Context(), layout, audit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.UVCacheDir(), 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "keep")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(layout.UVCacheDir(), "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	request := filesystem.DeleteRequest{Kind: filesystem.DeleteUVCache, Target: layout.UVCacheDir(), OperationID: "op", Reason: "test"}
	if result, err := op.RemoveTree(t.Context(), request); err != nil || !result.Removed {
		t.Fatalf("got %+v, %v, want cache removed without following links", result, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("outside file changed: %q %v", data, err)
	}
	request.Target = layout.DataDir()
	if _, err = op.RemoveTree(t.Context(), request); err == nil {
		t.Fatal("got successful user data deletion, want rejection")
	}
}

func TestLinuxDelete_ManagedEnvironmentLinks(t *testing.T) {
	for _, kind := range []filesystem.DeleteKind{filesystem.DeleteManagedVenv, filesystem.DeleteManagedPython} {
		t.Run(string(kind), func(t *testing.T) {
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			path := layout.VenvDir()
			if kind == filesystem.DeleteManagedPython {
				path = layout.PythonDir()
			}
			if err := os.MkdirAll(filepath.Join(path, "bin"), 0700); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "keep")
			if err := os.WriteFile(outside, []byte("shared"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(path, "bin", "python")); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(outside, filepath.Join(path, "shared")); err != nil {
				t.Fatal(err)
			}
			op, err := filesystem.New(t.Context(), layout, &posixAuditor{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := op.RemoveTree(t.Context(), filesystem.DeleteRequest{Kind: kind, Target: path, OperationID: "links", Reason: "test"})
			if err != nil || !got.Removed {
				t.Fatalf("got %+v, %v, want managed tree removed", got, err)
			}
			data, err := os.ReadFile(outside)
			if err != nil || string(data) != "shared" {
				t.Fatalf("got %q, %v, want shared inode preserved", data, err)
			}
		})
	}
}
