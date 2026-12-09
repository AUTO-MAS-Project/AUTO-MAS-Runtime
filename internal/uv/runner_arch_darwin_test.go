package uv

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func TestDarwinUVRunner_RejectsOtherArchitectureBeforeVersion(t *testing.T) {
	root := t.TempDir()
	otherArch := "amd64"
	if runtime.GOARCH == "amd64" {
		otherArch = "arm64"
	}
	t.Setenv("GOARCH", otherArch)
	t.Setenv("CGO_ENABLED", "0")
	executable := buildFakeUV(t, root)
	record := filepath.Join(root, "uv.ndjson")
	runner, err := NewRunner(RunnerConfig{
		Executable: executable, ProjectDir: root, PythonInstallDir: filepath.Join(root, "python"),
		ProjectEnvDir: filepath.Join(root, "venv"), CacheDir: filepath.Join(root, "cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = runner.CheckVersionWithOptions(t.Context(), FixedVersion, RunOptions{
		Stage: protocol.StageUVVerify,
		Environment: map[string]string{
			"FAKE_UV_CONFIG": writeFakeUVConfig(t, root, map[string]any{"stdout": []string{"uv " + FixedVersion}}),
			"FAKE_UV_RECORD": record,
		},
	})
	var failure *Error
	if !errors.As(err, &failure) || failure.Code() != protocol.CodeUVVersionMismatch {
		t.Errorf("CheckVersionWithOptions() = %v, want %s", err, protocol.CodeUVVersionMismatch)
	}
	if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("version probe invocation file stat = %v, want not found", err)
	}
}
