package cli

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol/contracttest"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

type fakeCandidateEnvironment struct {
	uvReady    bool
	solveFn    func(context.Context, uv.CandidateSolveRequest) (uv.CandidateSolveResult, error)
	prepareFn  func(context.Context, uv.CandidatePrepareRequest) (uv.CandidatePrepareResult, error)
	verifyFn   func(context.Context, uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error)
	solveCalls int
}

func (f *fakeCandidateEnvironment) Ensure(context.Context, uv.EnvironmentRequest) (uv.EnvironmentResult, error) {
	return uv.EnvironmentResult{}, nil
}
func (f *fakeCandidateEnvironment) Check(context.Context, uv.EnvironmentRequest) (uv.EnvironmentResult, error) {
	return uv.EnvironmentResult{}, nil
}
func (f *fakeCandidateEnvironment) Repair(context.Context, uv.EnvironmentRequest) (uv.EnvironmentResult, error) {
	return uv.EnvironmentResult{}, nil
}
func (f *fakeCandidateEnvironment) RepairEnvironment(context.Context, uv.EnvironmentRequest) (uv.EnvironmentResult, error) {
	return uv.EnvironmentResult{}, nil
}
func (f *fakeCandidateEnvironment) EnsureUV(context.Context, string, mirror.Policy) (string, error) {
	return "uv.exe", nil
}
func (f *fakeCandidateEnvironment) RepairUV(context.Context, string, mirror.Policy) (string, error) {
	return "uv.exe", nil
}
func (f *fakeCandidateEnvironment) CheckUV(context.Context) (bool, error) {
	return f.uvReady, nil
}
func (f *fakeCandidateEnvironment) ReadPythonSpec(context.Context, string) (uv.PythonSpec, error) {
	return uv.PythonSpec{}, nil
}
func (f *fakeCandidateEnvironment) PreparePython(context.Context, uv.PythonRequest) (uv.PythonResult, error) {
	return uv.PythonResult{}, nil
}
func (f *fakeCandidateEnvironment) CheckPython(context.Context, uv.PythonRequest) (uv.PythonCheckResult, error) {
	return uv.PythonCheckResult{}, nil
}
func (f *fakeCandidateEnvironment) SyncDependencies(context.Context, uv.DependenciesRequest) (uv.DependenciesResult, error) {
	return uv.DependenciesResult{}, nil
}
func (f *fakeCandidateEnvironment) CheckDependencies(context.Context, uv.DependenciesRequest) (uv.DependenciesResult, error) {
	return uv.DependenciesResult{}, nil
}
func (f *fakeCandidateEnvironment) RebuildDependencies(context.Context, uv.DependenciesRequest) (uv.DependenciesResult, error) {
	return uv.DependenciesResult{}, nil
}
func (f *fakeCandidateEnvironment) SolveCandidate(ctx context.Context, req uv.CandidateSolveRequest) (uv.CandidateSolveResult, error) {
	f.solveCalls++
	return f.solveFn(ctx, req)
}
func (f *fakeCandidateEnvironment) PrepareCandidate(ctx context.Context, req uv.CandidatePrepareRequest) (uv.CandidatePrepareResult, error) {
	return f.prepareFn(ctx, req)
}
func (f *fakeCandidateEnvironment) VerifyCandidate(ctx context.Context, req uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error) {
	return f.verifyFn(ctx, req)
}

func requireCandidateTestPlatform(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("candidate commands require Windows or Linux")
	}
}

