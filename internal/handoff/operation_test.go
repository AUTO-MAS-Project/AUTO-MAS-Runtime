package handoff

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
		put(t, filepath.Join(f.data, "config", "file"), "partial plugin load")
		for range 2 {
			r := f.success(t, "recover")
			checkText(t, filepath.Join(f.data, "config", "file"), "config")
			if r["dataRestored"] != true || r["recoveryResult"] != "restored_previous" {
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
	put(t, filepath.Join(f.data, "data", "history.db"), "index")
	_, err := f.run(t, "swap")
	requireCode(t, err, "BACKUP_REQUIRED")
	if err := os.Remove(filepath.Join(f.data, "data", "history.db")); err != nil {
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
	put(t, filepath.Join(f.data, "data", "last"), "late write")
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

func TestBothRevokedAfterPartialSwapCanReplan(t *testing.T) {
	for _, installed := range []bool{false, true} {
		f := setup(t)
		f.m.Kind = "same_sdk_hot_update"
		f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
		f.m.Target.TargetSourceCommit = initRepo(t, filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir), "target")
		f.m.ReplacedRevoked = true
		if err := os.MkdirAll(filepath.Dir(f.prev), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(f.l.VenvDir(), f.prev); err != nil {
			t.Fatal(err)
		}
		if installed {
			if err := os.Rename(f.cand, f.l.VenvDir()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(f.l.RepoDir(), filepath.Join(filepath.Dir(f.prev), "repo")); err != nil {
				t.Fatal(err)
			}
		}
		f.m.FailureEvidence.ExcludedVersions = map[string][]string{"pkg": {"1"}}
		for range 2 {
			r := f.success(t, "swap")
			if r["nextStage"] != "preparing" || r["previousParked"] != true {
				t.Fatal(r)
			}
			if _, err := os.Stat(f.l.VenvDir()); !os.IsNotExist(err) {
				t.Fatal("revoked environment still active", err)
			}
			checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
			checkText(t, filepath.Join(f.prev, "version"), "old")
			checkText(t, filepath.Join(f.cand, "version"), "new")
		}
	}
}

func TestRestoreBeforeMigrationAndBlockEarlySettle(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	put(t, filepath.Join(f.data, "config", "plugin_registry.yaml"), "early write")
	r := f.success(t, "recover")
	if _, err := os.Stat(filepath.Join(f.data, "config", "plugin_registry.yaml")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if r["recoveryResult"] != "retained_new_sdk_restored_data" || r["dataRestored"] != true {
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
	f.m.Backup.RestoreRequiredBeforeConfigLoad = true
	f.m.FailureEvidence.T02YanksStatus = "incomplete"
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

func TestRetainCleanMigrationRestoresEntireSnapshot(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	result := f.success(t, "recover")
	if result["dataRestored"] != true || result["recoveryResult"] != "retained_new_sdk_restored_data" {
		t.Fatal(result)
	}
	for _, dir := range []string{"config", "data", "history"} {
		checkText(t, filepath.Join(f.data, dir, "file"), dir)
	}
}

func TestRecoverInterruptedLifecycleBeforeSwap(t *testing.T) {
	f := setup(t)
	f.m.Backup.Executor = "python_online"
	f.m.Backup.Lifecycle = true
	f.m.Backup.VerifiedAtStop = "pending"
	f.m.Status = "needs_repair"
	f.m.Stage = "handoff_pending"
	if _, err := f.run(t, "discard-candidate"); err == nil {
		t.Fatal("discard after lifecycle decision")
	}
	f.m.Status = "in_progress"
	f.m.Stage = "swapping"
	put(t, filepath.Join(f.data, "config", "file"), "partial uninstall")
	if _, err := f.run(t, "swap"); err == nil {
		t.Fatal("swap without final receipt")
	}
	f.m.Stage = "rolling_back"
	result := f.success(t, "recover")
	if result["recoveryResult"] != "restored_previous" || result["dataRestored"] != true {
		t.Fatal(result)
	}
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}

func TestRollbackYankQueryIncompleteOnlyRestoresData(t *testing.T) {
	f := setup(t)
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	f.m.FailureEvidence.T02YanksStatus = "incomplete"
	put(t, filepath.Join(f.data, "config", "file"), "dirty")
	result := f.success(t, "recover")
	if result["recoveryResult"] != "retained_current" || result["dataRestored"] != true {
		t.Fatal(result)
	}
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
	f.m.FailureEvidence.T02YanksStatus = "ok"
	f.success(t, "recover")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
}

func TestOperationBackupRotation(t *testing.T) {
	f := setup(t)
	f.m.Stage, f.m.Status = "completed", "ready"
	paths := make(map[string]string)
	for i, suffix := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "9"} {
		prior := f.m
		prior.OperationID = opID[:25] + suffix
		var err error
		prior.Backup, err = oparchive.Backup(t.Context(), f.data, prior.OperationID, nil)
		if err != nil {
			t.Fatal(err)
		}
		prior.Backup.CompletedAt = time.Date(2025, 1, 1, i, 0, 0, 0, time.UTC).Format(time.RFC3339)
		switch suffix {
		case "0":
			prior.Stage, prior.Status = "rolling_back", "needs_repair"
		case "1":
			f.m.RetainedOperations = []string{prior.OperationID}
		case "2":
			f.m.RestoreBackupID = prior.OperationID
		case "3":
			prior.Status = "rolled_back"
		case "4":
			prior.Backup.Executor, prior.Backup.VerifiedAtStop = "python_online", "pending"
			prior.Status = "rolled_back"
		}
		paths[suffix] = filepath.Join(f.data, prior.Backup.ArchivePath)
		if suffix == "9" {
			put(t, paths[suffix], "changed")
		}
		b, err := json.Marshal(prior)
		if err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(f.l.OperationsDir(), "history", prior.OperationID+".json"), string(b))
	}
	unknown := filepath.Join(f.data, "backup", "AUTO-MAS-op-"+opID[:25]+"A.zip")
	put(t, unknown, "unknown")
	manual := filepath.Join(f.data, "backup", "AUTO-MAS-backup-user.zip")
	put(t, manual, "personal")
	f.m.Stage, f.m.Status = "backing_up", "in_progress"
	f.success(t, "backup-quiescent")
	for suffix, file := range paths {
		_, err := os.Stat(file)
		wantGone := suffix == "3" || suffix == "4" || suffix == "5"
		if wantGone && !errors.Is(err, os.ErrNotExist) || !wantGone && err != nil {
			t.Errorf("backup %s: %v, wantGone=%t", suffix, err, wantGone)
		}
	}
	checkText(t, manual, "personal")
	checkText(t, unknown, "unknown")
	checkText(t, paths["9"], "changed")
	f.success(t, "prune-backups")
	f.m.RetainedOperations = nil
	f.m.Stage, f.m.Status = "completed", "ready"
	f.success(t, "settle")
	if _, err := os.Stat(paths["6"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old restore point not retired: %v", err)
	}
	if err := oparchive.Verify(t.Context(), f.data, opID, f.m.Backup); err != nil {
		t.Fatal(err)
	}
}

// 独立压缩方法只透传字节，统计实际解压次数，不依赖耗时或文件缓存。
var registerProbe sync.Once
var decompressions atomic.Int32

func TestArchivePasses(t *testing.T) {
	const method = 50001
	registerProbe.Do(func() {
		zip.RegisterDecompressor(method, func(r io.Reader) io.ReadCloser {
			return io.NopCloser(&probeReader{Reader: r})
		})
	})
	for _, action := range []string{"recover", "retain", "legacy", "rotation", "stage-write", "invalid-status", "no-restore", "yanks", "invalid-plan"} {
		t.Run(action, func(t *testing.T) {
			f := setup(t)
			p := filepath.Join(f.data, f.m.Backup.ArchivePath)
			old, err := zip.OpenReader(p)
			if err != nil {
				t.Fatal(err)
			}
			comment := old.Comment
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			file, err := os.Create(p)
			if err != nil {
				t.Fatal(err)
			}
			h := sha256.New()
			z := zip.NewWriter(io.MultiWriter(file, h))
			z.RegisterCompressor(method, func(w io.Writer) (io.WriteCloser, error) { return probeWriter{w}, nil })
			if err := z.SetComment(comment); err != nil {
				t.Fatal(err)
			}
			for _, dir := range f.m.Backup.Directories {
				if _, err := z.Create(dir + "/"); err != nil {
					t.Fatal(err)
				}
				name := dir + "/file"
				if action == "stage-write" && dir == "data" {
					// 归档可读，但目标卷无法创建超长的单个文件名。
					name = dir + "/" + strings.Repeat("x", 256)
				}
				w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: method})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(w, dir); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(z.Close(), file.Close()); err != nil {
				t.Fatal(err)
			}
			f.m.Backup.ArchiveSHA256 = fmt.Sprintf("sha256:%x", h.Sum(nil))
			decompressions.Store(0)
			want := int32(0)
			switch action {
			case "invalid-status", "no-restore", "yanks", "invalid-plan":
				f.m.Stage = "rolling_back"
				wantCode := "INVALID_STAGE"
				switch action {
				case "invalid-status":
					f.m.Status = "needs_repair"
				case "no-restore":
					f.m.Backup.RestoreRequiredBeforeConfigLoad = false
				case "yanks":
					f.m.FailureEvidence.T02YanksStatus = "unknown"
					wantCode = "YANKS_INCOMPLETE"
				case "invalid-plan":
					if err := os.Rename(f.cand, f.cand+".gone"); err != nil {
						t.Fatal(err)
					}
					wantCode = "ENVIRONMENT_MISMATCH"
				}
				_, err := f.run(t, "recover")
				requireCode(t, err, wantCode)
			case "stage-write":
				f.m.Stage = "rolling_back"
				put(t, filepath.Join(f.data, "config/file"), "dirty")
				_, err := f.run(t, "recover")
				requireCode(t, err, "RESTORE_FAILED")
				var failure *Failure
				if !errors.As(err, &failure) || failure.Retryable {
					t.Fatalf("path too long should not be retryable: %v", err)
				}
				checkText(t, filepath.Join(f.data, "config/file"), "dirty")
				return
			case "recover", "retain":
				if action == "retain" {
					f.m.Kind = "full_upgrade"
				}
				f.m.Stage = "rolling_back"
				put(t, filepath.Join(f.data, "config/file"), "dirty")
				f.success(t, "recover")
				checkText(t, filepath.Join(f.data, "config/file"), "config")
				want = 2
			case "legacy":
				f.m.Backup.Executor = "python_online"
				f.m.Backup.VerifiedAtStop = "pending"
				r, err := oparchive.Backup(t.Context(), f.data, opID, &f.m.Backup)
				if err != nil || r.VerifiedAtStop != "reused" {
					t.Fatalf("reuse = %+v, %v", r, err)
				}
			case "rotation":
				f.m.Stage, f.m.Status = "completed", "ready"
				for _, suffix := range []string{"1", "2"} {
					prior := f.m
					prior.OperationID = opID[:25] + suffix
					prior.Backup, err = oparchive.Backup(t.Context(), f.data, prior.OperationID, nil)
					if err != nil {
						t.Fatal(err)
					}
					prior.Backup.CompletedAt = "2020-01-01T00:00:0" + suffix + "Z"
					b, err := json.Marshal(prior)
					if err != nil {
						t.Fatal(err)
					}
					put(t, filepath.Join(f.l.OperationsDir(), "history", prior.OperationID+".json"), string(b))
				}
				if got := rotateBackups(t.Context(), f.l, f.data, f.m)["removedBackups"]; got != 1 {
					t.Fatalf("removed = %v", got)
				}
			}
			if got := decompressions.Load(); got != want {
				t.Fatalf("decompressed %d entries, want %d", got, want)
			}
		})
	}
}

// 探测压缩方法会打开再关闭条目，首次读取才实际解压。
type probeReader struct {
	io.Reader
	started bool
}

func (r *probeReader) Read(p []byte) (int, error) {
	if !r.started {
		decompressions.Add(1)
		r.started = true
	}
	return r.Reader.Read(p)
}

type probeWriter struct{ io.Writer }

func (probeWriter) Close() error { return nil }

func TestRecoveryBeforeMove(t *testing.T) {
	f := setup(t)
	f.success(t, "swap")
	f.m.Stage = "rolling_back"
	put(t, filepath.Join(f.data, f.m.Backup.ArchivePath), "broken")
	put(t, filepath.Join(f.data, "config/file"), "live")
	_, err := f.run(t, "recover")
	requireCode(t, err, "BACKUP_INVALID")
	checkText(t, filepath.Join(f.data, "config/file"), "live")
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
	if paths, err := filepath.Glob(filepath.Join(f.data, ".operation-restore-*")); err != nil || len(paths) != 0 {
		t.Fatalf("restore residue = %v, %v", paths, err)
	}
}

func TestRestoreFailure_Cancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := restoreFailure(fmt.Errorf("%w: %w", oparchive.ErrRestoreWorkspace, cause))
		var failure *Failure
		if !errors.Is(err, cause) || errors.As(err, &failure) {
			t.Errorf("got %v, want cancellation without a handoff failure", err)
		}
	}
}

func TestEmptyDataUsesRequestedScope(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "history"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "history", "log"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if !emptyData(root, nil) || !emptyData(root, []string{"config", "data"}) || emptyData(root, []string{"config", "data", "history"}) || emptyData(root, []string{"unexpected"}) {
		t.Fatal("first run scope mismatch")
	}
}
