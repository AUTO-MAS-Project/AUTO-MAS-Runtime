//go:build linux && integration

package backend

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestIntegration_LinuxPackageLayouts(t *testing.T) {
	source := os.Getenv("AUTO_MAS_LINUX_BACKEND_SOURCE")
	if source == "" {
		t.Fatal("set AUTO_MAS_LINUX_BACKEND_SOURCE to an authoritative AUTO-MAS checkout")
	}
	t.Setenv("AUTO_MAS_TELEMETRY", "disabled")
	root := t.TempDir()
	binary := buildPOSIXFixture(t, root, "runtime", "../../cmd/auto-mas-runtime")
	lite := newLinuxIntegrationLayout(t, t.TempDir())
	version := exportLinuxBackend(t, source, lite)
	full := newLinuxIntegrationLayout(t, t.TempDir())
	mismatch := newLinuxIntegrationLayout(t, t.TempDir())
	copyLinuxPackageTree(t, lite.RepoDir(), full.RepoDir())
	copyLinuxPackageTree(t, lite.RepoDir(), mismatch.RepoDir())
	liteUV := packageLayoutUV(t, lite)
	spec, err := uv.ReadPythonSpec(t.Context(), lite, lite.RepoDir())
	if err != nil {
		t.Fatal(err)
	}
	pythonVersion := spec.Version.String()

	if !t.Run("lite", func(t *testing.T) {
		requireMissingTool(t, liteUV)
		requireMissingTool(t, lite.PythonDir())
		verifyLinuxPackageStartup(t, binary, lite, version, pythonVersion)
	}) {
		t.FailNow()
	}

	t.Run("full-preinstalled", func(t *testing.T) {
		layout := full
		executable := packageLayoutUV(t, layout)
		copyLinuxIntegrationFile(t, liteUV, executable, 0700)
		copyLinuxPackageTree(t, lite.PythonDir(), layout.PythonDir())
		python := findPackagePython(t, layout, executable, pythonVersion)
		oldUV, oldPython := recordPackageTool(t, executable), recordPackageTool(t, python)
		verifyLinuxPackageStartup(t, binary, layout, version, pythonVersion)
		requirePackageIdentity(t, oldUV, executable, true)
		requirePackageIdentity(t, oldPython, findPackagePython(t, layout, executable, pythonVersion), true)
	})

	t.Run("full-version-mismatch", func(t *testing.T) {
		layout := mismatch
		executable := packageLayoutUV(t, layout)
		// 用真实 uv 安装另一个 Python 版本，再放置会报告错误版本的 uv 测试替身。
		wrongPython := "3.12.12"
		if wrongPython == pythonVersion {
			wrongPython = "3.12.11"
		}
		runner := packageLayoutRunner(t, layout, liteUV)
		result, err := runner.Run(t.Context(), []string{"python", "install", wrongPython, "--managed-python", "--no-bin", "--no-registry"}, uv.RunOptions{Stage: protocol.StagePythonInstall})
		if err != nil || result.ExitCode != 0 {
			t.Fatalf("seed Python %s: exit=%d err=%v stderr=%s", wrongPython, result.ExitCode, err, result.Stderr)
		}
		oldPython := findPackagePython(t, layout, liteUV, wrongPython)
		missing, err := runner.Run(t.Context(), []string{"python", "find", pythonVersion, "--managed-python", "--no-python-downloads"}, uv.RunOptions{Stage: protocol.StagePythonCheck})
		if missing.ExitCode != 2 || err == nil {
			t.Fatalf("find target Python before bootstrap: exit=%d err=%v, want no installed match", missing.ExitCode, err)
		}
		if err := os.MkdirAll(filepath.Dir(executable), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf 'uv 0.0.0\\n'\n"), 0700); err != nil {
			t.Fatal(err)
		}
		oldUV := recordPackageTool(t, executable)
		verifyLinuxPackageStartup(t, binary, layout, version, pythonVersion)
		requirePackageIdentity(t, oldUV, executable, false)
		if got := findPackagePython(t, layout, executable, pythonVersion); got == oldPython {
			t.Fatalf("Python path = %s, want exact project version %s", got, pythonVersion)
		}
	})
}