func TestCandidateCommands_NDJSONContractAndCapabilities(t *testing.T) {
	requireCandidateTestPlatform(t)
	t.Parallel()

	const opID = "01K9T7C000A1B2C3D4E5F6G7H8"
	const lockSHA = "5dfc77aab142f01baf757cd4e62e66f8262a68022d9c69d2e6c534fe8e2b70ec"
	const candDigest = "sha256:4bee19b53006c47f16fc5a42795052c50c41afa250c7b289f7c08db3c5c18a55"

	appRoot := t.TempDir()
	fake := &fakeCandidateEnvironment{
		uvReady: true,
		solveFn: func(ctx context.Context, req uv.CandidateSolveRequest) (uv.CandidateSolveResult, error) {
			if req.Progress == nil || req.RelayLog == nil {
				return uv.CandidateSolveResult{}, errors.New("missing solve relay callbacks")
			}
			if err := req.Progress(relay.Progress{Item: "python.tar.gz", Source: "aliyun", Received: 20, Total: 100}); err != nil {
				return uv.CandidateSolveResult{}, err
			}
			if req.Attempt != nil {
				_ = req.Attempt(ctx, uv.SolverSource{Key: "pypi", SimpleURL: "https://pypi.org/simple"}, 1, 1)
			}
			return uv.CandidateSolveResult{
				OperationID:      req.OperationID,
				Outcome:          "solved",
				SelectedSource:   "pypi",
				SelectedIndexURL: "https://pypi.org/simple",
				LockPath:         "runtime-state/operations/" + opID + "/native.uv.lock",
				LockSHA256:       lockSHA,
				LockSizeBytes:    1248,
				EvidencePath:     "runtime-state/operations/" + opID + "/evidence.json",
				UVVersion:        uv.FixedVersion,
				AttemptCount:     1,
			}, nil
		},
		prepareFn: func(_ context.Context, req uv.CandidatePrepareRequest) (uv.CandidatePrepareResult, error) {
			if req.Progress == nil || req.RelayLog == nil {
				return uv.CandidatePrepareResult{}, errors.New("missing relay callbacks")
			}
			if err := req.Progress(relay.Progress{Item: "test.whl", Source: "aliyun", Received: 20, Total: 100}); err != nil {
				return uv.CandidatePrepareResult{}, err
			}
			return uv.CandidatePrepareResult{
				OperationID:        req.OperationID,
				VenvDir:            "runtime/candidates/" + opID + "/venv",
				LockSHA256:         lockSHA,
				LockSizeBytes:      1248,
				SelectedSource:     "pypi",
				SelectedIndexURL:   "https://pypi.org/simple",
				CandidateDigest:    candDigest,
				VerifiedAt:         "2026-12-08T02:00:00Z",
				InstalledDistCount: 1,
			}, nil
		},
		verifyFn: func(_ context.Context, req uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error) {
			return uv.CandidateVerifyResult{
				OperationID:        req.OperationID,
				Verified:           true,
				LockSHA256:         lockSHA,
				CandidateDigest:    candDigest,
				SelectedSource:     "pypi",
				SelectedIndexURL:   "https://pypi.org/simple",
				Platform:           "win32-x64",
				PythonVersion:      "3.12.13",
				SDKVersion:         "5.10.0b1",
				InstalledDistCount: 1,
			}, nil
		},
	}

	// 验证 candidate prepare 在后端正持有 backend 锁时仍可经 AcquireStaging 并发执行。
	layout, err := config.NewLayout(appRoot, appRoot)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	backendLocks, err := lock.NewSet(context.Background(), layout)
	if err != nil {
		t.Fatalf("lock.NewSet: %v", err)
	}
	t.Cleanup(func() { _ = backendLocks.Close() })
	backendAcq, err := backendLocks.AcquireBackend(context.Background())
	if err != nil {
		t.Fatalf("AcquireBackend: %v", err)
	}
	t.Cleanup(func() { _ = backendAcq.Lease().Close() })

	for _, tc := range []struct {
		name      string
		args      []string
		wantStage string
	}{
		{name: "solve", args: []string{"--app-root", appRoot, "--output", "ndjson", "candidate", "solve", "--operation-id", opID}, wantStage: "candidate.solve"},
		{name: "prepare while backend holds lock", args: []string{"--app-root", appRoot, "--output", "ndjson", "candidate", "prepare", "--operation-id", opID}, wantStage: "candidate.prepare"},
		{name: "verify", args: []string{"--app-root", appRoot, "--output", "ndjson", "candidate", "verify", "--operation-id", opID}, wantStage: "candidate.verify"},
	} {
		var stdout, stderr strings.Builder
		code := Execute(
			context.Background(),
			tc.args,
			IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr},
			WithCWD(appRoot),
			WithEnvironmentFactory(func(*config.Layout) (environmentService, error) { return fake, nil }),
		)
		if code != 0 {
			t.Fatalf("%s exitCode = %d, want 0; stdout=%s stderr=%s", tc.name, code, stdout.String(), stderr.String())
		}
		events := parseNDJSON(t, stdout.String())
		if len(events) < 2 {
			t.Fatalf("%s events len = %d, want >= 2", tc.name, len(events))
		}
		caps, _ := events[0].object["capabilities"].([]any)
		foundCap := false
		for _, item := range caps {
			if item == string(protocol.CapabilityCandidateSolveV1) {
				foundCap = true
			}
		}
		if !foundCap {
			t.Fatalf("%s hello.capabilities = %v, want %s", tc.name, caps, protocol.CapabilityCandidateSolveV1)
		}
		if tc.wantStage != "candidate.verify" {
			item := "test.whl"
			if tc.wantStage == "candidate.solve" {
				item = "python.tar.gz"
			}
			found := false
			for _, event := range events {
				if eventString(event, "stage") == tc.wantStage && eventString(event, "item") == item && event.object["current"] == float64(20) && eventString(event, "source") == "aliyun" {
					found = true
				}
			}
			if !found {
				t.Errorf("missing candidate download progress: %s", stdout.String())
			}
		}
		last := events[len(events)-1]
		if got := eventString(last, "stage"); got != tc.wantStage {
			t.Errorf("%s result.stage = %q, want %q", tc.name, got, tc.wantStage)
		}
		if ok, _ := last.object["success"].(bool); !ok {
			t.Errorf("%s result.success = false, want true", tc.name)
		}
	}
}

