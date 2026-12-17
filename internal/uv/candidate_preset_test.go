package uv_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestSolveBeforeStagingRequiresSourceForPrepare(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	const id = "01K9T7S000A1B2C3D4E5F6G7H8"
	const index = "https://mirror-b.example/simple"
	input := uv.SolverInput{
		SchemaVersion: 1, OperationID: id, StagedSourceDir: "runtime/candidates/" + id + "/repo",
		Target:           uv.SolverTarget{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1", PythonVersion: "3.12.13", Platform: "win32-x64", TargetSourceCommit: strings.Repeat("a", 40)},
		Baseline:         uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
		HostDependencies: []string{"pydantic>=2.0"}, Requirements: []string{"auto-mas-maa-adapter==0.1.4"}, SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
		Sources: []uv.SolverSource{{Key: "mirror-b", SimpleURL: index}},
	}
	writeTestSolverInput(t, layout, input)
	// 即使安装凭据、随包输入和原生锁都完整匹配，也要执行本轮求解。
	dir := filepath.Join(root, "resources", "preset")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	save := func(name string, body []byte) string {
		if err := os.WriteFile(filepath.Join(root, name), body, 0600); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(body))
	}
	encode := func(value any) []byte {
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sums := map[string]string{}
	for file, body := range map[string][]byte{"solver-input.json": encode(input), "native.uv.lock": []byte(testCandidateLock(index, strings.Repeat("d", 64), "5.10.0b1", "0.1.4"))} {
		name := "resources/preset/" + file
		sums[name] = save(name, body)
	}
	hash := save("resources/preset/release.json", encode(map[string]any{"sourceCommit": input.Target.TargetSourceCommit, "sha256": sums, "uvVersion": uv.FixedVersion}))
	save(".auto-mas-version", []byte(input.Target.AppVersion+"\n"+hash))
	t.Run("clean install checks managed Python before invoking lock", func(t *testing.T) {
		env, err := uv.NewProductionEnvironment(layout)
		if err != nil {
			t.Fatal(err)
		}
		policy, err := mirror.NewPolicy(mirror.PolicySpec{Offline: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = env.SolveCandidate(t.Context(), uv.CandidateSolveRequest{OperationID: id, MirrorPolicy: policy})
		var failure *uv.Error
		if !errors.As(err, &failure) || failure.Stage() != protocol.StageCandidateSolve || failure.Details()["operationId"] != id || failure.Details()["pythonStage"] != string(protocol.StagePythonCheck) {
			t.Fatalf("missing interpreter evidence: %#v", err)
		}
	})
	called := false
	runner := stubCandidateRunner{run: func(_ context.Context, argv []string, opts uv.RunOptions) (uv.UVResult, error) {
		called = true
		version, err := os.ReadFile(filepath.Join(opts.ProjectDir, ".python-version"))
		if err != nil || strings.TrimSpace(string(version)) != input.Target.PythonVersion || !slices.Contains(argv, "--no-python-downloads") || slices.Contains(argv, "--refresh") {
			t.Fatalf("unmanaged lock: %s %v %v", version, argv, err)
		}
		raw := testCandidateLock(index, strings.Repeat("d", 64), "5.10.0b1", "0.1.4")
		return uv.UVResult{ExitCode: 0}, os.WriteFile(filepath.Join(opts.ProjectDir, "uv.lock"), []byte(raw), 0600)
	}}
	service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := service.Solve(t.Context(), uv.CandidateSolveRequest{OperationID: id})
	if err != nil || !called || r.Outcome != "solved" {
		t.Fatal(r, err)
	}
	if _, err = os.Stat(filepath.Join(root, "runtime", "candidates", id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("materialized before confirmation: %v", err)
	}
	called = false
	_, err = service.Prepare(t.Context(), uv.CandidatePrepareRequest{OperationID: id})
	if err == nil || called {
		t.Fatalf("prepared without verified source: %v", err)
	}
}
