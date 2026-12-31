package uv_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

type stubCandidateRunner struct {
	run func(ctx context.Context, args []string, options uv.RunOptions) (uv.UVResult, error)
}

func (r stubCandidateRunner) Run(ctx context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
	return r.run(ctx, args, options)
}

type stubCandidateRemover struct {
	calls []filesystem.DeleteRequest
}

func (r *stubCandidateRemover) RemoveTree(_ context.Context, request filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
	r.calls = append(r.calls, request)
	if _, err := os.Stat(request.Target); errors.Is(err, os.ErrNotExist) {
		return filesystem.DeleteResult{Removed: false, AuditCompleted: true}, nil
	}
	if err := os.RemoveAll(request.Target); err != nil {
		return filesystem.DeleteResult{Partial: true}, err
	}
	return filesystem.DeleteResult{Removed: true, AuditCompleted: true}, nil
}

func testCandidateLock(registryURL, wheelSHA256, coreVersion, pluginVersion string) string {
	return fmt.Sprintf(`version = 1
revision = 3
requires-python = "==3.12.*"

[[package]]
name = "auto-mas"
version = %q
source = { virtual = "." }
dependencies = [
    { name = "auto-mas-core" },
    { name = "auto-mas-maa-adapter" },
]

[[package]]
name = "auto-mas-core"
version = %q
source = { directory = "core" }

[[package]]
name = "auto-mas-maa-adapter"
version = %q
source = { registry = %q }
dependencies = [
    { name = "auto-mas-core" },
]
wheels = [
    { url = "https://files.pythonhosted.org/packages/72/f0/auto_mas_maa_adapter-%s-py3-none-any.whl", hash = "sha256:%s", size = 348043 },
]
`, coreVersion, coreVersion, pluginVersion, registryURL, pluginVersion, wheelSHA256)
}

func writeTestSolverInput(t *testing.T, layout *config.Layout, input uv.SolverInput) string {
	t.Helper()
	path, err := layout.OperationSolverInputFile(input.OperationID)
	if err != nil {
		t.Fatalf("OperationSolverInputFile: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir solver input dir: %v", err)
	}
	data, err := json.MarshalIndent(input, "", "  ")
	if err != nil {
		t.Fatalf("marshal solver input: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write solver input: %v", err)
	}
	return path
}

// createStagedGitRepo 构造暂存源码仓库，根项目版本与 Core SDK 版本独立。
func createStagedGitRepo(t *testing.T, dir, rootVersion, coreSDKVersion string, dynamicSDK bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir staged repo: %v", err)
	}
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	sdkProject := "[project]\nname = \"auto-mas-core\"\n"
	files := map[string]string{
		"pyproject.toml": fmt.Sprintf("[project]\nname = \"auto-mas\"\nversion = %q\nrequires-python = \"==3.12.*\"\n", rootVersion),
		"plugins/auto_mas_core/src/auto_mas_core/__init__.py": "# Core SDK\n",
	}
	if dynamicSDK {
		sdkProject += "dynamic = [\"version\"]\n[tool.setuptools.dynamic]\nversion = {attr = \"auto_mas_core._version.__version__\"}\n"
		files["plugins/auto_mas_core/src/auto_mas_core/_version.py"] = fmt.Sprintf("__version__ = %q\n", coreSDKVersion)
	} else {
		sdkProject += fmt.Sprintf("version = %q\n", coreSDKVersion)
	}
	files["plugins/auto_mas_core/pyproject.toml"] = sdkProject
	for name, value := range files {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := worktree.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	commit, err := worktree.Commit("staged hot-update", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test",
			Email: "test@example.com",
			When:  time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC),
		},
	})
	if err != nil {
		t.Fatalf("git commit: %v", err)
	}
	return commit.String()
}

