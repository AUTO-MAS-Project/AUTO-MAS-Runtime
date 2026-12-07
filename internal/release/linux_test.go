package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLinuxVerification_Matrix(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repositoryRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"windows-latest", "ubuntu-24.04, ubuntu-24.04-arm", "runs-on: ${{ matrix.runner }}", "bash scripts/verify-linux.sh"} {
		if !strings.Contains(string(source), required) {
			t.Errorf("missing matrix configuration %q", required)
		}
	}
}

func TestLinuxVerification_FailurePropagation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux verification tools")
	}
	dir := t.TempDir()
	for name, source := range map[string]string{
		"git": "#!/bin/sh\nif [ \"$1\" = rev-parse ]; then pwd; else exit 0; fi\n",
		"go":  "#!/bin/sh\ncase \"$1\" in vet) exit 42;; *) exit 99;; esac\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repositoryRoot(t), "scripts", "verify-linux.sh"))
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 42 {
		t.Fatalf("got %v (%s), want vet exit status 42", err, output)
	}
}
