package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/oparchive"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

type audit struct{}

func (audit) RecordDeletion(context.Context, filesystem.DeleteAuditRecord) error { return nil }

const opID = "01K9T1B000A1B2C3D4E5F6G7H8"

type fixture struct {
	l                *config.Layout
	data, cand, prev string
	m                manifest
	verifyErr        error
}

func put(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}
func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	l, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{l: l, data: t.TempDir(), cand: filepath.Join(root, "runtime", "candidates", opID, "venv"), prev: filepath.Join(root, "runtime", "previous", opID, "venv")}
	m := &f.m
	m.SchemaVersion = 1
	m.HandoffProtocol = 1
	m.OperationID = opID
	m.Kind = "online_plugin_batch"
	m.ProcessHandoff.OldBackend = &struct {
		PID       uint32
		StartedAt time.Time
	}{2147483647, time.Now().UTC()}
	m.Target.AppVersion = "v1.1.0"
	m.Baseline.AppVersion = "v1.0.0"
	m.Baseline.SourceCommit = initRepo(t, l.RepoDir(), "baseline")
	m.Target.TargetSourceCommit = m.Baseline.SourceCommit
	m.Stage = "swapping"
	m.Status = "in_progress"
	m.Writer = "electron"
	m.FailureEvidence.ExcludedVersions = map[string][]string{}
	m.Candidate.VenvDir = "runtime/candidates/" + opID + "/venv"
	for _, dir := range []string{"config", "data", "history"} {
		put(t, filepath.Join(f.data, dir, "file"), dir)
	}
	put(t, filepath.Join(l.VenvDir(), "version"), "old")
	put(t, filepath.Join(f.cand, "version"), "new")
	testVenv(t, l.VenvDir(), "baseline interpreter")
	testVenv(t, f.cand, "candidate interpreter")
	put(t, filepath.Join(f.cand, uv.ManagedPluginsMarker), "")
	m.Baseline.EnvironmentDigest, err = uv.EnvironmentDigest(t.Context(), l, l.VenvDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Candidate.CandidateDigest, err = uv.EnvironmentDigest(t.Context(), l, f.cand, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Backup, err = oparchive.Backup(t.Context(), f.data, opID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *fixture) run(t *testing.T, act string) (map[string]any, error) {
	t.Helper()
	body, err := json.Marshal(f.m)
	if err != nil {
		t.Fatal(err)
	}
	put(t, manifestPath(f.l), string(body))
	return Run(t.Context(), f.l, f.data, opID, act, audit{}, func(ctx context.Context, req uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error) {
		m, err := load(ctx, f.l, req.OperationID)
		if err != nil {
			return uv.CandidateVerifyResult{}, err
		}
		if f.verifyErr != nil {
			return uv.CandidateVerifyResult{}, f.verifyErr
		}
		got, err := uv.EnvironmentDigest(ctx, f.l, req.VenvDir, nil)
		return uv.CandidateVerifyResult{
			Verified: got == req.ExpectedDigest, CandidateDigest: got,
			Wheels:             []uv.LockedWheelRecord{{Package: "pkg", Version: "1"}},
			TargetSourceCommit: m.Target.TargetSourceCommit, StagedSourceDir: m.Candidate.StagedSourceDir,
		}, err
	}, false)
}
func (f *fixture) success(t *testing.T, act string) map[string]any {
	t.Helper()
	r, e := f.run(t, act)
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func checkText(t *testing.T, path, want string) {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil || string(b) != want {
		t.Fatalf("%s=%q, %v, want %q", path, b, e, want)
	}
}
func TestLostResultAndResume(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		f := setup(t)
		if interrupted {
			if err := os.MkdirAll(filepath.Dir(f.prev), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(f.l.VenvDir(), f.prev); err != nil {
				t.Fatal(err)
			}
		}
		f.success(t, "swap")
		for range 2 {
			if r := f.success(t, "verify-takeover"); r["nextStage"] != "verifying_boot" {
				t.Fatal(r)
			}
			f.success(t, "swap")
		}
		checkText(t, filepath.Join(f.prev, "version"), "old")
		checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
		f.m.Stage = "rolling_back"
		for range 2 {
			r := f.success(t, "recover")
			if r["restoreManifest"] != manifestPath(f.l) {
				t.Fatal(r)
			}
		}
		checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
	}
}
func initRepo(t *testing.T, dir, label string) string {
	t.Helper()
	r, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(dir, "file"), label)
	tree, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tree.Add("file"); err != nil {
		t.Fatal(err)
	}
	sha, err := tree.Commit(label, &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@test.local", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return sha.String()
}
func TestPluginBatchUsesSourceHeadWithoutScanningWorktree(t *testing.T) {
	f := setup(t)
	put(t, filepath.Join(f.l.RepoDir(), "file"), "local checkout change")
	f.success(t, "swap")
}

func TestHotUpdatePartialPair(t *testing.T) {
	f := setup(t)
	f.m.Kind = "same_sdk_hot_update"
	f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"

	staged := filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir)
	f.m.Target.TargetSourceCommit = initRepo(t, staged, "target")
	put(t, filepath.Join(staged, "file"), "changed tracked source")
	_, err := f.run(t, "swap")
	requireCode(t, err, "ENVIRONMENT_MISMATCH")
	put(t, filepath.Join(staged, "file"), "target")
	put(t, filepath.Join(staged, "untracked"), "ignored by tracked verification")
	if e := os.MkdirAll(filepath.Dir(f.prev), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(f.l.VenvDir(), f.prev); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(f.cand, f.l.VenvDir()); e != nil {
		t.Fatal(e)
	}
	if r := f.success(t, "verify-takeover"); r["venvState"] != "installed" || r["sourceState"] != "pending" || r["nextStep"] != "resume_swap" {
		t.Fatal(r)
	}
	f.success(t, "swap")
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "target")
	f.m.Stage = "rolling_back"
	r := f.success(t, "recover")
	if r["skippedCommit"] != f.m.Target.TargetSourceCommit {
		t.Fatal(r)
	}
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}
func TestFullUpgradeRestoresDataKeepsEnvironment(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	put(t, filepath.Join(f.data, "backup", opID+".migration"), "started")
	put(t, filepath.Join(f.data, "config", "file"), "bad")
	r := f.success(t, "recover")
	if r["recoveryResult"] != "retained_new_sdk_restored_data" {
		t.Fatal(r)
	}
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
}
func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var f *Failure
	if !errors.As(err, &f) || f.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}
func TestExitGates(t *testing.T) {
	f := setup(t)
	s, e := lock.NewSet(t.Context(), f.l)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	owner, e := s.AcquireBackend(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.run(t, "swap")
	requireCode(t, e, "BACKEND_STILL_RUNNING")
	owner.Lease().Close()
	put(t, f.l.BackendStateFile(), "unsettled")
	_, e = f.run(t, "swap")
	requireCode(t, e, "BACKEND_EXIT_UNCONFIRMED")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}
func TestRevocationBothDirections(t *testing.T) {
	for _, previous := range []bool{false, true} {
		f := setup(t)
		if previous {
			f.success(t, "swap")
			f.m.Stage = "rolling_back"
		}
		f.m.FailureEvidence.ExcludedVersions = map[string][]string{"pkg": {"1.0.0"}}
		act := "swap"
		if previous {
			act = "recover"
		}
		r, e := f.run(t, act)
		if previous {
			if e != nil || r["recoveryResult"] != "retained_current" {
				t.Fatal(r, e)
			}
			checkText(t, filepath.Join(f.prev, "version"), "old")
		} else {
			requireCode(t, e, "VERSION_REVOKED")
		}
	}
}
func TestFirstRunExemptionRequiresEmptyUserData(t *testing.T) {
	f := setup(t)
	f.m.Kind = "first_run"
	f.m.ProcessHandoff.OldBackend = nil
	f.m.Backup = oparchive.Record{Executor: "none", VerifiedAtStop: "not_needed"}
	f.data = t.TempDir()
	if err := os.RemoveAll(f.l.VenvDir()); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.data, "history", "old.txt"), "old")
	_, err := f.run(t, "swap")
	requireCode(t, err, "BACKUP_REQUIRED")
	if err := os.Remove(filepath.Join(f.data, "history", "old.txt")); err != nil {
		t.Fatal(err)
	}
	f.success(t, "swap")
	f.success(t, "swap")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
	if _, err := os.Stat(f.prev); !os.IsNotExist(err) {
		t.Fatalf("unexpected previous: %v", err)
	}
}