func populateFakeCandidateVenvWithRequires(
	t *testing.T,
	venvDir string,
	pkgName string,
	pkgVersion string,
	requiresDist []string,
	modulePayload string,
) {
	t.Helper()
	if err := os.MkdirAll(venvDir, 0o700); err != nil {
		t.Fatalf("mkdir candidate venv: %v", err)
	}
	if err := os.WriteFile(filepath.Join(venvDir, "pyvenv.cfg"), []byte("home = /managed/python\n"), 0o600); err != nil {
		t.Fatalf("write pyvenv.cfg: %v", err)
	}
	pythonExe := config.PythonExecutableInVenv(venvDir)
	if err := os.MkdirAll(filepath.Dir(pythonExe), 0o700); err != nil {
		t.Fatalf("mkdir python bin dir: %v", err)
	}
	if err := os.WriteFile(pythonExe, []byte("fake-python"), 0o700); err != nil {
		t.Fatalf("write fake python: %v", err)
	}

	sitePackages := filepath.Join(venvDir, "Lib", "site-packages")
	if runtime.GOOS != "windows" {
		sitePackages = filepath.Join(venvDir, "lib", "python3.12", "site-packages")
	}
	distName := strings.ReplaceAll(pkgName, "-", "_")
	distInfoDir := filepath.Join(sitePackages, fmt.Sprintf("%s-%s.dist-info", distName, pkgVersion))
	pkgDir := filepath.Join(sitePackages, distName)
	if err := os.MkdirAll(distInfoDir, 0o700); err != nil {
		t.Fatalf("mkdir dist-info: %v", err)
	}
	if err := os.MkdirAll(pkgDir, 0o700); err != nil {
		t.Fatalf("mkdir package dir: %v", err)
	}

	initBytes := []byte(modulePayload)
	var meta strings.Builder
	fmt.Fprintf(&meta, "Metadata-Version: 2.1\nName: %s\nVersion: %s\n", pkgName, pkgVersion)
	for _, req := range requiresDist {
		fmt.Fprintf(&meta, "Requires-Dist: %s\n", req)
	}
	meta.WriteByte('\n')
	metaBytes := []byte(meta.String())
	wheelBytes := []byte("Wheel-Version: 1.0\nGenerator: uv\nRoot-Is-Purelib: true\nTag: py3-none-any\n")

	if err := os.WriteFile(filepath.Join(pkgDir, "__init__.py"), initBytes, 0o600); err != nil {
		t.Fatalf("write __init__.py: %v", err)
	}
	if err := os.WriteFile(filepath.Join(distInfoDir, "METADATA"), metaBytes, 0o600); err != nil {
		t.Fatalf("write METADATA: %v", err)
	}
	if err := os.WriteFile(filepath.Join(distInfoDir, "WHEEL"), wheelBytes, 0o600); err != nil {
		t.Fatalf("write WHEEL: %v", err)
	}

	recordLine := func(rel string, data []byte) string {
		sum := sha256.Sum256(data)
		return fmt.Sprintf("%s,sha256=%s,%d", rel, base64.RawURLEncoding.EncodeToString(sum[:]), len(data))
	}
	distInfoRel := fmt.Sprintf("%s-%s.dist-info", distName, pkgVersion)
	records := []string{
		recordLine(distName+"/__init__.py", initBytes),
		recordLine(distInfoRel+"/METADATA", metaBytes),
		recordLine(distInfoRel+"/WHEEL", wheelBytes),
		distInfoRel + "/RECORD,,",
	}
	if err := os.WriteFile(filepath.Join(distInfoDir, "RECORD"), []byte(strings.Join(records, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write RECORD: %v", err)
	}
}

func TestCandidateService_SolveIsolatesSourcesAndRecordsEvidence(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	const opID = "01K9T7S000A1B2C3D4E5F6G7H8"
	const wheelSHA = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
	wantLock := testCandidateLock("https://mirror-b.example/simple", wheelSHA, "5.10.0b1", "0.1.4")

	input := uv.SolverInput{
		SchemaVersion: 1,
		OperationID:   opID,
		Target: uv.SolverTarget{
			AppVersion:    "v5.10.0-beta.1",
			SDKVersion:    "5.10.0b1",
			PythonVersion: "3.12.13",
			Platform:      "win32-x64",
		},
		Baseline:          uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
		ExcludedPackages:  []string{"removed-plugin"},
		HostDependencies:  []string{"pydantic>=2.0"},
		Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
		SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
		Sources: []uv.SolverSource{
			{Key: "mirror-a", SimpleURL: "https://mirror-a.example/simple"},
			{Key: "mirror-b", SimpleURL: "https://mirror-b.example/simple"},
		},
	}
	writeTestSolverInput(t, layout, input)

	var seenProjectDirs, seenCacheDirs []string
	callIndex := 0
	runner := stubCandidateRunner{
		run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
			command := strings.Join(args, " ")
			if !strings.Contains(command, "--prerelease-package auto-mas-maa-adapter=allow") ||
				strings.Contains(command, "--prerelease ") || strings.Contains(command, "pydantic=allow") {
				t.Errorf("pre-release policy must only cover managed plugins: %s", command)
			}
			callIndex++
			project, err := os.ReadFile(filepath.Join(options.ProjectDir, "pyproject.toml"))
			if err != nil || !strings.Contains(string(project), "removed-plugin<0,>=0") {
				t.Fatalf("missing exclusion constraint: %s (%v)", project, err)
			}
			seenProjectDirs = append(seenProjectDirs, options.ProjectDir)
			seenCacheDirs = append(seenCacheDirs, options.CacheDir)
			if callIndex == 1 {
				_ = os.WriteFile(filepath.Join(options.ProjectDir, "leftover-from-source-a.txt"), []byte("poison"), 0o600)
				_ = os.WriteFile(filepath.Join(options.CacheDir, "poison-cache.bin"), []byte("poison"), 0o600)
				return uv.UVResult{ExitCode: 1, Stderr: "error: Failed to fetch: HTTP status server error (502 Bad Gateway)"}, errors.New("uv failed")
			}
			if _, err := os.Stat(filepath.Join(options.ProjectDir, "leftover-from-source-a.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("source 2 saw leftover file from source 1")
			}
			if _, err := os.Stat(filepath.Join(options.CacheDir, "poison-cache.bin")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("source 2 cache saw leftover file from source 1")
			}
			if err := os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(wantLock), 0o600); err != nil {
				return uv.UVResult{ExitCode: 2}, err
			}
			return uv.UVResult{ExitCode: 0, Stdout: "Resolved 3 packages in 12ms\n"}, nil
		},
	}

	service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
	if err != nil {
		t.Fatalf("NewCandidateService: %v", err)
	}
	res, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID})
	if err != nil {
		t.Fatalf("Solve() got err %v, want nil", err)
	}
	if len(seenProjectDirs) != 2 || seenProjectDirs[0] == seenProjectDirs[1] || seenCacheDirs[0] == seenCacheDirs[1] {
		t.Fatalf("sources were not isolated: projects=%v caches=%v", seenProjectDirs, seenCacheDirs)
	}
	if filepath.IsAbs(res.LockPath) || filepath.IsAbs(res.EvidencePath) {
		t.Fatalf("Solve() returned absolute paths: lock=%q evidence=%q", res.LockPath, res.EvidencePath)
	}
	gotLockBytes, err := os.ReadFile(filepath.Join(layout.AppRoot(), filepath.FromSlash(res.LockPath)))
	if err != nil || string(gotLockBytes) != wantLock {
		t.Fatalf("native.uv.lock mismatch: err=%v", err)
	}
	sum := sha256.Sum256([]byte(wantLock))
	if res.LockSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("LockSHA256 = %s, want %s", res.LockSHA256, hex.EncodeToString(sum[:]))
	}
	evidenceBytes, err := os.ReadFile(filepath.Join(layout.AppRoot(), filepath.FromSlash(res.EvidencePath)))
	if err != nil {
		t.Fatalf("read evidence.json: %v", err)
	}
	var evidence uv.SolveEvidence
	if err := json.Unmarshal(evidenceBytes, &evidence); err != nil {
		t.Fatalf("unmarshal evidence.json: %v", err)
	}
	if evidence.Outcome != "solved" || evidence.SolverInputDigest != input.Digest() || evidence.LockSHA256 != res.LockSHA256 || len(evidence.SourceAttempts) != 2 {
		t.Fatalf("unexpected evidence: %+v", evidence)
	}
	if _, err := os.Stat(filepath.Join(layout.OperationsDir(), "active.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Runtime must not write active.json")
	}
}

