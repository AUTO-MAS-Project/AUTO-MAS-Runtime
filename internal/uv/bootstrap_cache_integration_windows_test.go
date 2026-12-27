//go:build integration && windows && amd64

package uv

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

// TestIntegration_OfflineBootstrapCache 以显式提供的两份官方归档，在空白受管目录中禁网准备固定工具和 Python。
func TestIntegration_OfflineBootstrapCache(t *testing.T) {
	uvArchive := os.Getenv("AUTO_MAS_UV_INTEGRATION_ARCHIVE")
	pythonArchive := os.Getenv("AUTO_MAS_PYTHON_INTEGRATION_ARCHIVE")
	if uvArchive == "" || pythonArchive == "" {
		t.Skip("set both integration archives to exercise a cold offline install")
	}
	root := filepath.Join(t.TempDir(), "首装 测试#1")
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.RepoDir(), 0700); err != nil {
		t.Fatal(err)
	}
	writePythonProject(t, layout.RepoDir(), "3.12.13", "[project]\nname = \"auto-mas\"\nrequires-python = \">=3.12,<3.13\"\n")
	cache := layout.BootstrapCacheDir()
	for source, dest := range map[string]string{
		uvArchive:     filepath.Join(cache, "uv", WindowsX64Artifact),
		pythonArchive: filepath.Join(cache, "python", "20260807", "cpython-3.12.13+20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz"),
	} {
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			t.Fatal(err)
		}
		payload, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, payload, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cache, ".ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	environment, err := NewProductionEnvironment(layout)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := environment.EnsureUV(t.Context(), testOperationID, policy); err != nil {
		t.Fatal(err)
	}
	request := PythonRequest{ProjectDir: layout.RepoDir(), MirrorPolicy: policy}
	if _, err := environment.PreparePython(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	result, err := environment.CheckPython(t.Context(), request)
	if err != nil || result.Spec.Version.String() != "3.12.13" {
		t.Fatalf("cold offline install = %+v, error = %v", result, err)
	}
}