func TestCandidateSolve_StagingBusy(t *testing.T) {
	requireCandidateTestPlatform(t)
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	locks, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer locks.Close()
	pending, err := locks.AcquireStaging(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Lease().Close()
	var stdout, stderr strings.Builder
	code := Execute(t.Context(), []string{"--app-root", root, "--output", "ndjson", "candidate", "solve", "--operation-id", "01K9T7C000A1B2C3D4E5F6G7H8"},
		IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}, WithCWD(root), WithEnvironmentFactory(func(*config.Layout) (environmentService, error) {
			return nil, errors.New("solve entered while staging is busy")
		}))
	events := parseNDJSON(t, stdout.String())
	last := events[len(events)-1]
	if code == 0 || eventString(last, "stage") != "candidate.solve" || !strings.Contains(stdout.String(), string(protocol.CodeMutationInProgress)) {
		t.Fatalf("expected solve staging conflict, got %d: %s", code, stdout.String())
	}
}

func TestCandidateCommands_InvalidOperationIDRejected(t *testing.T) {
	requireCandidateTestPlatform(t)
	t.Parallel()

	appRoot := t.TempDir()
	var stdout, stderr strings.Builder
	code := Execute(
		context.Background(),
		[]string{"--app-root", appRoot, "--output", "ndjson", "candidate", "solve", "--operation-id", "not-a-ulid"},
		IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr},
		WithCWD(appRoot),
	)
	if code != protocol.ExitCodeInvalidArgument {
		t.Fatalf("exitCode = %d, want %d; stdout=%s stderr=%s", code, protocol.ExitCodeInvalidArgument, stdout.String(), stderr.String())
	}
	events := parseNDJSON(t, stdout.String())
	last := events[len(events)-1]
	if got := eventString(last, "code"); got != string(protocol.CodeInvalidArgument) {
		t.Fatalf("result.code = %q, want INVALID_ARGUMENT", got)
	}
}