func TestStartupDirectUpgradeAndCandidateDiscard(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.m.ProcessHandoff.OldBackend = nil
	f.m.Stage = "backing_up"
	f.success(t, "backup-quiescent")
	f.m.Status = "needs_repair"
	staged := filepath.Join(filepath.Dir(f.cand), "repo", "tracked")
	put(t, staged, "temporary")
	put(t, filepath.Join(filepath.Dir(f.cand), "tools", "tool"), "temporary")
	f.success(t, "discard-candidate")
	if _, err := os.Stat(filepath.Dir(f.cand)); !os.IsNotExist(err) {
		t.Fatalf("operation materials remain: %v", err)
	}
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
	if _, err := os.Stat(f.cand); !os.IsNotExist(err) {
		t.Fatalf("candidate remained: %v", err)
	}
	f.m.Stage = "swapping"
	_, err := f.run(t, "discard-candidate")
	requireCode(t, err, "INVALID_STAGE")
}

func TestRevocationBeforeAnyMoveCanReplan(t *testing.T) {
	f := setup(t)
	f.m.FailureEvidence.ExcludedVersions = map[string][]string{"pkg": {"1"}}
	_, err := f.run(t, "swap")
	requireCode(t, err, "VERSION_REVOKED")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}

func TestRevokedDuringInterruptedSwap(t *testing.T) {
	f := setup(t)
	f.success(t, "swap")
	f.m.FailureEvidence.ExcludedVersions = map[string][]string{"pkg": {"1"}}
	for range 2 {
		_, err := f.run(t, "swap")
		requireCode(t, err, "VERSION_REVOKED")
		// 候选与旧版本同时在排除集，保持阻断，禁止把旧目录换回。
		checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
		checkText(t, filepath.Join(f.prev, "version"), "old")
	}
}

