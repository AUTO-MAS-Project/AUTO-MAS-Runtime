package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
		if r := f.success(t, "verify-takeover"); r["swapUnstarted"] != !interrupted {
			t.Fatalf("interrupted=%v: %+v", interrupted, r)
		}
		f.success(t, "swap")
		for range 2 {
			if r := f.success(t, "verify-takeover"); r["swapUnstarted"] != false || r["nextStage"] != "verifying_boot" {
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
func TestDiscardCandidateKeepsRepairEvidenceAndPreviousEnvironment(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.m.Status = "needs_repair"
	put(t, filepath.Join(f.prev, "version"), "previous")
	for _, stage := range []string{"handoff_pending", "swapping", "verifying_boot", "rolling_back"} {
		f.m.Stage = stage
		_, err := f.run(t, "discard-candidate")
		requireCode(t, err, "INVALID_STAGE")
		checkText(t, filepath.Join(f.cand, "version"), "new")
	}

	f.m.Stage = "preparing"
	installMarker := filepath.Join(f.l.AppRoot(), ".auto-mas-installing")
	put(t, installMarker, "{}")
	_, err := f.run(t, "discard-candidate")
	requireCode(t, err, "INSTALLATION_UNCONFIRMED")
	checkText(t, filepath.Join(f.cand, "version"), "new")
	if err := os.Remove(installMarker); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if result := f.success(t, "discard-candidate"); result["cleanupPending"] != false {
			t.Fatal(result)
		}
	}
	if _, err := os.Stat(f.cand); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate still exists: %v", err)
	}
	body, err := json.Marshal(f.m)
	if err != nil {
		t.Fatal(err)
	}
	checkText(t, manifestPath(f.l), string(body))
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
	checkText(t, filepath.Join(f.prev, "version"), "previous")
	checkText(t, filepath.Join(f.data, "config", "file"), "config")
}

func TestInstallerMarkerBlocksHandoffCommands(t *testing.T) {
	f := setup(t)
	put(t, filepath.Join(f.l.AppRoot(), ".auto-mas-installing"), "{}")

	for _, action := range []string{"verify-takeover", "backup-quiescent", "swap", "recover", "settle"} {
		t.Run(action, func(t *testing.T) {
			_, err := f.run(t, action)
			requireCode(t, err, "INSTALLATION_UNCONFIRMED")
		})
	}
	checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
	checkText(t, filepath.Join(f.cand, "version"), "new")
}

func TestHotUpdateSettlementRequiresActiveTarget(t *testing.T) {
	f := setup(t)
	f.m.Kind = "same_sdk_hot_update"
	f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
	staged := filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir)
	f.m.Target.TargetSourceCommit = initRepo(t, staged, "target")
	f.success(t, "swap")
	f.m.Stage = "completed"
	f.m.Status = "ready"

	target := f.m.Target.TargetSourceCommit
	f.m.Target.TargetSourceCommit = f.m.Baseline.SourceCommit
	_, err := f.run(t, "settle")
	requireCode(t, err, "ENVIRONMENT_MISMATCH")
	checkText(t, filepath.Join(f.prev, "version"), "old")

	f.m.Target.TargetSourceCommit = target
	if result := f.success(t, "settle"); result["cleanupPending"] != false {
		t.Fatal(result)
	}
	if _, err := os.Stat(f.prev); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("previous environment still exists: %v", err)
	}
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "target")
}