func TestCandidateService_SolvePreservesArtifactPreference(t *testing.T) {
	for _, outcome := range []string{"solved", "conflict"} {
		t.Run(outcome, func(t *testing.T) {
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			const opID = "01K9T7N000A1B2C3D4E5F6G7H8"
			writeTestSolverInput(t, layout, uv.SolverInput{
				SchemaVersion: 1, OperationID: opID,
				Target:       uv.SolverTarget{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1", PythonVersion: "3.12.13", Platform: "win32-x64"},
				Baseline:     uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
				Requirements: []string{"auto-mas-maa-adapter==0.1.4"},
				Sources:      []uv.SolverSource{{Key: "pypi", SimpleURL: "https://pypi.org/simple"}},
			})
			h := mirror.PackageHistory{Layout: layout}
			h.Remember(t.Context(), "aliyun", "")
			runner := stubCandidateRunner{run: func(_ context.Context, _ []string, opts uv.RunOptions) (uv.UVResult, error) {
				if outcome == "conflict" {
					return uv.UVResult{ExitCode: 1, Stderr: "No solution found: plugin-b requires incompatible dependencies"}, errors.New("conflict")
				}
				lock := testCandidateLock("https://pypi.org/simple", strings.Repeat("a", 64), "5.10.0b1", "0.1.4")
				return uv.UVResult{}, os.WriteFile(filepath.Join(opts.ProjectDir, "uv.lock"), []byte(lock), 0600)
			}}
			service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.Solve(t.Context(), uv.CandidateSolveRequest{OperationID: opID})
			var uvErr *uv.Error
			if outcome == "solved" && (err != nil || got.SelectedSource != "pypi") ||
				outcome == "conflict" && (!errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeDependencyUnsolvable) {
				t.Fatalf("unexpected result: %+v, %v", got, err)
			}
			if key := h.Snapshot(t.Context()).LastSuccessfulSource; key != "aliyun" {
				t.Fatalf("%s replaced artifact preference with %q", outcome, key)
			}
		})
	}
}

func TestCandidateService_SolveSourceBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		layout, err := config.NewLayout(root, root)
		if err != nil {
			t.Fatal(err)
		}
		const opID = "01K9T7N000A1B2C3D4E5F6G7H8"
		writeTestSolverInput(t, layout, uv.SolverInput{
			SchemaVersion: 1, OperationID: opID,
			Target:       uv.SolverTarget{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1", PythonVersion: "3.12.13", Platform: "win32-x64"},
			Baseline:     uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
			Requirements: []string{"auto-mas-plugin-mumu>=0.1.0"},
		})
		policy, err := mirror.NewPolicy(mirror.PolicySpec{Preferred: map[mirror.Kind]string{}})
		if err != nil {
			t.Fatal(err)
		}
		history := mirror.PackageHistory{Layout: layout, Policy: policy}
		history.Remember(t.Context(), "aliyun", "")
		caches := map[string]bool{}
		runner := stubCandidateRunner{run: func(ctx context.Context, args []string, opts uv.RunOptions) (uv.UVResult, error) {
			command := strings.Join(args, " ")
			if strings.Count(command, "--default-index https://") != 1 || strings.Contains(command, "127.0.0.1") || caches[opts.CacheDir] {
				t.Fatalf("source not isolated: %s, cache %s", command, opts.CacheDir)
			}
			caches[opts.CacheDir] = true
			if len(caches) == 1 && !strings.Contains(command, "--default-index https://pypi.org/simple") {
				t.Errorf("first query did not use official metadata: %s", command)
			}
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 90*time.Second || opts.Environment["UV_HTTP_TIMEOUT"] != "30" {
				t.Fatalf("deadline=%v, env=%v", deadline, opts.Environment)
			}
			switch len(caches) {
			case 1:
				// 虚拟时间推进到单源上限，父请求继续查询剩余源。
				<-ctx.Done()
				return uv.UVResult{ExitCode: -1, Stderr: "partial query"}, ctx.Err()
			case 2:
				return uv.UVResult{ExitCode: 2, Stderr: "HTTP status client error (408 Request Timeout)"}, errors.New("timeout")
			case 3:
				return uv.UVResult{ExitCode: 2, Stderr: "error sending request: operation timed out"}, errors.New("read")
			case 4:
				return uv.UVResult{ExitCode: 2, Stderr: "connection refused"}, errors.New("connect")
			}
			return uv.UVResult{ExitCode: 1, Stderr: "No solution found: Because only plugin-a<=1.0 is available and you require plugin-a>=2.0"}, errors.New("missing version")
		}}
		service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.Solve(t.Context(), uv.CandidateSolveRequest{OperationID: opID, MirrorPolicy: policy})
		var uvErr *uv.Error
		if !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeUVMetadataReadFailed {
			t.Fatalf("Solve=%v", err)
		}
		path, _ := layout.OperationEvidenceFile(opID)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var ev uv.SolveEvidence
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Outcome != "query_incomplete" || len(ev.SourceAttempts) != 6 || len(caches) != 6 {
			t.Fatalf("evidence=%+v", ev)
		}
		first := ev.SourceAttempts[0]
		if first.Source != "pypi" || first.Status != "network_error" || !first.QueryIncomplete || first.DurationMS != 90_000 || first.Stderr != "partial query" {
			t.Fatalf("timeout evidence=%+v", first)
		}
		state := history.Snapshot(t.Context())
		for i, kind := range []string{"timeout", "timeout", "timeout", "connection", "", ""} {
			src := ev.SourceAttempts[i]
			if !src.QueryIncomplete || state.Sources[src.Source].LastFailureKind != kind {
				t.Errorf("attempt %d: %+v, health=%+v, want incomplete and cooldown %q", i, src, state.Sources[src.Source], kind)
			}
		}
		if ev.SourceAttempts[1].HTTPStatus != 408 || len(state.Sources) != 4 || state.LastSuccessfulSource != "aliyun" {
			t.Fatalf("unexpected state=%+v", state)
		}
	})
}

func TestCandidateService_SolveParentCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offline bool
	}{{"online", false}, {"offline", true}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			const id = "01K9T7N000A1B2C3D4E5F6G7H8"
			writeTestSolverInput(t, layout, uv.SolverInput{
				SchemaVersion: 1, OperationID: id,
				Target:       uv.SolverTarget{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1", PythonVersion: "3.12.13", Platform: "win32-x64"},
				Baseline:     uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
				Requirements: []string{"auto-mas-plugin-mumu>=0.1.0"},
			})
			policy, err := mirror.NewPolicy(mirror.PolicySpec{Offline: tc.offline})
			if err != nil {
				t.Fatal(err)
			}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			runner := stubCandidateRunner{run: func(ctx context.Context, args []string, opts uv.RunOptions) (uv.UVResult, error) {
				calls++
				if tc.offline && (opts.Environment["UV_OFFLINE"] != "1" || opts.Environment["UV_HTTP_TIMEOUT"] != "" || strings.Contains(strings.Join(args, " "), "--default-index")) {
					t.Fatalf("offline args=%v env=%v", args, opts.Environment)
				}
				cancel()
				return uv.UVResult{ExitCode: -1}, ctx.Err()
			}}
			service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.Solve(parent, uv.CandidateSolveRequest{OperationID: id, MirrorPolicy: policy})
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Fatalf("Solve=%v calls=%d", err, calls)
			}
			path, _ := layout.OperationEvidenceFile(id)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var ev uv.SolveEvidence
			if err := json.Unmarshal(data, &ev); err != nil {
				t.Fatal(err)
			}
			if ev.Outcome != "query_incomplete" || len(ev.SourceAttempts) != 1 || ev.SourceAttempts[0].Status != "cancelled" {
				t.Fatalf("evidence=%+v", ev)
			}
			if _, err := os.Stat(layout.PyPISourceFile()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cancellation affected history: %v", err)
			}
		})
	}
}