func TestIdleLockWithoutProcessProof(t *testing.T) {
	f := setup(t)
	f.m.ProcessHandoff.OldBackend.PID = uint32(os.Getpid())
	_, err := f.run(t, "verify-takeover")
	requireCode(t, err, "BACKEND_STILL_RUNNING")
	f.m.ProcessHandoff.OldBackend = nil
	_, err = f.run(t, "verify-takeover")
	requireCode(t, err, "BACKEND_EXIT_UNCONFIRMED")
}

func TestQuiescentBackupRequiredAtSwap(t *testing.T) {
	f := setup(t)
	put(t, filepath.Join(f.data, "history", "last"), "late write")
	_, err := f.run(t, "swap")
	requireCode(t, err, "BACKUP_INVALID_BEFORE_SWAP")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}

func TestCorruptArchiveRejectedAfterPartialSwap(t *testing.T) {
	f := setup(t)
	if err := os.MkdirAll(filepath.Dir(f.prev), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.l.VenvDir(), f.prev); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.data, f.m.Backup.ArchivePath), "bad archive")
	_, err := f.run(t, "verify-takeover")
	requireCode(t, err, "BACKUP_INVALID")
	checkText(t, filepath.Join(f.prev, "version"), "old")
	checkText(t, filepath.Join(f.cand, "version"), "new")
}

type transientCandidateError struct{}