func TestOfflineRecoveryBeforeRevocationCheck(t *testing.T) {
	for _, kind := range []string{"same_sdk_hot_update", "existing_install_repair", "online_plugin_batch"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			m := &f.m
			m.Kind = kind
			m.Baseline.AppVersion = m.Target.AppVersion
			m.Baseline.SDKVersion, m.Target.SDKVersion = "1.1.0", "1.1.0"
			if kind == "same_sdk_hot_update" {
				m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
				m.Target.TargetSourceCommit = initRepo(t, filepath.Join(f.l.AppRoot(), m.Candidate.StagedSourceDir), "target")
			}
			f.success(t, "swap")
			m.Stage = "rolling_back"
			m.FailureEvidence.T02YanksStatus = "incomplete"
			m.FailureEvidence.ExcludedVersions = map[string][]string{"pkg": {"1.0.0"}}
			_, err := f.run(t, "recover")
			requireCode(t, err, "YANKS_INCOMPLETE")
			checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")

			m.FailureEvidence.RollbackYanksStatus = "pending"
			m.Status = "needs_repair"
			_, err = f.run(t, "recover")
			requireCode(t, err, "INVALID_STAGE")
			m.Status = "in_progress"
			digest := m.Baseline.EnvironmentDigest
			m.Baseline.EnvironmentDigest = m.Candidate.CandidateDigest
			_, err = f.run(t, "verify-takeover")
			requireCode(t, err, "ENVIRONMENT_MISMATCH")
			_, err = f.run(t, "recover")
			requireCode(t, err, "ENVIRONMENT_MISMATCH")
			checkText(t, filepath.Join(f.l.VenvDir(), "version"), "new")
			m.Baseline.EnvironmentDigest = digest
			for _, dir := range []string{"config", "data", "history"} {
				put(t, filepath.Join(f.data, dir, "file"), "changed by new backend")
			}
			for attempt := range 2 {
				before := f.success(t, "verify-takeover")
				if attempt == 0 && kind == "same_sdk_hot_update" &&
					(before["sourceDir"] != "runtime/previous/"+opID+"/repo" || before["venvDir"] != "runtime/previous/"+opID+"/venv") {
					t.Fatalf("rollback verification must locate the previous pair: %+v", before)
				}
				r := f.success(t, "recover")
				if r["recoveryResult"] != "restored_previous" || r["restoreManifest"] != manifestPath(f.l) ||
					r["dataRestored"] != true ||
					(kind == "same_sdk_hot_update" && r["skippedCommit"] != m.Target.TargetSourceCommit) {
					t.Fatal(r)
				}
			}
			checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
			checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
			if hasActivatedRevision(t.Context(), f.l, m.Baseline.AppVersion, m.Baseline.SourceCommit) {
				t.Fatal("offline restore must not publish ready-to-start revision before yanks verification")
			}
			for _, dir := range []string{"config", "data", "history"} {
				checkText(t, filepath.Join(f.data, dir, "file"), dir)
			}
			m.FailureEvidence.RollbackYanksStatus = ""
			m.FailureEvidence.T02YanksStatus = "yanked"
			_, err = f.run(t, "recover")
			requireCode(t, err, "VERSION_REVOKED")
			if hasActivatedRevision(t.Context(), f.l, m.Baseline.AppVersion, m.Baseline.SourceCommit) {
				t.Fatal("revoked rollback environment must not publish ready-to-start revision")
			}
			m.FailureEvidence.T02YanksStatus = "ok"
			m.FailureEvidence.ExcludedVersions = map[string][]string{}
			f.success(t, "recover")
			if !hasActivatedRevision(t.Context(), f.l, m.Baseline.AppVersion, m.Baseline.SourceCommit) {
				t.Fatal("verified rollback recovery must publish ready-to-start revision")
			}
		})
	}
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