func TestCandidateService_SolveDistinguishesUnsolvableFromQueryIncomplete(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		responses      []uv.UVResult
		wantCode       protocol.Code
		wantOutcome    string
		wantIncomplete []bool
		wantHTTP       int
	}{
		{
			name: "HTTP denial takes precedence over missing package hint",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "No solution found because package was not found.\nhint: An index (https://example.invalid/simple) returned a 403 Forbidden error."},
				{ExitCode: 2, Stderr: "Caused by: HTTP status client error (403 Forbidden) for url (https://example.invalid/simple)"},
			},
			wantCode:       protocol.CodeUVMetadataReadFailed,
			wantOutcome:    "query_incomplete",
			wantIncomplete: []bool{true, true},
			wantHTTP:       403,
		},
		{
			name: "local tool error cannot be fixed by changing source",
			responses: []uv.UVResult{
				{ExitCode: 2, Stderr: "error: invalid CLI flag"},
			},
			wantCode:       protocol.CodeUVMetadataReadFailed,
			wantOutcome:    "query_incomplete",
			wantIncomplete: []bool{true},
		},
		{
			name: "first complete conflict stops rotation",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause auto-mas-plugin-mumu==0.1.3 is excluded"},
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause auto-mas-plugin-mumu==0.1.3 is excluded"},
			},
			wantCode:       protocol.CodeDependencyUnsolvable,
			wantOutcome:    "unsolvable",
			wantIncomplete: []bool{false},
		},
		{
			name: "unsatisfiable conflict mentioning async-timeout and tlslite stays unsolvable",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause async-timeout>=9.0 and tlslite==0.4.9 were not found, your project's requirements are unsatisfiable."},
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause async-timeout>=9.0 and tlslite==0.4.9 were not found, your project's requirements are unsatisfiable."},
			},
			wantCode:       protocol.CodeDependencyUnsolvable,
			wantOutcome:    "unsolvable",
			wantIncomplete: []bool{false, true},
		},
		{
			name: "stale single range cannot override a real conflict",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "No solution found: Because only plugin-a<=1.0 is available and you require plugin-a>=2.0"},
				{ExitCode: 1, Stderr: "No solution found: plugin-b requires incompatible dependencies"},
			},
			wantCode:       protocol.CodeDependencyUnsolvable,
			wantOutcome:    "unsolvable",
			wantIncomplete: []bool{true, false},
		},
		{
			name: "all versions refers to the visible index and a timeout cannot confirm conflict",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "No solution found when resolving dependencies:\nBecause all versions of mock-a\n depend on mock-b==2.0.0 and your project depends on mock-a, your requirements are unsatisfiable."},
				{ExitCode: 1, Stderr: "failed to connect"},
			},
			wantCode:       protocol.CodeUVMetadataReadFailed,
			wantOutcome:    "query_incomplete",
			wantIncomplete: []bool{true, true},
		},
		{
			name: "failed connection before a complete conflict",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: failed to connect"},
				{ExitCode: 1, Stderr: "No solution found when resolving dependencies: plugin-a requires plugin-b"},
			},
			wantCode:       protocol.CodeDependencyUnsolvable,
			wantOutcome:    "unsolvable",
			wantIncomplete: []bool{true, false},
		},
		{
			name: "exit-1 without deterministic unsatisfiable diagnostic stays query_incomplete",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: unexpected internal resolver failure"},
				{ExitCode: 2, Stderr: "error: invalid CLI flag"},
			},
			wantCode:       protocol.CodeUVMetadataReadFailed,
			wantOutcome:    "query_incomplete",
			wantIncomplete: []bool{true, true},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatalf("NewLayout: %v", err)
			}
			const opID = "01K9T7N000A1B2C3D4E5F6G7H8"
			input := uv.SolverInput{
				SchemaVersion: 1,
				OperationID:   opID,
				Target: uv.SolverTarget{
					AppVersion:    "v5.10.0-beta.1",
					SDKVersion:    "5.10.0b1",
					PythonVersion: "3.12.13",
					Platform:      "win32-x64",
				},
				Baseline:         uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
				Requirements:     []string{"auto-mas-plugin-mumu>=0.1.0"},
				ExcludedVersions: map[string][]string{"auto-mas-plugin-mumu": {"0.1.3"}},
				Sources: []uv.SolverSource{
					{Key: "mirror-1", SimpleURL: "https://m1.example/simple"},
					{Key: "mirror-2", SimpleURL: "https://m2.example/simple"},
				},
			}
			writeTestSolverInput(t, layout, input)

			idx := 0
			runner := stubCandidateRunner{
				run: func(_ context.Context, _ []string, _ uv.RunOptions) (uv.UVResult, error) {
					resp := tc.responses[idx]
					idx++
					return resp, errors.New("uv exited non-zero")
				},
			}
			service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
			if err != nil {
				t.Fatalf("NewCandidateService: %v", err)
			}
			_, err = service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID})
			var uvErr *uv.Error
			if !errors.As(err, &uvErr) || uvErr.Code() != tc.wantCode {
				t.Fatalf("Solve() err = %v, want code %s", err, tc.wantCode)
			}

			evidencePath, _ := layout.OperationEvidenceFile(opID)
			raw, readErr := os.ReadFile(evidencePath)
			if readErr != nil {
				t.Fatalf("read evidence.json: %v", readErr)
			}
			var evidence uv.SolveEvidence
			if err := json.Unmarshal(raw, &evidence); err != nil {
				t.Fatalf("unmarshal evidence: %v", err)
			}
			if evidence.Outcome != tc.wantOutcome {
				t.Fatalf("evidence.Outcome = %q, want %q", evidence.Outcome, tc.wantOutcome)
			}
			if len(evidence.SourceAttempts) != len(tc.wantIncomplete) {
				t.Fatalf("got %d attempts, want %d", len(evidence.SourceAttempts), len(tc.wantIncomplete))
			}
			for i, wantInc := range tc.wantIncomplete {
				if evidence.SourceAttempts[i].HTTPStatus != tc.wantHTTP {
					t.Errorf("attempt[%d].httpStatus = %d, want %d", i, evidence.SourceAttempts[i].HTTPStatus, tc.wantHTTP)
				}
				if evidence.SourceAttempts[i].QueryIncomplete != wantInc {
					t.Errorf("attempt[%d].QueryIncomplete = %v, want %v", i, evidence.SourceAttempts[i].QueryIncomplete, wantInc)
				}
			}
		})
	}
}