func (transientCandidateError) Error() string       { return "candidate probe unavailable" }
func (transientCandidateError) Code() protocol.Code { return protocol.CodeUVExecFailed }

func TestTransientCandidateVerificationKeepsRetryability(t *testing.T) {
	f := setup(t)
	f.verifyErr = transientCandidateError{}
	_, err := f.run(t, "swap")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != string(protocol.CodeUVExecFailed) || !failure.Retryable {
		t.Fatalf("expected retryable uv failure, got %v", err)
	}
}

func TestNonFirstRunCannotClaimBackupExemption(t *testing.T) {
	f := setup(t)
	f.m.Backup.Executor = "none"
	f.m.Backup.VerifiedAtStop = "reused"
	_, err := f.run(t, "swap")
	requireCode(t, err, "BACKUP_INVALID_BEFORE_SWAP")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}

func TestVerifyTakeoverRequiresPublishedRevisionBeforeBoot(t *testing.T) {
	f := setup(t)
	if err := os.MkdirAll(filepath.Dir(f.prev), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.l.VenvDir(), f.prev); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.cand, f.l.VenvDir()); err != nil {
		t.Fatal(err)
	}
	res := f.success(t, "verify-takeover")
	if res["nextStage"] != nil {
		t.Fatalf("expected verify-takeover to require swap when environment.json is missing, got %v", res["nextStage"])
	}
	swapped := f.success(t, "swap")
	if swapped["nextStage"] != "verifying_boot" {
		t.Fatalf("expected swap to publish revision and advance to verifying_boot, got %v", swapped["nextStage"])
	}
	res = f.success(t, "verify-takeover")
	if res["nextStage"] != "verifying_boot" {
		t.Fatalf("expected verify-takeover to advance after revision is published, got %v", res["nextStage"])
	}
}

func TestMutationLockConflictPreservesProtocolCode(t *testing.T) {
	f := setup(t)
	s, err := lock.NewSet(t.Context(), f.l)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner, err := s.AcquireMutation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Lease().Close()
	for _, act := range []string{"swap", "settle"} {
		_, err = f.run(t, act)
		var failure *Failure
		if !errors.As(err, &failure) || failure.Code != string(protocol.CodeMutationInProgress) || !failure.Retryable {
			t.Fatalf("%s: got %v, want retryable %s", act, err, protocol.CodeMutationInProgress)
		}
	}
}

func TestSettleRolledBackRemovesOnlyEmptyPrevious(t *testing.T) {
	for _, nonempty := range []bool{true, false} {
		f := setup(t)
		f.m.Stage = "completed"
		f.m.Status = "rolled_back"
		dir := filepath.Dir(f.prev)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if nonempty {
			put(t, filepath.Join(dir, "retained"), "old")
		}
		f.success(t, "settle")
		if nonempty {
			checkText(t, filepath.Join(dir, "retained"), "old")
		} else if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("empty previous left: %v", err)
		}
	}
}

