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
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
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

func createStagedGitRepo(t *testing.T, dir, sdkVersion string) string {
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
	pyProject := fmt.Sprintf("[project]\nname = \"auto-mas\"\nversion = %q\nrequires-python = \"==3.12.*\"\n", sdkVersion)
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(pyProject), 0o600); err != nil {
		t.Fatalf("write staged pyproject.toml: %v", err)
	}
	if _, err := worktree.Add("pyproject.toml"); err != nil {
		t.Fatalf("git add: %v", err)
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

func populateFakeCandidateVenv(
	t *testing.T,
	venvDir string,
	pkgName string,
	pkgVersion string,
	requiredSDK string,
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
	metaBytes := []byte(fmt.Sprintf(
		"Metadata-Version: 2.1\nName: %s\nVersion: %s\nRequires-Dist: auto-mas-core==%s\n\n",
		pkgName, pkgVersion, requiredSDK,
	))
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

	// 预先构造现役环境，确认 Solve 绝不触碰。
	if err := os.MkdirAll(layout.VenvDir(), 0o700); err != nil {
		t.Fatalf("mkdir active venv: %v", err)
	}
	activeMarker := filepath.Join(layout.VenvDir(), "active.sentinel")
	if err := os.WriteFile(activeMarker, []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("write active sentinel: %v", err)
	}

	input := uv.SolverInput{
		SchemaVersion: 1,
		OperationID:   opID,
		Target: uv.SolverTarget{
			AppVersion:    "v5.10.0-beta.1",
			SDKVersion:    "5.10.0b1",
			PythonVersion: "3.12.13",
			Platform:      "win32-x64",
		},
		Baseline: uv.SolverBaseline{
			AppVersion: "v5.10.0-beta.1",
			SDKVersion: "5.10.0b1",
		},
		HostDependencies:  []string{"pydantic>=2.0"},
		Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
		SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
		Sources: []uv.SolverSource{
			{Key: "mirror-a", SimpleURL: "https://mirror-a.example/simple"},
			{Key: "mirror-b", SimpleURL: "https://mirror-b.example/simple"},
		},
	}
	writeTestSolverInput(t, layout, input)

	var seenProjectDirs []string
	var seenCacheDirs []string
	callIndex := 0
	runner := stubCandidateRunner{
		run: func(_ context.Context, _ []string, options uv.RunOptions) (uv.UVResult, error) {
			callIndex++
			seenProjectDirs = append(seenProjectDirs, options.ProjectDir)
			seenCacheDirs = append(seenCacheDirs, options.CacheDir)
			if callIndex == 1 {
				// 源 1 写入残留污点文件后以网络/元数据读取失败退出。
				_ = os.WriteFile(filepath.Join(options.ProjectDir, "leftover-from-source-a.txt"), []byte("poison"), 0o600)
				_ = os.WriteFile(filepath.Join(options.CacheDir, "poison-cache.bin"), []byte("poison"), 0o600)
				return uv.UVResult{ExitCode: 1, Stderr: "error: Failed to fetch: HTTP status server error (502 Bad Gateway)"}, errors.New("uv failed")
			}
			// 源 2 必须看不到源 1 留下的任何文件。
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

	remover := &stubCandidateRemover{}
	service, err := uv.NewCandidateService(layout, runner, remover, nil)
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
	if res.SelectedSource != "mirror-b" || res.AttemptCount != 2 {
		t.Fatalf("Solve() = %+v, want mirror-b with 2 attempts", res)
	}

	// 原生锁必须逐字节原样保存、返回相对 app-root 路径且哈希一致。
	if filepath.IsAbs(res.LockPath) || filepath.IsAbs(res.EvidencePath) {
		t.Fatalf("Solve() returned absolute paths: lock=%q evidence=%q", res.LockPath, res.EvidencePath)
	}
	gotLockBytes, err := os.ReadFile(filepath.Join(layout.AppRoot(), filepath.FromSlash(res.LockPath)))
	if err != nil {
		t.Fatalf("read native.uv.lock: %v", err)
	}
	if string(gotLockBytes) != wantLock {
		t.Fatalf("native.uv.lock modified, want verbatim bytes")
	}
	sum := sha256.Sum256([]byte(wantLock))
	if res.LockSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("LockSHA256 = %s, want %s", res.LockSHA256, hex.EncodeToString(sum[:]))
	}

	// evidence.json 必须记录逐源退出状态、原始输出和成功锁哈希。
	evidenceBytes, err := os.ReadFile(filepath.Join(layout.AppRoot(), filepath.FromSlash(res.EvidencePath)))
	if err != nil {
		t.Fatalf("read evidence.json: %v", err)
	}
	var evidence uv.SolveEvidence
	if err := json.Unmarshal(evidenceBytes, &evidence); err != nil {
		t.Fatalf("unmarshal evidence.json: %v", err)
	}
	if evidence.Outcome != "solved" || len(evidence.SourceAttempts) != 2 {
		t.Fatalf("evidence = %+v, want solved with 2 attempts", evidence)
	}
	if !evidence.SourceAttempts[0].QueryIncomplete || evidence.SourceAttempts[0].ExitCode != 1 {
		t.Fatalf("attempt 0 = %+v, want queryIncomplete=true exitCode=1", evidence.SourceAttempts[0])
	}
	if evidence.SourceAttempts[1].QueryIncomplete || evidence.SourceAttempts[1].ExitCode != 0 || evidence.SourceAttempts[1].Status != "succeeded" {
		t.Fatalf("attempt 1 = %+v, want succeeded", evidence.SourceAttempts[1])
	}

	// 不得写 active.json，现役 venv 必须毫发无损。
	if _, err := os.Stat(filepath.Join(layout.OperationsDir(), "active.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Runtime must not write active.json")
	}
	if got, err := os.ReadFile(activeMarker); err != nil || string(got) != "keep-me" {
		t.Fatalf("active venv touched: data=%q err=%v", string(got), err)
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
	}{
		{
			name: "all sources prove unsatisfiable",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause auto-mas-plugin-mumu==0.1.3 is excluded"},
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause auto-mas-plugin-mumu==0.1.3 is excluded"},
			},
			wantCode:       protocol.CodeDependencyUnsolvable,
			wantOutcome:    "unsolvable",
			wantIncomplete: []bool{false, false},
		},
		{
			name: "unsatisfiable conflict mentioning async-timeout and tlslite stays unsolvable",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause async-timeout>=9.0 and tlslite==0.4.9 were not found, your project's requirements are unsatisfiable."},
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies:\nBecause async-timeout>=9.0 and tlslite==0.4.9 were not found, your project's requirements are unsatisfiable."},
			},
			wantCode:       protocol.CodeDependencyUnsolvable,
			wantOutcome:    "unsolvable",
			wantIncomplete: []bool{false, false},
		},
		{
			name: "one unsolvable and one exit-1 artifact read failed must not classify unsolvable",
			responses: []uv.UVResult{
				{ExitCode: 1, Stderr: "error: No solution found when resolving dependencies"},
				{ExitCode: 1, Stderr: "error: Failed to read metadata for auto-mas-maa-adapter"},
			},
			wantCode:       protocol.CodeUVMetadataReadFailed,
			wantOutcome:    "query_incomplete",
			wantIncomplete: []bool{false, true},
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
				Baseline:     uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: "5.10.0b1"},
				Requirements: []string{"auto-mas-plugin-mumu>=0.1.0"},
				ExcludedVersions: map[string][]string{
					"auto-mas-plugin-mumu": {"0.1.3"},
				},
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
			for i, wantInc := range tc.wantIncomplete {
				if evidence.SourceAttempts[i].QueryIncomplete != wantInc {
					t.Errorf("attempt[%d].QueryIncomplete = %v, want %v", i, evidence.SourceAttempts[i].QueryIncomplete, wantInc)
				}
			}
		})
	}
}