func TestCandidateService_VerifyDetectsDriftAndStagedVersionMismatch(t *testing.T) {
	t.Parallel()

	setupValidCandidate := func(t *testing.T, dynamicSDK bool) (*config.Layout, *uv.CandidateService, uv.SolverInput, string) {
		t.Helper()
		root := t.TempDir()
		layout, err := config.NewLayout(root, root)
		if err != nil {
			t.Fatalf("NewLayout: %v", err)
		}
		const opID = "01K9T7V000A1B2C3D4E5F6G7H8"
		const wheelSHA = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
		const sourceURL = "https://pypi.org/simple"

		stagedRepoDir, err := layout.CandidateRepoDir(opID)
		if err != nil {
			t.Fatalf("CandidateRepoDir: %v", err)
		}
		commitSHA := createStagedGitRepo(t, stagedRepoDir, "5.9.0", "5.10.0.dev3", dynamicSDK)

		lockText := testCandidateLock(sourceURL, wheelSHA, "5.10.0.dev3", "0.1.4")
		input := uv.SolverInput{
			SchemaVersion: 1,
			OperationID:   opID,
			Target: uv.SolverTarget{
				AppVersion:         "v5.10.0-beta.1",
				SDKVersion:         "5.10.0.dev3",
				PythonVersion:      "3.12.13",
				Platform:           "win32-x64",
				TargetSourceCommit: commitSHA,
			},
			Baseline: uv.SolverBaseline{
				AppVersion:             "v5.10.0-beta.1",
				SDKVersion:             "5.10.0.dev3",
				SourceCommit:           commitSHA,
				InstalledPluginsDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
			HostDependencies:  []string{"pydantic>=2.0"},
			Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
			SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
			StagedSourceDir:   "runtime/candidates/" + opID + "/repo",
			Sources:           []uv.SolverSource{{Key: "pypi", SimpleURL: sourceURL}},
		}
		writeTestSolverInput(t, layout, input)

		runner := stubCandidateRunner{
			run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
				switch args[0] {
				case "lock":
					if err := os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(lockText), 0o600); err != nil {
						return uv.UVResult{ExitCode: 2}, err
					}
					return uv.UVResult{ExitCode: 0}, nil
				case "sync":
					populateFakeCandidateVenvWithRequires(t, options.ProjectEnvDir, "auto-mas-maa-adapter", "0.1.4", []string{"auto-mas-core==5.10.0.dev3"}, "VERSION = '0.1.4'\n")
					return uv.UVResult{ExitCode: 0}, nil
				case "run":
					return uv.UVResult{ExitCode: 0}, nil
				default:
					return uv.UVResult{ExitCode: 2}, fmt.Errorf("unexpected uv args: %v", args)
				}
			},
		}
		service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
		if err != nil {
			t.Fatalf("NewCandidateService: %v", err)
		}
		if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID}); err != nil {
			t.Fatalf("Solve: %v", err)
		}
		prepared, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		verified, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, ExpectedDigest: prepared.CandidateDigest})
		if err != nil || !verified.Verified || verified.CandidateDigest != prepared.CandidateDigest {
			t.Fatalf("initial Verify() = (%+v, %v), want verified digest %s", verified, err, prepared.CandidateDigest)
		}
		return layout, service, input, stagedRepoDir
	}

	t.Run("missing managed Python bootstrap retains candidate identity", func(t *testing.T) {
		layout, _, input, _ := setupValidCandidate(t, false)
		// 原生锁完整，临时根没有受管 uv。确认先检查解释器，未进入依赖下载。
		env, err := uv.NewProductionEnvironment(layout)
		if err != nil {
			t.Fatal(err)
		}
		policy, err := mirror.NewPolicy(mirror.PolicySpec{Offline: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = env.PrepareCandidate(t.Context(), uv.CandidatePrepareRequest{OperationID: input.OperationID, MirrorPolicy: policy})
		var failure *uv.Error
		if !errors.As(err, &failure) {
			t.Fatalf("expected candidate error: %v", err)
		}
		if failure.Code() != protocol.CodeUVExecFailed || failure.Stage() != protocol.StageCandidatePrepare || failure.Details()["operationId"] != input.OperationID || failure.Details()["pythonStage"] != string(protocol.StagePythonCheck) {
			t.Fatalf("candidate error: %s, %s, %v", failure.Code(), failure.Stage(), failure.Details())
		}
	})

	t.Run("legacy SDK explicitly declares dynamic version", func(t *testing.T) {
		_, service, input, stagedDir := setupValidCandidate(t, true)
		// 版本相同也要拒绝与目标提交不符的动态版本文件。
		path := filepath.Join(stagedDir, "plugins", "auto_mas_core", "src", "auto_mas_core", "_version.py")
		if err := os.WriteFile(path, []byte("__version__ = \"5.10.0.dev3\"\n# changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := service.Verify(t.Context(), uv.CandidateVerifyRequest{OperationID: input.OperationID})
		var uvErr *uv.Error
		if !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
			t.Fatalf("Verify() after modified legacy metadata got %v, want %s", err, protocol.CodeCandidateVerifyFailed)
		}
	})

	mutations := []struct {
		name   string
		mutate func(t *testing.T, layout *config.Layout, input uv.SolverInput, stagedRepoDir string)
	}{
		{
			name: "same version replaced wheel hash in lock",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ string) {
				lockPath, _ := layout.OperationNativeLockFile(input.OperationID)
				newLock := testCandidateLock("https://pypi.org/simple", "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "5.10.0.dev3", "0.1.4")
				if err := os.WriteFile(lockPath, []byte(newLock), 0o600); err != nil {
					t.Fatalf("replace lock: %v", err)
				}
			},
		},
		{
			name: "switched mirror source requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ string) {
				input.Sources = []uv.SolverSource{{Key: "aliyun", SimpleURL: "https://mirrors.aliyun.com/pypi/simple"}}
				writeTestSolverInput(t, layout, input)
			},
		},
		{
			name: "changed staged source commit requires re-verification",
			mutate: func(t *testing.T, _ *config.Layout, _ uv.SolverInput, stagedRepoDir string) {
				repo, err := git.PlainOpen(stagedRepoDir)
				if err != nil {
					t.Fatalf("PlainOpen: %v", err)
				}
				wt, err := repo.Worktree()
				if err != nil {
					t.Fatalf("Worktree: %v", err)
				}
				if err := os.WriteFile(filepath.Join(stagedRepoDir, "extra.txt"), []byte("new commit"), 0o600); err != nil {
					t.Fatalf("write extra.txt: %v", err)
				}
				_, _ = wt.Add("extra.txt")
				if _, err := wt.Commit("second commit", &git.CommitOptions{
					Author: &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()},
				}); err != nil {
					t.Fatalf("second commit: %v", err)
				}
			},
		},
		{
			name: "static SDK version unchanged but project bytes modified",
			mutate: func(t *testing.T, _ *config.Layout, _ uv.SolverInput, stagedRepoDir string) {
				t.Helper()
				path := filepath.Join(stagedRepoDir, "plugins", "auto_mas_core", "pyproject.toml")
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(b, "\n# changed\n"...), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modified staged SDK pyproject rejected even when root pyproject matches",
			mutate: func(t *testing.T, _ *config.Layout, _ uv.SolverInput, stagedRepoDir string) {
				_ = os.WriteFile(filepath.Join(stagedRepoDir, "pyproject.toml"), []byte("[project]\nname = \"auto-mas\"\nversion = \"5.10.0.dev3\"\n"), 0o600)
				versionPath := filepath.Join(stagedRepoDir, "plugins", "auto_mas_core", "pyproject.toml")
				if err := os.WriteFile(versionPath, []byte("[project]\nversion = \"5.10.0.dev4\"\n"), 0o600); err != nil {
					t.Fatalf("rewrite SDK pyproject.toml: %v", err)
				}
			},
		},
		{
			name: "changed baseline requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ string) {
				input.Baseline.InstalledPluginsDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				writeTestSolverInput(t, layout, input)
			},
		},
		{
			name: "changed target platform requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ string) {
				input.Target.Platform = "linux-x64"
				writeTestSolverInput(t, layout, input)
			},
		},
		{
			name: "changed target sdk requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ string) {
				input.Target.SDKVersion = "5.10.0.dev4"
				writeTestSolverInput(t, layout, input)
			},
		},
	}

	for _, tc := range mutations {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			layout, service, input, stagedRepoDir := setupValidCandidate(t, false)
			tc.mutate(t, layout, input, stagedRepoDir)

			_, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: input.OperationID})
			var uvErr *uv.Error
			if !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
				t.Fatalf("Verify() after %s got err %v, want %s", tc.name, err, protocol.CodeCandidateVerifyFailed)
			}
		})
	}
}

