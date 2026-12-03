package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseAssets_CompleteMatrix(t *testing.T) {
	source := releaseWorkflowSource(t)
	for _, runner := range []string{"ubuntu-24.04", "ubuntu-24.04-arm", "macos-15-intel", "macos-15"} {
		if !strings.Contains(source, "runner: "+runner+"\n") {
			t.Errorf("missing native runner %s", runner)
		}
	}
	for _, gate := range []string{"needs: [package, package-posix]", "scripts/assemble-runtime-release.ps1", "merge-multiple: true", "go run ./scripts/release-smoke", "      - smoke-posix"} {
		if !strings.Contains(source, gate) {
			t.Errorf("missing release gate %s", gate)
		}
	}
	if count := strings.Count(source, "bash scripts/verify-macos-binary.sh"); count != 3 {
		t.Errorf("Mach-O verification steps = %d, want package, GitHub and CNB gates", count)
	}
	for _, directory := range []string{"dist", "downloaded", "cnb"} {
		gate := `go run ./scripts/release-smoke "$PWD/` + directory + `/$name" "$RELEASE_TAG" "$SOURCE_COMMIT"`
		if !strings.Contains(source, gate) {
			t.Errorf("missing version and source-commit smoke for %s", directory)
		}
	}
	script, err := os.ReadFile(filepath.Join(repositoryRoot(t), "scripts", "assemble-runtime-release.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"$actual.Count -ne 5", "Compare-Object", "'linux','darwin'", "'amd64','arm64'", "SHA256SUMS.txt", "Get-FileHash"} {
		if !strings.Contains(string(script), gate) {
			t.Errorf("missing asset validation %s", gate)
		}
	}
}

func TestReleaseAssets_CNBNativeMacOSSmoke(t *testing.T) {
	_, job, found := strings.Cut(releaseWorkflowSource(t), "\n  smoke-cnb-macos:\n")
	if !found {
		t.Fatal("missing native CNB macOS smoke job")
	}
	for _, required := range []string{
		"needs: [package, publish-cnb]", "runner: macos-15-intel", "runner: macos-15",
		"cmp github/SHA256SUMS.txt cnb/SHA256SUMS.txt",
		"shasum -a 256 -c selected.sha256", "go run ./scripts/release-smoke",
	} {
		if !strings.Contains(job, required) {
			t.Errorf("CNB macOS smoke job missing %q", required)
		}
	}
}