func TestCandidateService_PrepareAndVerifyDetectsTamperingAndDrift(t *testing.T) {
	t.Parallel()

	setupValidCandidate := func(t *testing.T) (*config.Layout, *uv.CandidateService, uv.SolverInput, uv.CandidatePrepareResult, string) {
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
		commitSHA := createStagedGitRepo(t, stagedRepoDir, "5.10.0b1")

		lockText := testCandidateLock(sourceURL, wheelSHA, "5.10.0b1", "0.1.4")
		input := uv.SolverInput{
			SchemaVersion: 1,
			OperationID:   opID,
			Target: uv.SolverTarget{
				AppVersion:         "v5.10.0-beta.1",
				SDKVersion:         "5.10.0b1",
				PythonVersion:      "3.12.13",
				Platform:           "win32-x64",
				TargetSourceCommit: commitSHA,
			},
			Baseline: uv.SolverBaseline{
				AppVersion:             "v5.10.0-beta.1",
				SDKVersion:             "5.10.0b1",
				SourceCommit:           commitSHA,
				InstalledPluginsDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
			HostDependencies:  []string{"pydantic>=2.0"},
			Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
			SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
			StagedSourceDir:   "runtime/candidates/" + opID + "/repo",
			Sources: []uv.SolverSource{
				{Key: "pypi", SimpleURL: sourceURL},
			},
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
					populateFakeCandidateVenv(t, options.ProjectEnvDir, "auto-mas-maa-adapter", "0.1.4", "5.10.0b1", "VERSION = '0.1.4'\n")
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
		verified, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID})
		if err != nil || !verified.Verified || verified.CandidateDigest != prepared.CandidateDigest {
			t.Fatalf("initial Verify() = (%+v, %v), want verified digest %s", verified, err, prepared.CandidateDigest)
		}
		return layout, service, input, prepared, stagedRepoDir
	}

	mutations := []struct {
		name   string
		mutate func(t *testing.T, layout *config.Layout, input uv.SolverInput, prepared uv.CandidatePrepareResult, stagedRepoDir string)
	}{
		{
			name: "same version replaced installed file bytes",
			mutate: func(t *testing.T, layout *config.Layout, _ uv.SolverInput, prepared uv.CandidatePrepareResult, _ string) {
				candVenv := filepath.Join(layout.AppRoot(), filepath.FromSlash(prepared.VenvDir))
				sitePackages := filepath.Join(candVenv, "Lib", "site-packages")
				if runtime.GOOS != "windows" {
					sitePackages = filepath.Join(candVenv, "lib", "python3.12", "site-packages")
				}
				target := filepath.Join(sitePackages, "auto_mas_maa_adapter", "__init__.py")
				if err := os.WriteFile(target, []byte("VERSION = '0.1.4' # tampered\n"), 0o600); err != nil {
					t.Fatalf("tamper file: %v", err)
				}
			},
		},
		{
			name: "same version replaced wheel hash in lock",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ uv.CandidatePrepareResult, _ string) {
				lockPath, _ := layout.OperationNativeLockFile(input.OperationID)
				newLock := testCandidateLock("https://pypi.org/simple", "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "5.10.0b1", "0.1.4")
				if err := os.WriteFile(lockPath, []byte(newLock), 0o600); err != nil {
					t.Fatalf("replace lock: %v", err)
				}
			},
		},
		{
			name: "switched mirror source requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ uv.CandidatePrepareResult, _ string) {
				input.Sources = []uv.SolverSource{{Key: "aliyun", SimpleURL: "https://mirrors.aliyun.com/pypi/simple"}}
				writeTestSolverInput(t, layout, input)
			},
		},
		{
			name: "changed staged source commit requires re-verification",
			mutate: func(t *testing.T, _ *config.Layout, _ uv.SolverInput, _ uv.CandidatePrepareResult, stagedRepoDir string) {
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
			name: "changed baseline requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ uv.CandidatePrepareResult, _ string) {
				input.Baseline.InstalledPluginsDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				writeTestSolverInput(t, layout, input)
			},
		},
		{
			name: "changed target platform requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ uv.CandidatePrepareResult, _ string) {
				input.Target.Platform = "linux-x64"
				writeTestSolverInput(t, layout, input)
			},
		},
		{
			name: "changed target sdk requires re-verification",
			mutate: func(t *testing.T, layout *config.Layout, input uv.SolverInput, _ uv.CandidatePrepareResult, _ string) {
				input.Target.SDKVersion = "5.10.0b2"
				writeTestSolverInput(t, layout, input)
			},
		},
	}

	for _, tc := range mutations {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			layout, service, input, prepared, stagedRepoDir := setupValidCandidate(t)
			tc.mutate(t, layout, input, prepared, stagedRepoDir)

			_, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: input.OperationID})
			var uvErr *uv.Error
			if !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
				t.Fatalf("Verify() after %s got err %v, want %s", tc.name, err, protocol.CodeCandidateVerifyFailed)
			}
		})
	}
}

