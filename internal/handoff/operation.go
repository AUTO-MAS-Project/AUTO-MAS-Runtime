package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"syscall"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/oparchive"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

type Failure struct {
	Code      string
	Retryable bool
	cause     error
}

func (e *Failure) Error() string                    { return fmt.Sprintf("%s: %v", e.Code, e.cause) }
func (e *Failure) Unwrap() error                    { return e.cause }
func fail(code string, retry bool, err error) error { return &Failure{code, retry, err} }

type manifest struct {
	SchemaVersion, HandoffProtocol           int
	OperationID, Kind, Stage, Status, Writer string
	Baseline                                 struct{ AppVersion, EnvironmentDigest, SourceCommit string }
	Candidate                                struct{ VenvDir, StagedSourceDir, CandidateDigest string }
	Target                                   struct{ AppVersion, TargetSourceCommit string }
	Backup                                   oparchive.Record
	FailureEvidence                          struct {
		ExcludedVersions map[string][]string
		T02YanksStatus   string
	}
	ProcessHandoff struct {
		OldBackend *struct {
			PID       uint32
			StartedAt time.Time
		}
	}
}

func load(ctx context.Context, l *config.Layout, id string) (manifest, error) {
	var m manifest
	data, err := filesystem.ReadExternalFile(ctx, manifestPath(l), filesystem.MaxStateFileBytes)
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if m.OperationID != id || m.Writer != "electron" || m.HandoffProtocol != 1 || m.SchemaVersion != 1 {
		return m, errors.New("invalid operation manifest")
	}
	switch m.Kind {
	case "first_run", "existing_install_repair", "online_plugin_batch", "same_sdk_hot_update", "full_upgrade":
	default:
		return m, errors.New("unknown operation kind")
	}
	switch m.Stage {
	case "preparing", "draining_and_preparing", "backing_up", "handoff_pending", "swapping", "verifying_boot", "rolling_back", "completed":
	default:
		return m, errors.New("unknown operation stage")
	}
	switch m.Status {
	case "in_progress", "waiting_handoff", "ready", "needs_repair", "rolled_back", "cancelled":
	default:
		return m, errors.New("unknown operation status")
	}
	if m.FailureEvidence.ExcludedVersions == nil {
		return m, errors.New("missing revocation exclusion set")
	}
	return m, nil
}
func manifestPath(l *config.Layout) string {
	return filepath.Join(l.AppRoot(), "runtime-state", "operations", "active.json")
}
func confirmExit(ctx context.Context, l *config.Layout, m manifest) error {
	store, err := state.NewStore(ctx, l)
	if err != nil {
		return fail("BACKEND_EXIT_UNCONFIRMED", true, err)
	}
	_, readErr := store.ReadTransaction(ctx, state.TransactionBackend)
	closeErr := store.Close()
	if !errors.Is(readErr, state.ErrNotFound) || closeErr != nil {
		if readErr == nil {
			readErr = errors.New("unsettled backend supervisor state")
		}
		return fail("BACKEND_EXIT_UNCONFIRMED", true, errors.Join(readErr, closeErr))
	}
	old := m.ProcessHandoff.OldBackend
	if old == nil {
		if m.Kind == "first_run" || m.Kind == "existing_install_repair" {
			return nil
		}
		return fail("BACKEND_EXIT_UNCONFIRMED", true, errors.New("missing previous process identity"))
	}
	if old.PID == 0 || old.StartedAt.IsZero() {
		return fail("BACKEND_EXIT_UNCONFIRMED", true, errors.New("invalid backend identity"))
	}
	probe := state.NewSystemPIDProbe()
	alive, err := probe.Alive(ctx, old.PID)
	if err != nil {
		return fail("BACKEND_EXIT_UNCONFIRMED", true, err)
	}
	if !alive {
		return nil
	}
	created, err := probe.CreatedAt(ctx, old.PID)
	if err != nil {
		return fail("BACKEND_EXIT_UNCONFIRMED", true, err)
	}
	// A pid created strictly after the recorded start (allowing millisecond transport precision) was recycled.
	if created.Truncate(time.Millisecond).After(old.StartedAt.Truncate(time.Millisecond)) {
		return nil
	}
	return fail("BACKEND_STILL_RUNNING", true, errors.New("recorded backend is running"))
}

type VerifyCandidate func(context.Context, uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error)

