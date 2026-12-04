package release

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestReleaseAssets_CompleteMatrix(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Fatal(err)
		}
		t.Skip("requires PowerShell 7")
	}
	for _, scenario := range []string{"complete", "missing", "extra", "bad digest"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			names := []string{"runtime.exe", "auto-mas-runtime_v1.2.3_linux_amd64", "auto-mas-runtime_v1.2.3_linux_arm64"}
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range names {
				write(name, name)
			}
			write("SHA256SUMS.txt", fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(names[0])), names[0]))
			if scenario == "missing" {
				if err := os.Remove(filepath.Join(dir, names[2])); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "extra" {
				write("extra", "extra")
			}
			run := func(wantSuccess bool, extra ...string) {
				t.Helper()
				args := append([]string{"-NoProfile", "-NonInteractive", "-File", filepath.Join(repositoryRoot(t), "scripts", "release-assets.ps1"), "-Directory", dir, "-Tag", "v1.2.3", "-WindowsBinary", names[0]}, extra...)
				output, err := exec.Command(pwsh, args...).CombinedOutput()
				if (err == nil) != wantSuccess {
					t.Fatalf("got %v (%s), want success=%v", err, output, wantSuccess)
				}
			}
			complete := scenario != "missing" && scenario != "extra"
			run(complete, "-Write")
			if complete {
				if scenario == "bad digest" {
					write(names[2], "changed")
				}
				run(scenario == "complete")
			}
		})
	}
}