func TestCandidateService_PrepareFailurePreservesActiveEnvAndCleansFailedCandidate(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	const opID = "01K9T7F000A1B2C3D4E5F6G7H8"
	const wheelSHA = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
	const sourceURL = "https://pypi.org/simple"

	// 建立现役环境哨兵，证明失败准备绝不破坏当前可用环境。
	if err := os.MkdirAll(layout.VenvDir(), 0o700); err != nil {
		t.Fatalf("mkdir active venv: %v", err)
	}
	activeFile := filepath.Join(layout.VenvDir(), "active-ok.txt")
	if err := os.WriteFile(activeFile, []byte("stable"), 0o600); err != nil {
		t.Fatalf("write active file: %v", err)
	}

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

	lockBytes := []byte(testCandidateLock(sourceURL, wheelSHA, "5.10.0b1", "0.1.4"))
	lockPath, _ := layout.OperationNativeLockFile(opID)
	_ = os.MkdirAll(filepath.Dir(lockPath), 0o700)
	_ = os.WriteFile(lockPath, lockBytes, 0o600)
	lockSum := sha256.Sum256(lockBytes)
	evidencePath, _ := layout.OperationEvidenceFile(opID)
	evPayload, _ := json.Marshal(uv.SolveEvidence{
		SchemaVersion:     1,
		OperationID:       opID,
		GeneratedAt:       "2026-12-08T00:00:00Z",
		UVVersion:         uv.FixedVersion,
		Outcome:           "solved",
		SolverInputDigest: input.Digest(),
		SelectedSource:    "pypi",
		SelectedIndexURL:  sourceURL,
		LockPath:          "runtime-state/operations/" + opID + "/native.uv.lock",
		LockSHA256:        hex.EncodeToString(lockSum[:]),
		LockSizeBytes:     int64(len(lockBytes)),
		SDKVersion:        "5.10.0b1",
		Platform:          "win32-x64",
		BaselineDigest:    input.Baseline.Digest(),
		SourceAttempts:    []uv.SourceAttempt{{Tool: "uv", Source: "pypi", IndexURL: sourceURL, ExitCode: 0, Status: "succeeded"}},
	})
	_ = os.WriteFile(evidencePath, evPayload, 0o600)

	// 模拟安装后插件 METADATA 声明的 SDK 与目标不符（安装后校验失败）。
	runner := stubCandidateRunner{
		run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
			switch args[0] {
			case "sync":
				populateFakeCandidateVenv(t, options.ProjectEnvDir, "auto-mas-maa-adapter", "0.1.4", "5.9.0", "VERSION = '0.1.4'\n")
				return uv.UVResult{ExitCode: 0}, nil
			case "run":
				return uv.UVResult{ExitCode: 0}, nil
			default:
				return uv.UVResult{ExitCode: 1}, errors.New("unexpected")
			}
		},
	}
	service, err := uv.NewCandidateService(layout, runner, &stubCandidateRemover{}, nil)
	if err != nil {
		t.Fatalf("NewCandidateService: %v", err)
	}

	_, err = service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID})
	var uvErr *uv.Error
	if !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() got err %v, want %s", err, protocol.CodeCandidateVerifyFailed)
	}

	// 失败候选目录必须已清理，且不残留任何侧车文件。
	candVenv, _ := layout.CandidateVenvDir(opID)
	if _, statErr := os.Stat(candVenv); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed candidate venv still exists: %v", statErr)
	}
	// 现役环境必须保持完好。
	if got, readErr := os.ReadFile(activeFile); readErr != nil || string(got) != "stable" {
		t.Fatalf("active venv damaged: data=%q err=%v", string(got), readErr)
	}
}