func setupSourceOnly(t *testing.T) *fixture {
	t.Helper()
	f := setup(t)
	f.m.Kind = "same_sdk_hot_update"
	f.m.Target.AppVersion = f.m.Baseline.AppVersion
	f.m.Target.SDKVersion = "5.10.0b2"
	f.m.Baseline.SDKVersion = f.m.Target.SDKVersion
	f.m.Candidate.ReuseActiveVenv = true
	f.m.Candidate.VenvDir = ""
	f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
	f.m.FailureEvidence.T02YanksStatus = "ok"
	put(t, filepath.Join(f.l.VenvDir(), uv.ManagedPluginsMarker), "")
	var err error
	f.m.Baseline.EnvironmentDigest, err = uv.EnvironmentDigest(t.Context(), f.l, f.l.VenvDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Candidate.CandidateDigest = f.m.Baseline.EnvironmentDigest
	dir := filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir)
	initRepo(t, dir, "target")
	const name = "plugins/auto_mas_core/pyproject.toml"
	put(t, filepath.Join(dir, name), "[project]\nname='auto-mas-core'\nversion='5.10.0b2'\n")
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tree.Add(name); err != nil {
		t.Fatal(err)
	}
	sha, err := tree.Commit("core", &git.CommitOptions{Author: &object.Signature{Name: "test", Email: "test@test.local", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	f.m.Target.TargetSourceCommit = sha.String()
	return f
}

func TestHotUpdateSourceOnlyCancelled(t *testing.T) {
	f := setupSourceOnly(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := verifyReusedEnvironment(ctx, f.l, f.m, false)
	var failure *Failure
	if !errors.Is(err, context.Canceled) || errors.As(err, &failure) {
		t.Fatalf("got %v, want original cancellation", err)
	}
}

func interruptLegacySourceSwap(t *testing.T, f *fixture) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.prev), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.l.RepoDir(), filepath.Join(filepath.Dir(f.prev), "repo")); err != nil {
		t.Fatal(err)
	}
}

func TestLegacySourceOnlyRequiresReplanUnlessAlreadyMoved(t *testing.T) {
	f := setupSourceOnly(t)
	f.verifyErr = errors.New("unexpected candidate venv verification")
	before, err := os.Stat(f.l.VenvDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.run(t, "swap")
	requireCode(t, err, "CANDIDATE_INVALID")
	interruptLegacySourceSwap(t, f)
	for range 2 {
		r := f.success(t, "swap")
		if r["environmentDigest"] != f.m.Baseline.EnvironmentDigest || r["preservedPrevious"].(map[string]any)["venvDir"] != nil {
			t.Fatal(r)
		}
		checkText(t, filepath.Join(f.l.RepoDir(), "file"), "target")
	}
	f.m.Stage = "rolling_back"
	f.m.Backup.RestoreRequiredBeforeConfigLoad = true
	f.m.FailureEvidence.RestoreBeforeQuery = true
	put(t, filepath.Join(f.data, "config", "file"), "changed")
	r := f.success(t, "recover")
	if r["dataRestored"] != true || r["skippedCommit"] != f.m.Target.TargetSourceCommit {
		t.Fatal(r)
	}
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
	after, err := os.Stat(f.l.VenvDir())
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("source-only update replaced active environment")
	}
}

func TestHotUpdateSourceOnlyRejectsDrift(t *testing.T) {
	for _, key := range []string{"venv", "sdk", "yanks"} {
		t.Run(key, func(t *testing.T) {
			f := setupSourceOnly(t)
			switch key {
			case "venv":
				put(t, filepath.Join(f.l.VenvDir(), "pyvenv.cfg"), "version = 3.12.12\n")
			case "sdk":
				f.m.Target.SDKVersion = "5.10.0b3"
			case "yanks":
				f.m.FailureEvidence.T02YanksStatus = "yanked"
			}
			if _, err := f.run(t, "swap"); err == nil {
				t.Fatal("accepted drift")
			}
			checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
		})
	}
}

func TestRetainBeforeMigrationAndBlockEarlySettle(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	put(t, filepath.Join(f.data, "config", "file"), "untouched")
	r := f.success(t, "recover")
	checkText(t, filepath.Join(f.data, "config", "file"), "untouched")
	if r["recoveryResult"] != "retained_current" || r["dataRestored"] != false {
		t.Fatal(r)
	}
	f.m.Status = "needs_repair"
	f.m.FailureEvidence.RecoveryResult = "retained_new_sdk_restored_data"
	_, err := f.run(t, "settle")
	requireCode(t, err, "BUSINESS_NOT_READY")
	checkText(t, filepath.Join(f.prev, "version"), "old")
}

func TestYankedPreviousCannotBeRestoredOffline(t *testing.T) {
	f := setup(t)
	f.m.Kind = "same_sdk_hot_update"
	f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
	f.m.Target.TargetSourceCommit = initRepo(t, filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir), "target")
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	f.m.FailureEvidence.ExcludedVersions = map[string][]string{"pkg": {"1.0.0"}}
	f.m.FailureEvidence.RestoreBeforeQuery = true
	f.m.Backup.RestoreRequiredBeforeConfigLoad = true
	f.m.FailureEvidence.T02YanksStatus = "incomplete"
	put(t, filepath.Join(f.data, "backup", opID+".migration"), "started")
	put(t, filepath.Join(f.data, "config", "file"), "dirty")
	r := f.success(t, "recover")
	if r["recoveryResult"] != "retained_current" || r["dataRestored"] != true {
		t.Fatal(r)
	}
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "target")
	checkText(t, filepath.Join(f.prev, "version"), "old")
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
}