func TestCandidateCommands_UnsolvableMapsExitCodeAndNonRetryable(t *testing.T) {
	requireCandidateTestPlatform(t)
	t.Parallel()

	const opID = "01K9T7N000A1B2C3D4E5F6G7H8"
	appRoot := t.TempDir()
	fake := &fakeCandidateEnvironment{
		uvReady: true,
		solveFn: func(context.Context, uv.CandidateSolveRequest) (uv.CandidateSolveResult, error) {
			return uv.CandidateSolveResult{}, &commandError{
				code:    protocol.CodeDependencyUnsolvable,
				stage:   protocol.StageCandidateSolve,
				message: "全部包索引源均已查清，当前依赖组合无可行解",
				details: map[string]any{"outcome": "unsolvable"},
				cause:   errors.New("unsolvable"),
			}
		},
	}

	var stdout, stderr strings.Builder
	code := Execute(
		context.Background(),
		[]string{"--app-root", appRoot, "--output", "ndjson", "candidate", "solve", "--operation-id", opID},
		IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr},
		WithCWD(appRoot),
		WithEnvironmentFactory(func(*config.Layout) (environmentService, error) { return fake, nil }),
	)
	if code != protocol.ExitCodePreconditionFailed {
		t.Fatalf("exitCode = %d, want %d", code, protocol.ExitCodePreconditionFailed)
	}
	events := parseNDJSON(t, stdout.String())
	last := events[len(events)-1]
	if got := eventString(last, "code"); got != string(protocol.CodeDependencyUnsolvable) {
		t.Fatalf("result.code = %q, want DEPENDENCY_UNSOLVABLE", got)
	}
	if retryable, _ := last.object["retryable"].(bool); retryable {
		t.Fatalf("result.retryable = true, want false")
	}
}

func TestCandidateSolveContract(t *testing.T) {
	requireCandidateTestPlatform(t)
	contracttest.Register(t, "candidate solve", candidateContractRunner("candidate solve", "solve"))
}

func TestCandidatePrepareContract(t *testing.T) {
	requireCandidateTestPlatform(t)
	contracttest.Register(t, "candidate prepare", candidateContractRunner("candidate prepare", "prepare"))
}

func TestCandidateVerifyContract(t *testing.T) {
	requireCandidateTestPlatform(t)
	contracttest.Register(t, "candidate verify", candidateContractRunner("candidate verify", "verify"))
}

func candidateContractRunner(command, subcommand string) contracttest.Runner {
	return func(t *testing.T, terminal contracttest.Terminal) contracttest.Transcript {
		t.Helper()
		const opID = "01K9T7P000A1B2C3D4E5F6G7H8"
		root := t.TempDir()
		ctx := context.Background()
		wantExit := protocol.ExitCodeSuccess
		fake := &fakeCandidateEnvironment{
			uvReady: true,
			solveFn: func(context.Context, uv.CandidateSolveRequest) (uv.CandidateSolveResult, error) {
				return uv.CandidateSolveResult{OperationID: opID, Outcome: "solved", SelectedSource: "pypi", UVVersion: uv.FixedVersion, AttemptCount: 1}, nil
			},
			prepareFn: func(context.Context, uv.CandidatePrepareRequest) (uv.CandidatePrepareResult, error) {
				return uv.CandidatePrepareResult{OperationID: opID, SelectedSource: "pypi", CandidateDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}, nil
			},
			verifyFn: func(context.Context, uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error) {
				return uv.CandidateVerifyResult{OperationID: opID, Verified: true, SelectedSource: "pypi"}, nil
			},
		}
		factory := func(*config.Layout) (environmentService, error) { return fake, nil }
		switch terminal {
		case contracttest.TerminalSuccess:
		case contracttest.TerminalFailure:
			factory = func(*config.Layout) (environmentService, error) {
				return nil, errors.New("injected candidate contract failure")
			}
			definition, ok := protocol.LookupErrorDefinition(protocol.CodeInternalError)
			if !ok {
				t.Fatal("INTERNAL_ERROR definition is missing")
			}
			wantExit = definition.ExitCode
		case contracttest.TerminalCancelled:
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			ctx = cancelled
			wantExit = protocol.ExitCodeOperationCancelled
		default:
			t.Fatalf("unexpected terminal %q", terminal)
		}

		var stdout, stderr bytes.Buffer
		code := Execute(
			ctx,
			[]string{"--app-root", root, "--output", "ndjson", "candidate", subcommand, "--operation-id", opID},
			IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr},
			WithCWD(root),
			WithEnvironmentFactory(factory),
		)
		if code != wantExit {
			t.Errorf("%s exit code = %d, want %d; stderr=%q", command, code, wantExit, stderr.String())
		}
		return contracttest.Transcript{Stdout: stdout.Bytes()}
	}
}