func TestDirectInstallationRequiresReceiptAndRestoresDataAfterSwap(t *testing.T) {
	f := setup(t)
	f.m.Kind = "full_upgrade"
	f.m.Stage = "backing_up"
	f.m.Target.OriginAppVersion = f.m.Baseline.AppVersion
	f.m.ProcessHandoff.OldBackend = nil
	f.m.InstallationReceiptSHA256 = strings.Repeat("f", 64)
	f.m.Candidate.StagedSourceDir = "runtime/candidates/" + opID + "/repo"
	f.m.Target.TargetSourceCommit = initRepo(t, filepath.Join(f.l.AppRoot(), f.m.Candidate.StagedSourceDir), "new source")
	_, err := f.run(t, "verify-takeover")
	requireCode(t, err, "BACKEND_EXIT_UNCONFIRMED")
	put(t, filepath.Join(f.l.AppRoot(), ".auto-mas-version"), "1.1.0\r\n"+f.m.InstallationReceiptSHA256)
	f.success(t, "verify-takeover")
	f.m.Stage = "swapping"
	f.success(t, "swap")
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "new source")
	f.m.Stage = "rolling_back"
	for _, dir := range []string{"config", "data", "history"} {
		put(t, filepath.Join(f.data, dir, "file"), "changed by first boot")
	}
	result := f.success(t, "recover")
	if result["recoveryResult"] != "retained_new_sdk_restored_data" {
		t.Fatal(result)
	}
	for _, dir := range []string{"config", "data", "history"} {
		checkText(t, filepath.Join(f.data, dir, "file"), dir)
	}
	checkText(t, filepath.Join(f.l.RepoDir(), "file"), "new source")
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
		if !previous {
			if r := f.success(t, "verify-takeover"); r["swapUnstarted"] != true {
				t.Fatalf("read-only verify-takeover must report swapUnstarted even with prior exclusions: %+v", r)
			}
		}
		act := "swap"
		if previous {
			act = "recover"
		}
		_, e := f.run(t, act)
		requireCode(t, e, "VERSION_REVOKED")
	}
}
func TestSeedSourceReplacesOnlyVerifiedFirstRun(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		f := setup(t)
		f.m.Kind, f.m.Stage = "first_run", "preparing"
		staged := filepath.Join(filepath.Dir(f.cand), "repo")
		previous := filepath.Join(filepath.Dir(f.prev), "repo")
		f.m.Target.TargetSourceCommit = initRepo(t, staged, "replacement")
		_, err := f.run(t, "seed-source")
		requireCode(t, err, "ENVIRONMENT_MISMATCH")
		if err := os.Rename(f.l.VenvDir(), filepath.Join(f.l.AppRoot(), "test-venv")); err != nil {
			t.Fatal(err)
		}
		original := f.m.Baseline.SourceCommit
		f.m.Baseline.SourceCommit = strings.Repeat("f", 40)
		_, err = f.run(t, "seed-source")
		requireCode(t, err, "ENVIRONMENT_MISMATCH")
		f.m.Baseline.SourceCommit = original
		put(t, filepath.Join(staged, "file"), "changed")
		_, err = f.run(t, "seed-source")
		requireCode(t, err, "CANDIDATE_INVALID")
		checkText(t, filepath.Join(f.l.RepoDir(), "file"), "baseline")
		put(t, filepath.Join(staged, "file"), "replacement")
		if interrupted {
			if err := os.MkdirAll(filepath.Dir(previous), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(f.l.RepoDir(), previous); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if r := f.success(t, "seed-source"); r["sourceCommit"] != f.m.Target.TargetSourceCommit {
				t.Fatal(r)
			}
			checkText(t, filepath.Join(f.l.RepoDir(), "file"), "replacement")
			checkText(t, filepath.Join(previous, "file"), "baseline")
		}
		if !interrupted {
			f.m.Baseline.SourceCommit = f.m.Target.TargetSourceCommit
			initRepo(t, staged, "replacement")
			if r := f.success(t, "seed-source"); r["sourceCommit"] != f.m.Target.TargetSourceCommit {
				t.Fatal(r)
			}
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
	candidate, ok := res["candidateVerification"].(map[string]any)
	if !ok || candidate["venvDir"] != relativeDirectory(f.l, f.l.VenvDir()) ||
		candidate["candidateDigest"] != f.m.Candidate.CandidateDigest {
		t.Fatalf("expected verification receipt for the already moved candidate: %+v", res)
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