func TestRestoreVerifiedHistoryOnly(t *testing.T) {
	f := setup(t)
	f.m.Kind = "existing_install_repair"
	f.m.Stage = "verifying_boot"
	f.m.Status = "needs_repair"
	if r := f.success(t, "latest-backup"); r["backup"] != nil {
		t.Fatal(r)
	}
	prior := f.m
	prior.OperationID = "01K9T1B000A1B2C3D4E5F6G7H9"
	prior.Stage = "completed"
	prior.Status = "ready"
	var err error
	prior.Backup, err = oparchive.Backup(t.Context(), f.data, prior.OperationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.l.OperationsDir(), "history", prior.OperationID+".json"), string(b))
	r := f.success(t, "latest-backup")
	if r["backup"].(oparchive.Record).BackupID != prior.OperationID {
		t.Fatal(r)
	}
	f.m.RestoreBackupID = prior.OperationID
	f.m.RestoreBackupSHA256 = prior.Backup.ArchiveSHA256
	put(t, filepath.Join(f.data, "config", "file"), "failed")
	f.success(t, "restore-backup")
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
	put(t, filepath.Join(f.data, prior.Backup.ArchivePath), "corrupt")
	if r := f.success(t, "latest-backup"); r["backup"] != nil {
		t.Fatal(r)
	}
	_, err = f.run(t, "restore-backup")
	requireCode(t, err, "BACKUP_INVALID")
}

func TestRetainedPreviousOnlyRemovedOnSuccessfulRepair(t *testing.T) {
	f := setup(t)
	prior := f.m
	prior.OperationID = "01K9T1B000A1B2C3D4E5F6G7H9"
	prior.Kind = "full_upgrade"
	prior.Stage = "rolling_back"
	prior.Status = "needs_repair"
	prior.FailureEvidence.RecoveryResult = "retained_current"
	b, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.l.OperationsDir(), "history", prior.OperationID+".json"), string(b))
	copy := filepath.Join(f.l.AppRoot(), "runtime", "previous", prior.OperationID, "venv", "version")
	put(t, copy, "pre-upgrade")
	f.m.RetainedOperations = []string{prior.OperationID}
	f.m.Stage = "preparing"
	_, err = f.run(t, "settle")
	requireCode(t, err, "BUSINESS_NOT_READY")
	checkText(t, copy, "pre-upgrade")
	f.m.Stage = "completed"
	f.m.Status = "ready"
	f.success(t, "settle")
	if _, err = os.Stat(copy); !os.IsNotExist(err) {
		t.Fatalf("old environment was not cleaned: %v", err)
	}
	f.success(t, "settle")
}

func TestRetainCleanMigrationDoesNotReplaceData(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	put(t, filepath.Join(f.data, "backup", opID+".migration"), "started")
	before, err := os.Stat(filepath.Join(f.data, "data", "file"))
	if err != nil {
		t.Fatal(err)
	}
	result := f.success(t, "recover")
	after, err := os.Stat(filepath.Join(f.data, "data", "file"))
	if err != nil || !os.SameFile(before, after) || result["dataRestored"] != false {
		t.Fatal(result, err)
	}
}
