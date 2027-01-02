package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCIWorkflow_MacOSRequiresNativeRunner(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, step, found := strings.Cut(string(data), "- name: Verify native architecture\n")
	if !found {
		t.Fatal("missing CI architecture check")
	}
	step, _, _ = strings.Cut(step, "\n      - name:")
	for _, gate := range []string{
		"EXPECTED_OS_MAJOR: ${{ matrix.os_major }}",
		"test \"$(go env GOARCH)\" = \"$EXPECTED_ARCH\"",
		"if [[ \"$EXPECTED_OS\" == darwin ]]; then\n            bash scripts/check-macos-runner.sh \"$EXPECTED_ARCH\" \"$EXPECTED_OS_MAJOR\"",
	} {
		if !strings.Contains(step, gate) {
			t.Errorf("missing CI architecture check %q", gate)
		}
	}
}

func TestReleaseAssets_MacOSPackagingRequiresNativeRunner(t *testing.T) {
	_, packaging, ok := strings.Cut(releaseWorkflowSource(t), "\n  package-posix:\n")
	if !ok {
		t.Fatal("missing POSIX packaging job")
	}
	packaging, _, _ = strings.Cut(packaging, "\n  smoke-posix:\n")
	for _, entry := range []string{
		"runner: macos-15-intel\n            os: darwin\n            arch: amd64\n            os_major: '15'",
		"runner: macos-15\n            os: darwin\n            arch: arm64\n            os_major: '15'",
		"EXPECTED_OS_MAJOR: ${{ matrix.os_major }}",
	} {
		if !strings.Contains(packaging, entry+"\n") {
			t.Errorf("missing packaging configuration %q", entry)
		}
	}
	nativeCheck := strings.Index(packaging, `bash scripts/check-macos-runner.sh "$EXPECTED_ARCH" "$EXPECTED_OS_MAJOR"`)
	verify := strings.Index(packaging, "bash scripts/verify-posix.sh")
	if nativeCheck < 0 || verify <= nativeCheck {
		t.Error("macOS packaging must verify the native runner before POSIX tests and build")
	}
}

func TestReleaseWorkflow_CompleteMatrix(t *testing.T) {
	source := releaseWorkflowSource(t)
	for _, runner := range []string{"ubuntu-24.04", "ubuntu-24.04-arm", "macos-15-intel", "macos-15"} {
		if !strings.Contains(source, "runner: "+runner+"\n") {
			t.Errorf("missing native runner %s", runner)
		}
	}
	for _, gate := range []string{"needs: [package, package-linux, package-posix]", "scripts/assemble-runtime-release.ps1", "merge-multiple: true", "go run ./scripts/release-smoke", "      - smoke-posix"} {
		if !strings.Contains(source, gate) {
			t.Errorf("missing release gate %s", gate)
		}
	}
	if count := strings.Count(source, "bash scripts/verify-macos-binary.sh"); count != 3 {
		t.Errorf("Mach-O verification steps = %d, want package, GitHub and CNB gates", count)
	}
	for _, directory := range []string{"dist", "downloaded", "cnb"} {
		gate := `go run ./scripts/release-smoke "$PWD/` + directory + `/$name" "$RELEASE_TAG" "$SOURCE_COMMIT" "$BUILD_DATE"`
		if !strings.Contains(source, gate) {
			t.Errorf("missing version and source-commit smoke for %s", directory)
		}
	}
	packaged := strings.Index(source, `go run ./scripts/release-smoke "$PWD/dist/$name" "$RELEASE_TAG" "$SOURCE_COMMIT" "$BUILD_DATE"`)
	handoff := strings.Index(source, `> "dist/darwin-hashes/$name.sha256"`)
	upload := strings.Index(source, "dist/darwin-hashes/*.sha256")
	if packaged < 0 || handoff <= packaged || upload <= handoff {
		t.Error("macOS build digest must be recorded after smoke and uploaded with the binary")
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
		"needs: [published, publish-cnb]", "runner: macos-15-intel", "runner: macos-15",
		"cmp github/SHA256SUMS.txt cnb/SHA256SUMS.txt",
		"shasum -a 256 -c selected.sha256", "go run ./scripts/release-smoke",
	} {
		if !strings.Contains(job, required) {
			t.Errorf("CNB macOS smoke job missing %q", required)
		}
	}
}

func TestReleaseAssets_MacOSDownloadRunners(t *testing.T) {
	workflow := releaseWorkflowSource(t)
	_, github, ok := strings.Cut(workflow, "\n  smoke-posix:\n")
	if !ok {
		t.Fatal("missing GitHub POSIX smoke job")
	}
	github, cnb, ok := strings.Cut(github, "\n  smoke-cnb-macos:\n")
	if !ok {
		t.Fatal("missing CNB macOS smoke job")
	}
	for _, job := range []struct {
		name    string
		source  string
		osField string
	}{
		{name: "GitHub", source: github, osField: "            os: darwin\n"},
		{name: "CNB", source: cnb},
	} {
		t.Run(job.name, func(t *testing.T) {
			for _, target := range []struct{ runner, arch, major string }{
				{runner: "macos-15-intel", arch: "amd64", major: "15"},
				{runner: "macos-15", arch: "arm64", major: "15"},
				{runner: "macos-26", arch: "arm64", major: "26"},
			} {
				entry := "          - runner: " + target.runner + "\n" + job.osField +
					"            arch: " + target.arch + "\n            os_major: '" + target.major + "'"
				if !strings.Contains(job.source, entry+"\n") {
					t.Errorf("missing runner %s with arch %s and macOS %s", target.runner, target.arch, target.major)
				}
			}
			for _, gate := range []string{
				"EXPECTED_MACOS_MAJOR: ${{ matrix.os_major }}",
				`bash scripts/check-macos-runner.sh "$TARGET_ARCH" "$EXPECTED_MACOS_MAJOR"`,
			} {
				if !strings.Contains(job.source, gate) {
					t.Errorf("missing macOS runner check %q", gate)
				}
			}
		})
	}
}
