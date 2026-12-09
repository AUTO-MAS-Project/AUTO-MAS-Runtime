//go:build integration

package uv

import (
	"debug/macho"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// TestIntegration_OfficialUVArtifact 验证显式提供的官方 uv 制品可被真实解压和执行。
func TestIntegration_OfficialUVArtifact(t *testing.T) {
	artifact, err := CurrentArtifact()
	if err != nil {
		t.Fatal(err)
	}
	archivePath := os.Getenv("AUTO_MAS_UV_INTEGRATION_ARCHIVE")
	if archivePath == "" {
		archivePath = os.Getenv("AUTO_MAS_UV_INTEGRATION_ZIP")
	}
	if archivePath == "" {
		t.Skip("official uv integration archive is not set")
	}
	if err := verifySHA256(t.Context(), archivePath, artifact.SHA256); err != nil {
		t.Fatalf("verifySHA256() error = %v", err)
	}
	stagingDir := t.TempDir()
	var extractor ArchiveExtractor = zipExtractor{}
	if runtime.GOOS != "windows" {
		extractor = tarExtractor{}
	}
	if err := extractor.Extract(t.Context(), archivePath, stagingDir); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != config.UVExecutableName() {
		t.Fatalf("staging entries = %v, want only %s", entries, config.UVExecutableName())
	}
	executable := filepath.Join(stagingDir, config.UVExecutableName())
	if runtime.GOOS == "darwin" {
		assertOfficialUVMachO(t, executable)
	}
	root := t.TempDir()
	runner, err := NewRunner(RunnerConfig{
		Executable:       executable,
		ProjectDir:       root,
		PythonInstallDir: filepath.Join(root, "python"),
		ProjectEnvDir:    filepath.Join(root, "venv"),
		CacheDir:         filepath.Join(root, "cache"),
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	if err := runner.CheckVersion(t.Context(), FixedVersion, protocol.StageUVVerify, nil); err != nil {
		t.Fatalf("CheckVersion() error = %v", err)
	}
}

func assertOfficialUVMachO(t *testing.T, executable string) {
	t.Helper()
	file, err := macho.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	expected := macho.CpuArm64
	if runtime.GOARCH == "amd64" {
		expected = macho.CpuAmd64
	}
	if file.Cpu != expected || file.Type != macho.TypeExec {
		t.Fatalf("Mach-O cpu/type = %v/%v, want %v/%v", file.Cpu, file.Type, expected, macho.TypeExec)
	}
}