// TestCandidateService_RequiresExactSDKAndPEP440 覆盖 PEP 508 括号写法、环境 marker、extra 拒绝、
// 真实解释器 platform_release 探针、PEP 440 零补齐精确匹配与通配/有序排除约束。
func TestCandidateService_RequiresExactSDKAndPEP440(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		targetSDK    string
		requiresDist []string
		allowRanges  bool
		probeStdout  string
		wantOK       bool
	}{
		{name: "exact match", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.0b1"}, wantOK: true},
		{name: "pep440 zero-padded release match", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10b1"}, wantOK: true},
		{name: "pep508 parens", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core (==5.10.0b1)"}, wantOK: true},
		{name: "pep508 parens with pep440 normalization", targetSDK: "5.10.0b1", requiresDist: []string{"auto_mas_core ( == 5.10.0-beta.01 )"}, wantOK: true},
		{name: "matching platform marker", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; sys_platform == "win32"`}, wantOK: true},
		{name: "matching python version marker", targetSDK: "5.10.0.dev3", requiresDist: []string{`auto-mas-core (==5.10.0-dev3); python_version >= "3.12"`}, wantOK: true},
		{name: "unrelated wildcard exclusion allowed", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.0b1,!=5.11.*"}, wantOK: true},
		{name: "compatible lower bound allowed", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.0b1,>=5.10.0b1"}, wantOK: true},
		{name: "probed win11 release matches win11 marker", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; platform_release == "11"`}, probeStdout: `MAS_PROBE_ENV={"platform_release":"11","platform_version":"10.0.26100"}` + "\n", wantOK: true},
		{name: "probed win11 rejects win10 platform_release marker", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; platform_release == "10"`}, probeStdout: `MAS_PROBE_ENV={"platform_release":"11","platform_version":"10.0.26100"}` + "\n", wantOK: false},
		{name: "missing probed platform_release fails closed", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; platform_release == "10"`}, wantOK: false},
		{name: "wildcard exclusion rejects exact pin", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.0b1,!=5.10.*"}, wantOK: false},
		{name: "three-segment wildcard exclusion rejects exact pin", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.0b1,!=5.10.0.*"}, wantOK: false},
		{name: "exclusive upper bound rejects own prerelease", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.0b1,<5.10.0"}, wantOK: false},
		{name: "extra dev marker rejected", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; extra == "dev"`}, wantOK: false},
		{name: "empty extra marker rejected", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; extra == ""`}, wantOK: false},
		{name: "non-matching darwin marker rejected", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; sys_platform == "darwin"`}, wantOK: false},
		{name: "non-matching linux marker rejected", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; sys_platform == "linux"`}, wantOK: false},
		{name: "unknown marker variable rejected", targetSDK: "5.10.0b1", requiresDist: []string{`auto-mas-core==5.10.0b1; custom_var == "1"`}, wantOK: false},
		{name: "wildcard version rejected", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.10.*"}, wantOK: false},
		{name: "range specifier rejected", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core>=5.10.0b1"}, wantOK: false},
		{name: "legacy exact alongside range", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core>=5", "auto-mas-core==5.10.0b1"}, wantOK: true},
		{name: "compatible range for current source", targetSDK: "5.10.0b2.dev6", allowRanges: true, requiresDist: []string{"auto-mas-core<6,>=5.9.0b1"}, wantOK: true},
		{name: "later SDK required", targetSDK: "5.10.0b2.dev6", allowRanges: true, requiresDist: []string{"auto-mas-core>=5.10.0b2"}},
		{name: "one active requirement excludes target", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core>=5.9", "auto-mas-core!=5.10.*"}},
		{name: "unrelated target ignored", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core~=5.9", "auto-mas-core>=6; sys_platform == 'linux'"}, wantOK: true},
		{name: "no applicable SDK", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core>=5; sys_platform == 'linux'"}},
		{name: "exact mismatch in range mode", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core==5.9.0"}},
		{name: "no version constraint", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core"}},
		{name: "bare core alongside valid range", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core>=5.9", "auto_mas_core"}},
		{name: "active bare core before valid range", targetSDK: "5.10.0b2.dev6", allowRanges: true, requiresDist: []string{"auto-mas-core; sys_platform == 'win32'", "auto-mas-core>=5.9"}},
		{name: "direct URL alongside valid range", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core>=5.9", "auto-mas-core @ https://example.invalid/core.whl"}},
		{name: "inactive bare core alongside valid range", targetSDK: "5.10.0", allowRanges: true, requiresDist: []string{"auto-mas-core>=5.9", "auto-mas-core; sys_platform == 'linux'", "auto-mas-core; extra == 'test'"}, wantOK: true},
		{name: "mismatched sdk version rejected", targetSDK: "5.10.0b1", requiresDist: []string{"auto-mas-core==5.9.0"}, wantOK: false},
	}

	const sourceURL = "https://pypi.org/simple"
	const wheelSHA = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"

	for i, tc := range cases {
		tc := tc
		opID := fmt.Sprintf("01K9T7K%02d0A1B2C3D4E5F6G7H8", i)
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatalf("NewLayout: %v", err)
			}
			input := uv.SolverInput{
				SchemaVersion: 1,
				OperationID:   opID,
				Target: uv.SolverTarget{
					AppVersion:    "v5.10.0-beta.1",
					SDKVersion:    tc.targetSDK,
					PythonVersion: "3.12.13",
					Platform:      "win32-x64",
				},
				Baseline:          uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: tc.targetSDK},
				AllowSDKRanges:    tc.allowRanges,
				Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
				SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
				Sources:           []uv.SolverSource{{Key: "pypi", SimpleURL: sourceURL}},
			}
			writeTestSolverInput(t, layout, input)

			lockText := testCandidateLock(sourceURL, wheelSHA, tc.targetSDK, "0.1.4")
			runner := stubCandidateRunner{
				run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
					switch args[0] {
					case "lock":
						_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(lockText), 0o600)
						return uv.UVResult{ExitCode: 0}, nil
					case "sync":
						populateFakeCandidateVenvWithRequires(t, options.ProjectEnvDir, "auto-mas-maa-adapter", "0.1.4", tc.requiresDist, "OK=1\n")
						return uv.UVResult{ExitCode: 0}, nil
					case "run":
						return uv.UVResult{ExitCode: 0, Stdout: tc.probeStdout}, nil
					default:
						return uv.UVResult{ExitCode: 2}, fmt.Errorf("unexpected uv args: %v", args)
					}
				},
			}
			service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
			if err != nil {
				t.Fatalf("NewCandidateService: %v", err)
			}
			if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID}); err != nil {
				t.Fatalf("Solve: %v", err)
			}
			_, err = service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID})
			if tc.wantOK {
				if err != nil {
					t.Fatalf("Prepare() err = %v, want nil", err)
				}
				return
			}
			var uvErr *uv.Error
			if !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
				t.Fatalf("Prepare() err = %v, want CANDIDATE_VERIFY_FAILED", err)
			}
		})
	}
}