func Run(ctx context.Context, l *config.Layout, dataRoot, id, action string, auditor filesystem.Auditor, verifyCandidate VerifyCandidate, offline bool) (result map[string]any, err error) {
	if !protocol.ValidOperationID(id) {
		return nil, fail("INVALID_OPERATION", false, errors.New("invalid operationId"))
	}
	if dataRoot == "" {
		dataRoot = l.AppRoot()
	}
	if !filepath.IsAbs(dataRoot) {
		return nil, fail("INVALID_OPERATION", false, errors.New("data-root must be absolute"))
	}
	set, err := lock.NewSet(ctx, l)
	if err != nil {
		return nil, fail("BACKEND_EXIT_UNCONFIRMED", true, err)
	}
	defer func() { err = errors.Join(err, set.Close()) }()
	var lease lock.AcquisitionResult
	if action == "settle" {
		lease, err = set.AcquireStaging(ctx)
	} else {
		lease, err = set.AcquireMutation(ctx)
	}
	if err != nil {
		var conflict *lock.ConflictError
		if errors.As(err, &conflict) && conflict.Kind == lock.KindBackend {
			return nil, fail("BACKEND_STILL_RUNNING", true, err)
		}
		return nil, fail("MUTATION_LOCK_UNAVAILABLE", true, err)
	}
	defer func() { err = errors.Join(err, lease.Lease().Close()) }()
	m, err := load(ctx, l, id)
	if err != nil {
		return nil, fail("INVALID_OPERATION", false, err)
	}
	if action == "settle" {
		return settle(ctx, l, dataRoot, m, auditor)
	}
	if err = confirmExit(ctx, l, m); err != nil {
		return nil, err
	}
	result = map[string]any{"oldBackendExited": true}
	if action == "verify-takeover" && m.Stage != "swapping" {
		return result, nil
	}
	first := m.Kind == "first_run"
	if action == "backup-quiescent" {
		return backup(ctx, l, dataRoot, m, result)
	}
	rollback := action == "recover"
	if rollback && m.Stage != "rolling_back" || !rollback && m.Stage != "swapping" {
		return nil, fail("INVALID_STAGE", false, errors.New("incorrect operation stage"))
	}
	if first && m.Backup.Executor == "none" {
		if rollback || m.Backup.VerifiedAtStop != "not_needed" || !emptyData(dataRoot) {
			return nil, fail("BACKUP_REQUIRED", false, errors.New("invalid first_run exemption"))
		}
	} else {
		switch m.Backup.VerifiedAtStop {
		case "created_quiescent", "reused", "rebacked_up":
		default:
			return nil, fail("BACKUP_REQUIRED", false, errors.New("backup not verified at stop"))
		}
		if rollback {
			if err := oparchive.Verify(dataRoot, id, m.Backup); err != nil {
				return nil, fail("BACKUP_INVALID", false, err)
			}
		}
	}
	if rollback && m.Kind == "full_upgrade" {
		if err := oparchive.Restore(ctx, l, dataRoot, id, m.Backup, auditor); err != nil {
			var cleanup *oparchive.CleanupPending
			if !errors.As(err, &cleanup) {
				return nil, fail("RESTORE_FAILED", true, err)
			}
			result["cleanupPending"] = true
		}
		result["recoveryResult"] = "retained_new_sdk_restored_data"
		return result, nil
	}
	switch m.FailureEvidence.T02YanksStatus {
	case "", "ok", "yanked":
	default:
		return nil, fail("YANKS_INCOMPLETE", true, errors.New("revocation query incomplete"))
	}
	return activate(ctx, l, m, action, auditor, result, verifyCandidate, offline, dataRoot)
}

