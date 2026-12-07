//go:build linux && integration

package backend

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestIntegration_LinuxReleaseRoundTrip(t *testing.T) {
	type release struct {
		version string
		commit  string
	}
	readRelease := func(label string) release {
		version := os.Getenv("AUTO_MAS_LINUX_" + label + "_VERSION")
		commit := os.Getenv("AUTO_MAS_LINUX_" + label + "_SHA")
		if _, err := gitrepo.ParseTarget(version); err != nil || !plumbing.IsHash(commit) || plumbing.NewHash(commit).IsZero() {
			t.Fatalf("%s release requires a valid version and full nonzero SHA", label)
		}
		return release{version: version, commit: plumbing.NewHash(commit).String()}
	}
	base, upgrade := readRelease("BASE"), readRelease("UPGRADE")
	if base.version == upgrade.version || base.commit == upgrade.commit {
		t.Fatal("round trip requires two distinct release versions and commits")
	}
	t.Setenv("AUTO_MAS_TELEMETRY", "disabled")
	root := t.TempDir()
	layout := newLinuxIntegrationLayout(t, root)
	binary := buildPOSIXFixture(t, root, "runtime", "../../cmd/auto-mas-runtime")
	for _, step := range []struct {
		name    string
		release release
	}{
		{"first-install", base},
		{"upgrade", upgrade},
		{"downgrade", base},
	} {
		if !t.Run(step.name, func(t *testing.T) {
			t.Logf("version=%s expected SHA=%s runtime logs=%s", step.release.version, step.release.commit, layout.RuntimeLogDir())
			app := layout.AppRoot()
			result := integrationLinuxCommand(t, binary, app, "bootstrap", "--version", step.release.version, "--if-needed")
			requireLinuxBootstrapReady(t, result)
			repo, err := git.PlainOpen(layout.RepoDir())
			if err != nil {
				t.Fatal(err)
			}
			head, err := repo.Head()
			if err != nil {
				t.Fatal(err)
			}
			if got := head.Hash().String(); got != step.release.commit {
				t.Fatalf("active commit = %s, want %s", got, step.release.commit)
			}
			requireLinuxDependencies(t, integrationLinuxCommand(t, binary, app, "dependencies", "check"), step.release.version, step.release.commit)
			integrationLinuxSupervise(t, binary, app)
		}) {
			t.FailNow()
		}
	}
}

func newLinuxIntegrationLayout(t *testing.T, root string) *config.Layout {
	t.Helper()
	archive := os.Getenv("AUTO_MAS_UV_INTEGRATION_ARCHIVE")
	if archive == "" {
		t.Fatal("set AUTO_MAS_UV_INTEGRATION_ARCHIVE to the official uv archive")
	}
	app := filepath.Join(root, "app")
	if err := os.Mkdir(app, 0700); err != nil {
		t.Fatal(err)
	}
	layout, err := config.NewLayout(app, root)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := uv.ArtifactFor("linux", runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := layout.DownloadFile(artifact.Name)
	if err != nil {
		t.Fatal(err)
	}
	copyLinuxIntegrationFile(t, archive, cache, 0600)
	t.Cleanup(func() {
		if t.Failed() {
			logLinuxRuntimeTails(t, layout.RuntimeLogDir())
		}
	})
	t.Logf("temporary app root=%s runtime logs=%s", app, layout.RuntimeLogDir())
	return layout
}

func requireLinuxBootstrapReady(t *testing.T, result map[string]any) {
	t.Helper()
	if result["status"] != string(protocol.StateReadyToStart) {
		t.Fatalf("bootstrap result = %+v, want ready_to_start", result)
	}
	t.Logf("bootstrap result: %+v", result)
}

func requireLinuxDependencies(t *testing.T, result map[string]any, version, commit string) {
	t.Helper()
	details, _ := result["details"].(map[string]any)
	if details["version"] != version || details["commit"] != commit ||
		details["lockfileChecked"] != true || details["synchronized"] != true {
		t.Fatalf("dependencies result = %+v, want synchronized %s at %s", result, version, commit)
	}
	t.Logf("dependencies result: %+v", result)
}

func logLinuxRuntimeTails(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Logf("runtime diagnostics: %v", err)
		return
	}
	logged := 0
	for i := len(entries) - 1; i >= 0 && logged < 4; i-- {
		entry := entries[i]
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Logf("runtime diagnostics %s: %v", entry.Name(), err)
			continue
		}
		file, err := os.Open(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Logf("runtime diagnostics %s: %v", entry.Name(), err)
			continue
		}
		size := min(info.Size(), 8192)
		tail, readErr := io.ReadAll(io.NewSectionReader(file, info.Size()-size, size))
		if err := file.Close(); err != nil {
			t.Logf("close runtime diagnostics %s: %v", entry.Name(), err)
		}
		t.Logf("runtime diagnostics %s (read error: %v)\n%s", entry.Name(), readErr, tail)
		logged++
	}
}
