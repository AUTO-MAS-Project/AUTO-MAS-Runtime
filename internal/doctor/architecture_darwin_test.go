package doctor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestDarwinDoctor_ReportsToolArchitectureMismatch(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	uvPath, err := layout.UVExecutable(uv.FixedVersion)
	if err != nil {
		t.Fatal(err)
	}
	otherArch := "arm64"
	if runtime.GOARCH == "arm64" {
		otherArch = "amd64"
	}
	python := filepath.Join(layout.PythonDir(), "cpython-3.12.13-macos-aarch64-none", "bin", "python3.12")
	buildDoctorUVFixture(t, python, otherArch)
	writeFile(t, layout.VenvConfigFile(), nil)
	if err := os.MkdirAll(filepath.Dir(layout.VenvPythonExecutable()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(python, layout.VenvPythonExecutable()); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "uv-fixture.json")
	writeJSONFile(t, configPath, map[string]any{"rules": []map[string]any{
		{"argumentsPrefix": []string{"--version"}, "stdout": []string{"uv " + uv.FixedVersion}},
		{"argumentsPrefix": []string{"--no-cache", "python", "find"}, "stdout": []string{python}},
	}})
	record := filepath.Join(root, "uv-invocations.ndjson")
	t.Setenv("FAKE_UV_CONFIG", configPath)
	t.Setenv("FAKE_UV_RECORD", record)
	service := mustNewService(t, layout, ProductionProbesForLayout(layout))
	t.Run("foreign_uv", func(t *testing.T) {
		buildDoctorUVFixture(t, uvPath, otherArch)
		for _, check := range []Check{service.checkUV(t.Context()), service.checkPython(t.Context())} {
			if check.Status != StatusError || check.Details["error"] != "architecture-mismatch" {
				t.Errorf("%s = %+v, want architecture-mismatch error", check.ID, check)
			}
		}
		if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("wrong uv invocation record stat = %v, want not found", err)
		}
	})
	t.Run("native_uv_foreign_python", func(t *testing.T) {
		buildDoctorUVFixture(t, uvPath, runtime.GOARCH)
		if check := service.checkUV(t.Context()); check.Status != StatusOK {
			t.Errorf("native uv = %+v, want ok", check)
		}
		for _, check := range []Check{service.checkPython(t.Context()), service.checkVenv(t.Context())} {
			if check.Status != StatusError || check.Details["error"] != "architecture-mismatch" {
				t.Errorf("%s = %+v, want architecture-mismatch error", check.ID, check)
			}
		}
	})
}

func buildDoctorUVFixture(t *testing.T, path, architecture string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", path, "../../testdata/fakeuv")
	build.Env = append(os.Environ(), "GOOS=darwin", "GOARCH="+architecture, "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s uv fixture: %v\n%s", architecture, err, output)
	}
}