func activate(ctx context.Context, l *config.Layout, m manifest, action string, auditor filesystem.Auditor, result map[string]any, verifyCandidate VerifyCandidate, offline bool, dataRoot string) (map[string]any, error) {
	id := m.OperationID
	first := m.Kind == "first_run"
	rollback := action == "recover"
	rel := "runtime/candidates/" + id + "/"
	if m.Candidate.VenvDir != rel+"venv" {
		return nil, fail("CANDIDATE_INVALID", false, errors.New("unexpected candidate venv path"))
	}
	previous := "runtime/previous/" + id + "/"
	components := []component{{l.VenvDir(), filepath.Join(l.AppRoot(), rel, "venv"), filepath.Join(l.AppRoot(), previous, "venv"), m.Baseline.EnvironmentDigest, m.Candidate.CandidateDigest, false}}
	var sourceDir any
	if m.Kind == "same_sdk_hot_update" || m.Candidate.StagedSourceDir != "" {
		if m.Candidate.StagedSourceDir != rel+"repo" || !commit.MatchString(m.Target.TargetSourceCommit) || (!first && !commit.MatchString(m.Baseline.SourceCommit)) {
			return nil, fail("CANDIDATE_INVALID", false, errors.New("invalid source checkout specification"))
		}
		sourceDir = previous + "repo"
		components = append(components, component{l.RepoDir(), filepath.Join(l.AppRoot(), rel, "repo"), filepath.Join(l.AppRoot(), previous, "repo"), m.Baseline.SourceCommit, m.Target.TargetSourceCommit, true})
	}
	version, revision := m.Target.AppVersion, m.Target.TargetSourceCommit
	if rollback {
		version, revision = m.Baseline.AppVersion, m.Baseline.SourceCommit
	}
	if !commit.MatchString(revision) || state.ValidateProductVersion(version) != nil {
		return nil, fail("CANDIDATE_INVALID", false, errors.New("invalid boot revision"))
	}
	if sourceDir == nil {
		if err := checkSourceHead(l.RepoDir(), revision); err != nil {
			return nil, fail("ENVIRONMENT_MISMATCH", false, err)
		}
	}
	sourceActivated := false
	if !rollback && sourceDir != nil {
		staged, err := filesystem.InspectManagedDirectory(ctx, l, components[1].candidate)
		if err != nil {
			return nil, fail("CANDIDATE_INVALID", false, err)
		}
		sourceActivated = !staged.Exists
	}
	var moves []move
	unstarted := true
	for _, c := range components {
		checkCandidate := func(path string) error {
			if c.repo {
				return c.check(ctx, l, path, c.newID, nil)
			}
			if !digest.MatchString(c.newID) {
				return fail("CANDIDATE_INVALID", false, errors.New("missing or invalid candidate digest"))
			}
			marked, err := uv.HasManagedPluginsMarker(path)
			if occupied(err) {
				return fail("DIRECTORY_OCCUPIED", true, err)
			}
			if err != nil || !marked {
				return fail("CANDIDATE_INVALID", false, errors.Join(errors.New("candidate plugins marker missing or invalid"), err))
			}
			verified, err := verifyCandidate(ctx, uv.CandidateVerifyRequest{
				OperationID: id, VenvDir: path, ExpectedDigest: c.newID,
				Offline: offline, SourceActivated: sourceActivated,
			})
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if occupied(err) {
					return fail("DIRECTORY_OCCUPIED", true, err)
				}
				var coded interface{ Code() protocol.Code }
				if errors.As(err, &coded) {
					code := coded.Code()
					if code == protocol.CodeCandidateVerifyFailed || code == protocol.CodeInvalidArgument {
						return fail("CANDIDATE_INVALID", false, err)
					}
					if def, ok := protocol.LookupErrorDefinition(code); ok {
						return fail(string(code), def.Retryable, err)
					}
				}
				return fail("HANDOFF_FAILED", true, err)
			}
			if !verified.Verified || verified.CandidateDigest != c.newID ||
				verified.TargetSourceCommit != m.Target.TargetSourceCommit ||
				verified.StagedSourceDir != m.Candidate.StagedSourceDir {
				return fail("CANDIDATE_INVALID", false, errors.New("verified candidate does not match operation manifest"))
			}
			for _, wheel := range verified.Wheels {
				if err := uv.CheckExcludedVersion(wheel.Package, wheel.Version, m.FailureEvidence.ExcludedVersions); err != nil {
					if errors.Is(err, uv.ErrVersionRevoked) {
						return fail("VERSION_REVOKED", false, err)
					}
					return fail("CANDIDATE_INVALID", false, err)
				}
			}
			return nil
		}
		plan, e := c.plan(ctx, l, first, rollback, m.FailureEvidence.ExcludedVersions, checkCandidate)
		if e != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if occupied(e) {
				return nil, fail("DIRECTORY_OCCUPIED", true, e)
			}
			var failure *Failure
			if errors.As(e, &failure) {
				return nil, e
			}
			return nil, fail("ENVIRONMENT_MISMATCH", false, e)
		}
		if len(plan) != 2 && !(first && len(plan) == 1) {
			unstarted = false
		}
		moves = append(moves, plan...)
	}
	if !rollback && !(first && m.Backup.Executor == "none") {
		var err error
		if unstarted {
			err = oparchive.VerifyAtStop(ctx, dataRoot, id, m.Backup)
		} else {
			err = oparchive.Verify(dataRoot, id, m.Backup)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if unstarted {
				return nil, fail("BACKUP_INVALID_BEFORE_SWAP", true, err)
			}
			return nil, fail("BACKUP_INVALID", false, err)
		}
	}
	if action == "verify-takeover" {
		if len(moves) > 0 || !hasActivatedRevision(ctx, l, version, revision) {
			return result, nil
		}
	}
	op, e := filesystem.New(ctx, l, auditor)
	if e != nil {
		return nil, e
	}
	for _, move := range moves {
		parent, e := filesystem.EnsureManagedDirectory(ctx, l, filepath.Dir(move.dst))
		if e != nil {
			return nil, e
		}
		if e = parent.Close(); e != nil {
			return nil, e
		}
		_, e = op.AtomicRename(ctx, filesystem.RenameRequest{Kind: filesystem.RenameHandoff, Source: move.src, Destination: move.dst, OperationID: id, Reason: "operation-handoff", ExpectedSourceIdentity: move.identity})
		if e != nil {
			var fe *filesystem.Error
			if errors.As(e, &fe) && fe.Code() == protocol.CodeDirectoryOccupied {
				return nil, fail("DIRECTORY_OCCUPIED", true, e)
			}
			return nil, fail("RENAME_FAILED", true, e)
		}
	}
	if action != "verify-takeover" {
		if e := state.PublishActivatedRevision(ctx, l, version, revision); e != nil {
			return nil, fail("ENVIRONMENT_STATE_FAILED", true, e)
		}
	}
	if rollback {
		result["recoveryResult"] = "restored_previous"
		result["restoreManifest"] = manifestPath(l)
		if m.Kind == "same_sdk_hot_update" {
			result["skippedCommit"] = m.Target.TargetSourceCommit
		}
	} else {
		result["nextStage"] = "verifying_boot"
		if !first {
			result["preservedPrevious"] = map[string]any{"venvDir": previous + "venv", "sourceDir": sourceDir, "capturedAt": time.Now().UTC()}
		}
	}
	return result, nil
}

