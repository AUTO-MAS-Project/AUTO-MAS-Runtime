package oparchive

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// 模拟不提供文件编号的目录枚举，保留真实文件属性和句柄。
type enumeratedInfo struct{ fs.FileInfo }

func TestSourceWithoutEnumerationID(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "data/f", "one")
	name := "data/f"
	path := filepath.Join(root, name)
	inspect := func(path string) fs.FileInfo {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		result, err := sourceInfoForVolume(0, path, enumeratedInfo{info})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	dir := filepath.Dir(path)
	beforeDir := inspect(dir)
	before := inspect(path)
	if _, err := readRow(t.Context(), path, name, before, nil); err != nil {
		t.Fatalf("unchanged file: %v", err)
	}
	if !os.SameFile(beforeDir, inspect(dir)) {
		t.Fatal("unchanged directory rejected")
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, name, "one")
	if os.SameFile(beforeDir, inspect(dir)) {
		t.Fatal("replaced directory accepted")
	}
	if _, err := readRow(t.Context(), path, name, before, nil); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("replacement: got %v, want ErrSourceChanged", err)
	}
}