// TestCandidateService_LockAndEvidenceEdgeGuards 覆盖真实 uv 端到端未覆盖的边界：
// 插件仅提供 sdist 拒收、evidence.json 损坏/缺失拒收、多平台分叉锁缺少精确版本严禁回退同名其他平台版本。
func TestCandidateService_LockAndEvidenceEdgeGuards(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	const (
		opBadPlug     = "01K9T7H000A1B2C3D4E5F6G7H8"
		opEvidence    = "01K9T7G000A1B2C3D4E5F6G7H8"
		opForkMissing = "01K9T7J000A1B2C3D4E5F6G7H8"
		sourceURL     = "https://pypi.org/simple"
		wheelSHA      = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
		sdistSHA      = "dd1d29e8fd118941cb193f74df57e5c6ff8e9253b99c7b04f39cfc69f3ae04b2"
	)

	pluginSdistOnlyLock := fmt.Sprintf(`version = 1
revision = 3
requires-python = "==3.12.*"

[[package]]
name = "auto-mas"
version = "5.10.0b1"
source = { virtual = "." }
dependencies = [{ name = "auto-mas-core" }, { name = "auto-mas-maa-adapter" }]

[[package]]
name = "auto-mas-core"
version = "5.10.0b1"
source = { virtual = "core" }

[[package]]
name = "auto-mas-maa-adapter"
version = "0.1.4"
source = { registry = %q }
dependencies = [{ name = "auto-mas-core" }]
sdist = { url = "https://files.pythonhosted.org/packages/72/f0/auto_mas_maa_adapter-0.1.4.tar.gz", hash = "sha256:%s", size = 12345 }
`, sourceURL, sdistSHA)

	forkMissingLock := fmt.Sprintf(`version = 1
revision = 3
requires-python = "==3.12.*"

[[package]]
name = "auto-mas"
version = "5.10.0b1"
source = { virtual = "." }
dependencies = [
    { name = "auto-mas-core" },
    { name = "auto-mas-maa-adapter", version = "0.1.4", marker = "sys_platform == 'win32'" },
]

[[package]]
name = "auto-mas-core"
version = "5.10.0b1"
source = { virtual = "core" }

[[package]]
name = "auto-mas-maa-adapter"
version = "0.1.5"
source = { registry = %q }
dependencies = [{ name = "auto-mas-core" }]
wheels = [{ url = "https://files.pythonhosted.org/packages/72/f0/auto_mas_maa_adapter-0.1.5-py3-none-any.whl", hash = "sha256:%s", size = 348043 }]
`, sourceURL, wheelSHA)

	baseInput := uv.SolverInput{
		SchemaVersion: 1,
		Target: uv.SolverTarget{
			AppVersion:    "v5.10.0-beta.1",
			SDKVersion:    "5.10.0b1",
			PythonVersion: "3.12.13",
			Platform:      "win32-x64",
		},
		Baseline:          uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
		Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
		SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
		Sources:           []uv.SolverSource{{Key: "pypi", SimpleURL: sourceURL}},
	}

	runner := stubCandidateRunner{
		run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
			switch {
			case args[0] == "lock" && strings.Contains(options.ProjectDir, opBadPlug):
				_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(pluginSdistOnlyLock), 0o600)
			case args[0] == "lock" && strings.Contains(options.ProjectDir, opForkMissing):
				_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(forkMissingLock), 0o600)
			case args[0] == "lock":
				_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(testCandidateLock(sourceURL, wheelSHA, "5.10.0b1", "0.1.4")), 0o600)
			}
			return uv.UVResult{ExitCode: 0}, nil
		},
	}
	service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
	if err != nil {
		t.Fatalf("NewCandidateService: %v", err)
	}

	// 1. 插件仅提供 sdist 必须拒收。
	badPlugInput := baseInput
	badPlugInput.OperationID = opBadPlug
	writeTestSolverInput(t, layout, badPlugInput)
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opBadPlug}); err == nil {
		t.Fatalf("Solve() accepted sdist-only sdk-pinned plugin, want rejection")
	}

	// 2. evidence.json 损坏或缺失时 Prepare 与 Verify 均必须拒绝。
	evInput := baseInput
	evInput.OperationID = opEvidence
	writeTestSolverInput(t, layout, evInput)
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opEvidence}); err != nil {
		t.Fatalf("Solve() for evidence test: %v", err)
	}
	evPath, _ := layout.OperationEvidenceFile(opEvidence)
	_ = os.WriteFile(evPath, []byte("{corrupt"), 0o600)
	var uvErr *uv.Error
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opEvidence}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() with corrupt evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opEvidence}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() with corrupt evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	_ = os.Remove(evPath)
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opEvidence}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() with missing evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opEvidence}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() with missing evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}

	// 3. 多平台分叉锁缺少精确版本时严禁回退同名其他平台版本。
	forkInput := baseInput
	forkInput.OperationID = opForkMissing
	writeTestSolverInput(t, layout, forkInput)
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opForkMissing}); err == nil {
		t.Fatalf("Solve() accepted lock with missing exact forked version 0.1.4 by falling back to 0.1.5")
	}

	// 4. 非法 PEP 440 target.sdkVersion 必须在 SolverInput 校验阶段即被拒绝。
	badSDKInput := baseInput
	badSDKInput.OperationID = "01K9T7L000A1B2C3D4E5F6G7H8"
	badSDKInput.Target.SDKVersion = "not-a-pep440"
	if err := badSDKInput.Validate(); err == nil {
		t.Fatalf("SolverInput.Validate() accepted invalid PEP 440 sdkVersion")
	}
}