func hasActivatedRevision(ctx context.Context, l *config.Layout, version, revision string) bool {
	s, err := state.NewStore(ctx, l)
	if err != nil {
		return false
	}
	defer func() { _ = s.Close() }()
	env, err := s.ReadEnvironment(ctx)
	if err != nil {
		return false
	}
	return env.Status == protocol.StateReadyToStart &&
		env.LastSuccessful.Version == version &&
		env.LastSuccessful.Commit == revision
}

var digest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

var commit = regexp.MustCompile("^[0-9a-f]{40}$")

func emptyData(root string) bool {
	for _, name := range []string{"config", "data", "history"} {
		entries, err := os.ReadDir(filepath.Join(root, name))
		if !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
			return false
		}
	}
	return true
}

func occupied(err error) bool {
	return runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(32)) || errors.Is(err, syscall.Errno(33)))
}

func settle(ctx context.Context, l *config.Layout, dataRoot string, m manifest, auditor filesystem.Auditor) (map[string]any, error) {
	id := m.OperationID
	if m.Stage != "completed" || (m.Status != "ready" && m.Status != "cancelled" && m.Status != "rolled_back") {
		return nil, fail("BUSINESS_NOT_READY", false, errors.New("settle requires a terminal operation"))
	}
	op, err := filesystem.New(ctx, l, auditor)
	if err != nil {
		return nil, err
	}
	areas := []string{"candidates"}
	if m.Status == "ready" {
		areas = append(areas, "previous")
	}
	for _, area := range areas {
		path := filepath.Join(l.AppRoot(), "runtime", area, id)
		info, e := filesystem.InspectManagedDirectory(ctx, l, path)
		if occupied(e) {
			return map[string]any{"cleanupPending": true}, nil
		}
		if e != nil {
			return nil, e
		}
		if info.Exists {
			deleted, e := op.RemoveTree(ctx, filesystem.DeleteRequest{Kind: filesystem.DeleteHandoff, OperationID: id,
				ExpectedIdentity: info.Identity, Target: path, Reason: "operation-settled"})
			if e != nil || deleted.Partial || !deleted.AuditCompleted {
				return map[string]any{"cleanupPending": true}, nil
			}
		}
	}
	if pending, e := oparchive.CleanPendingRestore(ctx, l, dataRoot, id, auditor); e != nil {
		return nil, e
	} else if pending {
		return map[string]any{"cleanupPending": true}, nil
	}
	return map[string]any{"cleanupPending": false}, nil
}

func backup(ctx context.Context, l *config.Layout, dataRoot string, m manifest, result map[string]any) (map[string]any, error) {
	id := m.OperationID
	first := m.Kind == "first_run"
	if m.Stage != "backing_up" && m.Stage != "handoff_pending" {
		return nil, fail("INVALID_STAGE", false, errors.New("backup outside handoff"))
	}
	if first && emptyData(dataRoot) {
		if _, e := os.Lstat(l.VenvDir()); errors.Is(e, os.ErrNotExist) {
			result["backup"] = map[string]any{"executor": "none", "verifiedAtStop": "not_needed", "directories": []string{"config", "data", "history"}, "backupId": nil, "archivePath": nil, "archiveSha256": nil, "completedAt": nil, "restoreRequiredBeforeConfigLoad": false}
			return result, nil
		}
	}
	var online *oparchive.Record
	if m.Backup.Executor == "python_online" {
		online = &m.Backup
	}
	b, e := oparchive.Backup(ctx, dataRoot, id, online)
	if e != nil {
		return nil, fail("BACKUP_FAILED", true, e)
	}
	result["backup"] = b
	return result, nil
}