func copyLinuxPackageTree(t *testing.T, source, dest string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "cp", "-a", "--", source, dest)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("copy %s to %s: %v\n%s", source, dest, err, output)
	}
}

func verifyLinuxPackageStartup(t *testing.T, binary string, layout *config.Layout, version, pythonVersion string) {
	t.Helper()
	app := layout.AppRoot()
	result := integrationLinuxCommand(t, binary, app, "bootstrap", "--version", version, "--if-needed")
	requireLinuxBootstrapReady(t, result)
	details, _ := result["details"].(map[string]any)
	executable := packageLayoutUV(t, layout)
	runner := packageLayoutRunner(t, layout, executable)
	if err := runner.CheckVersion(t.Context(), uv.FixedVersion, protocol.StageUVVerify, nil); err != nil {
		t.Fatal(err)
	}
	python := findPackagePython(t, layout, executable, pythonVersion)
	versionCheck, err := runner.Run(t.Context(), []string{"run", "--no-project", "--no-python-downloads", "--python", python, "python", "-I", "-S", "-c",
		"import sys; print('.'.join(map(str, sys.version_info[:3])))"}, uv.RunOptions{Stage: protocol.StagePythonCheck})
	if actual := strings.TrimSpace(versionCheck.Stdout); err != nil || actual != pythonVersion {
		t.Fatalf("managed Python reported %q, want %s (error: %v)", actual, pythonVersion, err)
	}
	commit, _ := details["commit"].(string)
	if commit == "" {
		t.Fatalf("bootstrap result = %+v, want active commit", result)
	}
	requireLinuxDependencies(t, integrationLinuxCommand(t, binary, app, "dependencies", "check"), version, commit)
	integrationLinuxSupervise(t, binary, app)
}

func packageLayoutUV(t *testing.T, layout *config.Layout) string {
	t.Helper()
	executable, err := layout.UVExecutable(uv.FixedVersion)
	if err != nil {
		t.Fatal(err)
	}
	return executable
}

func packageLayoutRunner(t *testing.T, layout *config.Layout, executable string) *uv.UVRunner {
	t.Helper()
	runner, err := uv.NewRunner(uv.RunnerConfig{
		Executable: executable, ProjectDir: layout.RepoDir(), PythonInstallDir: layout.PythonDir(),
		ProjectEnvDir: layout.VenvDir(), CacheDir: layout.UVCacheDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func findPackagePython(t *testing.T, layout *config.Layout, executable, version string) string {
	t.Helper()
	runner := packageLayoutRunner(t, layout, executable)
	result, err := runner.Run(t.Context(), []string{"python", "find", version, "--managed-python", "--no-python-downloads"}, uv.RunOptions{Stage: protocol.StagePythonCheck})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("find Python %s: exit=%d err=%v stderr=%s", version, result.ExitCode, err, result.Stderr)
	}
	path, err := filepath.EvalSymlinks(strings.TrimSpace(result.Stdout))
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(layout.PythonDir(), path)
	if err != nil || !filepath.IsLocal(relative) {
		t.Fatalf("Python path = %q, want executable beneath %s", path, layout.PythonDir())
	}
	return path
}

func requireMissingTool(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s = %v, want missing tool", path, err)
	}
}

func recordPackageTool(t *testing.T, path string) os.FileInfo {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func requirePackageIdentity(t *testing.T, before os.FileInfo, path string, reuse bool) {
	t.Helper()
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	reused := os.SameFile(before, after)
	unchanged := before.ModTime().Equal(after.ModTime()) && before.Size() == after.Size()
	if reused != reuse || reuse && !unchanged {
		t.Fatalf("tool %s retained inode=%v and contents metadata=%v, want reused=%v", path, reused, unchanged, reuse)
	}
}