// TestCandidateService_VerifyVenvDirStartupInjectionAndSymlink 覆盖：
// 1. T08 换入后二次接管场景：将已验候选移动至现役 layout.VenvDir()，以 CandidateVerifyRequest.VenvDir 复用同一份 candidateDigest；
// 2. 非受管或非 venv 路径的 VenvDir 被拒绝；
// 3. site-packages 顶层未登记在 RECORD 中的 .pth / sitecustomize.py 注入被拦截；
// 4. POSIX 下解释器软链指向 layout.PythonDir() 内放行、指向受管 PythonDir 外拒绝。
func TestCandidateService_VerifyVenvDirStartupInjectionAndSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	const (
		opID      = "01K9T7M000A1B2C3D4E5F6G7H8"
		sourceURL = "https://pypi.org/simple"
		wheelSHA  = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
	)
	input := uv.SolverInput{
		SchemaVersion: 1,
		OperationID:   opID,
		Target: uv.SolverTarget{
			AppVersion:    "v5.10.0-beta.1",
			SDKVersion:    "5.10.0b1",
			PythonVersion: "3.12.13",
			Platform:      "win32-x64",
		},
		Baseline:          uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
		Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
		SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
		Sources:           []uv.SolverSource{{Key: "pypi", SimpleURL: sourceURL}},
	}
	writeTestSolverInput(t, layout, input)

	lockText := testCandidateLock(sourceURL, wheelSHA, "5.10.0b1", "0.1.4")
	runner := stubCandidateRunner{
		run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
			switch args[0] {
			case "lock":
				_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(lockText), 0o600)
				return uv.UVResult{ExitCode: 0}, nil
			case "sync":
				populateFakeCandidateVenvWithRequires(t, options.ProjectEnvDir, "auto-mas-maa-adapter", "0.1.4", []string{"auto-mas-core==5.10.0b1"}, "OK=1\n")
				return uv.UVResult{ExitCode: 0}, nil
			case "run":
				return uv.UVResult{ExitCode: 0}, nil
			default:
				return uv.UVResult{ExitCode: 2}, fmt.Errorf("unexpected uv args: %v", args)
			}
		},
	}
	service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
	if err != nil {
		t.Fatalf("NewCandidateService: %v", err)
	}
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID}); err != nil {
		t.Fatalf("Solve: %v", err)
	}
	prepared, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// 1. 越界或非 venv 受管目录（如 repo）必须被 VenvDir 校验拒绝。
	var uvErr *uv.Error
	for _, badDir := range []string{layout.RepoDir(), t.TempDir()} {
		if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, VenvDir: badDir}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeInvalidArgument {
			t.Fatalf("Verify(VenvDir=%q) = %v, want INVALID_ARGUMENT", badDir, err)
		}
	}

	// 2. 模拟 T08 换入到现役 layout.VenvDir()，以同一 candidateDigest 复验通过。
	candVenv, _ := layout.CandidateVenvDir(opID)
	if err := os.MkdirAll(filepath.Dir(layout.VenvDir()), 0o700); err != nil {
		t.Fatalf("mkdir env parent: %v", err)
	}
	if err := os.Rename(candVenv, layout.VenvDir()); err != nil {
		t.Fatalf("rename candidate to active venv: %v", err)
	}
	verified, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{
		OperationID:    opID,
		VenvDir:        layout.VenvDir(),
		ExpectedDigest: prepared.CandidateDigest,
	})
	if err != nil || !verified.Verified || verified.CandidateDigest != prepared.CandidateDigest {
		t.Fatalf("Verify(active VenvDir) = (%+v, %v), want verified digest %s", verified, err, prepared.CandidateDigest)
	}

	// 3. site-packages 顶层未登记在 RECORD 中的 .pth / sitecustomize.py 注入必须被拦截。
	sitePackages := filepath.Join(layout.VenvDir(), "Lib", "site-packages")
	if runtime.GOOS != "windows" {
		sitePackages = filepath.Join(layout.VenvDir(), "lib", "python3.12", "site-packages")
	}
	for _, injected := range []string{"evil.pth", "sitecustomize.py", "usercustomize.py"} {
		injectedPath := filepath.Join(sitePackages, injected)
		if err := os.WriteFile(injectedPath, []byte("import os\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", injected, err)
		}
		if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, VenvDir: layout.VenvDir()}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
			t.Fatalf("Verify() with injected %s = %v, want CANDIDATE_VERIFY_FAILED", injected, err)
		}
		_ = os.Remove(injectedPath)
	}

	// 4. POSIX 下校验 bin/python 软链归属 layout.PythonDir()。
	if runtime.GOOS != "windows" {
		pythonExe := config.PythonExecutableInVenv(layout.VenvDir())
		managedTarget := filepath.Join(layout.PythonDir(), "cpython-3.12.13", "bin", "python3.12")
		if err := os.MkdirAll(filepath.Dir(managedTarget), 0o700); err != nil {
			t.Fatalf("mkdir managed python target: %v", err)
		}
		if err := os.WriteFile(managedTarget, []byte("managed-python"), 0o700); err != nil {
			t.Fatalf("write managed python target: %v", err)
		}
		_ = os.Remove(pythonExe)
		if err := os.Symlink(managedTarget, pythonExe); err != nil {
			t.Fatalf("symlink managed python: %v", err)
		}
		if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, VenvDir: layout.VenvDir(), ExpectedDigest: prepared.CandidateDigest}); err != nil {
			t.Fatalf("Verify() with symlink inside PythonDir failed: %v", err)
		}

		outsideTarget := filepath.Join(t.TempDir(), "system-python")
		if err := os.WriteFile(outsideTarget, []byte("system-python"), 0o700); err != nil {
			t.Fatalf("write outside python target: %v", err)
		}
		_ = os.Remove(pythonExe)
		if err := os.Symlink(outsideTarget, pythonExe); err != nil {
			t.Fatalf("symlink outside python: %v", err)
		}
		if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, VenvDir: layout.VenvDir()}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
			t.Fatalf("Verify() with symlink outside PythonDir = %v, want CANDIDATE_VERIFY_FAILED", err)
		}
	}
}
