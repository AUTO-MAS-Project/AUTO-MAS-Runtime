package release

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssembleRuntimeRelease_AssetMatrix(t *testing.T) {
	if _, err := exec.LookPath("pwsh"); err != nil {
		t.Skip("release assembly test needs pwsh")
	}
	const tag = "v1.2.3"
	const checksumName = "SHA256SUMS.txt"
	names := [...]string{
		"auto-mas-runtime-v1.2.3.exe",
		"auto-mas-runtime_v1.2.3_linux_amd64",
		"auto-mas-runtime_v1.2.3_linux_arm64",
		"auto-mas-runtime_v1.2.3_darwin_amd64",
		"auto-mas-runtime_v1.2.3_darwin_arm64",
	}
	const matrixError = "release must contain exactly"
	tests := []struct {
		name      string
		lastAsset string
		extra     string
		empty     bool
		handoff   string
		wantError string
	}{
		{name: "complete", lastAsset: names[4]},
		{name: "wrong case", lastAsset: strings.ToUpper(names[4]), wantError: matrixError},
		{name: "missing", wantError: matrixError},
		{name: "extra", lastAsset: names[4], extra: "auto-mas-runtime-extra", wantError: matrixError},
		{name: "empty", lastAsset: names[4], empty: true, wantError: "empty release asset: " + names[4]},
		{name: "missing macOS handoff", lastAsset: names[4], handoff: "missing", wantError: "missing macOS build checksum: " + names[4]},
		{name: "malformed macOS handoff", lastAsset: names[4], handoff: "malformed", wantError: "invalid macOS build checksum: " + names[4]},
		{name: "changed macOS bytes after smoke", lastAsset: names[4], handoff: "changed", wantError: "macOS release asset differs from smoke-verified build"},
	}
	script := filepath.Join(repositoryRoot(t), "scripts", "assemble-runtime-release.ps1")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			hashes := make(map[string]string, len(names))
			inputs := names
			inputs[4] = tc.lastAsset
			for _, name := range append(inputs[:], tc.extra) {
				if name == "" {
					continue
				}
				payload := []byte(name)
				if tc.empty && name == tc.lastAsset {
					payload = nil
				}
				if err := os.WriteFile(filepath.Join(dir, name), payload, 0o600); err != nil {
					t.Fatal(err)
				}
				hashes[name] = fmt.Sprintf("%x", sha256.Sum256(payload))
			}
			handoffDir := filepath.Join(dir, "darwin-hashes")
			if err := os.Mkdir(handoffDir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range names[3:] {
				if name == names[4] && tc.handoff == "missing" {
					continue
				}
				hash := hashes[name]
				if name == names[4] && tc.handoff == "malformed" {
					hash = "not-a-digest"
				}
				if err := os.WriteFile(filepath.Join(handoffDir, name+".sha256"), []byte(hash+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.handoff == "changed" {
				if err := os.WriteFile(filepath.Join(dir, names[4]), []byte("changed after smoke"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			manifest := filepath.Join(dir, checksumName)
			const stale = "old checksum manifest\n"
			if err := os.WriteFile(manifest, []byte(stale), 0o600); err != nil {
				t.Fatal(err)
			}
			output, runErr := runPwsh(t, script, "-Tag", tag, "-AssetsDirectory", dir)
			data, err := os.ReadFile(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if runErr == nil || !strings.Contains(output, tc.wantError) {
					t.Fatalf("got assembly output %q and error %v, want %q failure", output, runErr, tc.wantError)
				}
				if string(data) != stale {
					t.Fatalf("got checksum manifest %q, want existing manifest preserved", data)
				}
				return
			}
			if runErr != nil {
				t.Fatalf("assemble release: %v\n%s", runErr, output)
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) != len(hashes) {
				t.Fatalf("got %d checksum lines, want %d", len(lines), len(hashes))
			}
			for _, line := range lines {
				hash, name, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "  ")
				if want := hashes[name]; !ok || want == "" || hash != want {
					t.Fatalf("got checksum line %q, want valid unique asset and digest", line)
				}
				delete(hashes, name)
			}
		})
	}
}