// TestCandidateService_SdistPolicyAndInputDriftGuards 覆盖两项关键安全边界：
// 1. 宿主依赖仅提供 sdist（如 pyautogui==0.9.54）允许通过，而维护范围内插件仅提供 sdist 必须被拒；
// 2. 重写同一操作的 solver-input.json（即使基线与源不变）或缺失/损坏 evidence.json 时，Prepare 与 Verify 均必须拒绝。
func TestCandidateService_SdistPolicyAndInputDriftGuards(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	const (
		opID      = "01K9T7G000A1B2C3D4E5F6G7H8"
		opBadPlug = "01K9T7H000A1B2C3D4E5F6G7H8"
		sourceURL = "https://pypi.org/simple"
		wheelSHA  = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
		sdistSHA  = "dd1d29e8fd118941cb193f74df57e5c6ff8e9253b99c7b04f39cfc69f3ae04b2"
	)

	// 锁中宿主依赖 pyautogui==0.9.54 只有 sdist，插件 auto-mas-maa-adapter==0.1.4 有发布 wheel。
	hostSdistLock := fmt.Sprintf(`version = 1
revision = 3
requires-python = "==3.12.*"

[[package]]
name = "auto-mas"
version = "5.10.0b1"
source = { virtual = "." }
dependencies = [
    { name = "auto-mas-core" },
    { name = "auto-mas-maa-adapter" },
]

[[package]]
name = "auto-mas-core"
version = "5.10.0b1"
source = { virtual = "core" }
dependencies = [
    { name = "pyautogui" },
]

[[package]]
name = "pyautogui"
version = "0.9.54"
source = { registry = %q }
sdist = { url = "https://files.pythonhosted.org/packages/65/ff/PyAutoGUI-0.9.54.tar.gz", hash = "sha256:%s", size = 61236 }

[[package]]
name = "auto-mas-maa-adapter"
version = "0.1.4"
source = { registry = %q }
dependencies = [
    { name = "auto-mas-core" },
]
wheels = [
    { url = "https://files.pythonhosted.org/packages/72/f0/auto_mas_maa_adapter-0.1.4-py3-none-any.whl", hash = "sha256:%s", size = 348043 },
]
`, sourceURL, sdistSHA, sourceURL, wheelSHA)

	// 插件仅提供 sdist（无兼容 wheel）必须被拒。
	pluginSdistOnlyLock := fmt.Sprintf(`version = 1
revision = 3
requires-python = "==3.12.*"

[[package]]
name = "auto-mas"
version = "5.10.0b1"
source = { virtual = "." }
dependencies = [
    { name = "auto-mas-core" },
    { name = "auto-mas-maa-adapter" },
]

[[package]]
name = "auto-mas-core"
version = "5.10.0b1"
source = { virtual = "core" }

[[package]]
name = "auto-mas-maa-adapter"
version = "0.1.4"
source = { registry = %q }
dependencies = [
    { name = "auto-mas-core" },
]
sdist = { url = "https://files.pythonhosted.org/packages/72/f0/auto_mas_maa_adapter-0.1.4.tar.gz", hash = "sha256:%s", size = 12345 }
`, sourceURL, sdistSHA)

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
		HostDependencies:  []string{"pyautogui==0.9.54"},
		Requirements:      []string{"auto-mas-maa-adapter==0.1.4"},
		SDKPinnedPackages: []string{"auto-mas-maa-adapter"},
		Sources:           []uv.SolverSource{{Key: "pypi", SimpleURL: sourceURL}},
	}
	writeTestSolverInput(t, layout, input)

	runner := stubCandidateRunner{
		run: func(_ context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
			switch args[0] {
			case "lock":
				if strings.Contains(options.ProjectDir, opBadPlug) {
					_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(pluginSdistOnlyLock), 0o600)
				} else {
					_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(hostSdistLock), 0o600)
				}
				return uv.UVResult{ExitCode: 0}, nil
			case "sync":
				populateFakeCandidateVenv(t, options.ProjectEnvDir, "auto-mas-maa-adapter", "0.1.4", "5.10.0b1", "OK=1\n")
				populateFakeCandidateVenv(t, options.ProjectEnvDir, "pyautogui", "0.9.54", "5.10.0b1", "GUI=1\n")
				return uv.UVResult{ExitCode: 0}, nil
			case "run":
				return uv.UVResult{ExitCode: 0}, nil
			default:
				return uv.UVResult{ExitCode: 1}, errors.New("unexpected")
			}
		},
	}
	remover := &stubCandidateRemover{}
	service, err := uv.NewCandidateService(layout, runner, remover, nil)
	if err != nil {
		t.Fatalf("NewCandidateService: %v", err)
	}

	// 1. 宿主 sdist 依赖 + 插件 wheel 通过 Solve → Prepare → Verify。
	solveRes, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID})
	if err != nil || len(solveRes.Wheels) != 2 {
		t.Fatalf("Solve() with host sdist = (%+v, %v), want 2 locked artifacts", solveRes, err)
	}
	prepRes, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID})
	if err != nil {
		t.Fatalf("Prepare() with host sdist failed: %v", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, ExpectedDigest: prepRes.CandidateDigest}); err != nil {
		t.Fatalf("Verify() with host sdist failed: %v", err)
	}

	// 2. 插件仅提供 sdist 必须被拒收。
	badPluginInput := input
	badPluginInput.OperationID = opBadPlug
	writeTestSolverInput(t, layout, badPluginInput)
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opBadPlug}); err == nil {
		t.Fatalf("Solve() accepted sdist-only sdk-pinned plugin, want rejection")
	}

	// 3. 基线与源不变，仅重写 solver-input.json 新增待装插件 → Prepare 与 Verify 均必须拒绝复用旧锁。
	mutated := input
	mutated.Requirements = append(append([]string(nil), input.Requirements...), "auto-mas-extra-plugin==1.0.0")
	writeTestSolverInput(t, layout, mutated)
	var uvErr *uv.Error
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() after solver-input rewrite = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() after solver-input rewrite = %v, want CANDIDATE_VERIFY_FAILED", err)
	}

	// 4. 恢复原输入但损坏或删除 evidence.json → Prepare 与 Verify 均必须拒绝。
	writeTestSolverInput(t, layout, input)
	evPath, _ := layout.OperationEvidenceFile(opID)
	_ = os.WriteFile(evPath, []byte("{corrupt"), 0o600)
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() with corrupt evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() with corrupt evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	_ = os.Remove(evPath)
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() with missing evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() with missing evidence = %v, want CANDIDATE_VERIFY_FAILED", err)
	}

	// 5. 多平台分叉锁中边指定了精确 version 但锁内缺少该版本时，严禁回退同名其他平台版本。
	const opForkMissing = "01K9T7J000A1B2C3D4E5F6G7H8"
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
dependencies = [
    { name = "auto-mas-core" },
]
wheels = [
    { url = "https://files.pythonhosted.org/packages/72/f0/auto_mas_maa_adapter-0.1.5-py3-none-any.whl", hash = "sha256:%s", size = 348043 },
]
`, sourceURL, wheelSHA)
	forkInput := input
	forkInput.OperationID = opForkMissing
	forkInput.HostDependencies = nil
	writeTestSolverInput(t, layout, forkInput)
	forkRunner := stubCandidateRunner{
		run: func(_ context.Context, _ []string, options uv.RunOptions) (uv.UVResult, error) {
			_ = os.WriteFile(filepath.Join(options.ProjectDir, "uv.lock"), []byte(forkMissingLock), 0o600)
			return uv.UVResult{ExitCode: 0}, nil
		},
	}
	forkSvc, err := uv.NewCandidateService(layout, forkRunner, &stubCandidateRemover{}, nil)
	if err != nil {
		t.Fatalf("NewCandidateService forkSvc: %v", err)
	}
	if _, err := forkSvc.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opForkMissing}); err == nil {
		t.Fatalf("Solve() accepted lock with missing exact forked version 0.1.4 by falling back to 0.1.5")
	}
}
