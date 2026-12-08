package handoff

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestEnvironment_InterpreterSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX venv interpreter links only")
	}
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "python3")
	put(t, target, "interpreter")
	put(t, filepath.Join(root, "lib", "site-packages", "allowed-1.0.dist-info", "METADATA"), "Name: allowed\nVersion: 1.0\n")
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(bin, "python")); err != nil {
		t.Fatal(err)
	}
	if _, err := EnvironmentDigest(root); err != nil {
		t.Fatal(err)
	}
	if err := checkVersions(root, map[string][]string{"banned": {"1.0"}}); err != nil {
		t.Fatal(err)
	}
}

func TestEnvironment_RejectsDistributionSymlinks(t *testing.T) {
	for _, entry := range []string{"dist-info", "METADATA"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			site := filepath.Join(root, "lib", "site-packages")
			put(t, filepath.Join(site, "allowed-1.0.dist-info", "METADATA"), "Name: allowed\nVersion: 1.0\n")
			target := t.TempDir()
			meta := "METADATA"
			put(t, filepath.Join(target, meta), "Name: banned\nVersion: 1.0.0\n")
			link := filepath.Join(site, "banned-1.0.0.dist-info")
			if entry == meta {
				if err := os.Mkdir(link, 0700); err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(link, meta)
				target = filepath.Join(target, meta)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := EnvironmentDigest(root); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Errorf("digest error = %v, want symlink rejection", err)
			}
			if err := checkVersions(root, map[string][]string{"banned": {"1.0.0"}}); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Errorf("version check error = %v, want symlink rejection", err)
			}
		})
	}
}
