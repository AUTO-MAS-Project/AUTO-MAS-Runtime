package uv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

func TestPresetLockRequiresExactCleanInstall(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	s := &CandidateService{layout: layout}
	var input SolverInput
	input.StagedSourceDir = "runtime/candidates/id/repo"
	input.Target.AppVersion = "v1.2.3"
	input.Target.TargetSourceCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	input.Sources = []SolverSource{{Key: "pypi", SimpleURL: "https://pypi.org/simple"}}
	input.Requirements = []string{"plugin==1"}
	dir := filepath.Join(root, "resources", "preset")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	save := func(path string, b []byte) string {
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return sha256Hex(b)
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	sums := map[string]string{"resources/preset/solver-input.json": save(filepath.Join(dir, "solver-input.json"), body), "resources/preset/native.uv.lock": save(filepath.Join(dir, "native.uv.lock"), []byte("native"))}
	release, err := json.Marshal(map[string]any{"sourceCommit": input.Target.TargetSourceCommit, "sha256": sums, "uvVersion": FixedVersion})
	if err != nil {
		t.Fatal(err)
	}
	hash := save(filepath.Join(dir, "release.json"), release)
	save(filepath.Join(root, ".auto-mas-version"), []byte("1.2.3\n"+hash))
	if b, _ := s.presetLock(input, input.Sources); string(b) != "native" {
		t.Fatal("expected exact preset")
	}
	input.ExcludedVersions = map[string][]string{"plugin": {"1"}}
	if b, _ := s.presetLock(input, input.Sources); b != nil {
		t.Fatal("accepted revoked preset")
	}
	input.ExcludedVersions = nil
	input.Requirements = []string{"plugin==2"}
	if b, _ := s.presetLock(input, input.Sources); b != nil {
		t.Fatal("accepted stale preset")
	}
}
