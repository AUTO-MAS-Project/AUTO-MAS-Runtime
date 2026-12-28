package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

func (e *Failure) Error() string { return fmt.Sprintf("%s: %v", e.Code, e.cause) }
func (e *Failure) Unwrap() error { return e.cause }
func fail(code string, retry bool, err error) error {
	if errors.Is(err, oparchive.ErrInsufficientSpace) {
		return &Failure{"INSUFFICIENT_DISK_SPACE", true, err}
	}
	return &Failure{code, retry, err}
}

func lockFailure(err error) error {
	var coded interface{ Code() protocol.Code }
	if errors.As(err, &coded) {
		if def, ok := protocol.LookupErrorDefinition(coded.Code()); ok {
			return fail(string(def.Code), def.Retryable, err)
		}
	}
	def, _ := protocol.LookupErrorDefinition(protocol.CodeMutexOperationFailed)
	return fail(string(protocol.CodeMutexOperationFailed), def.Retryable, err)
}

type manifest struct {
	ActivationPending                        bool
	ReplacedRevoked                          bool
	SchemaVersion, HandoffProtocol           int
	OperationID, Kind, Stage, Status, Writer string
	Baseline                                 struct{ AppVersion, EnvironmentDigest, SourceCommit, SDKVersion string }
	Candidate                                struct {
		VenvDir, StagedSourceDir, CandidateDigest string
	}
	Target              struct{ AppVersion, TargetSourceCommit, SDKVersion string }
	Backup              oparchive.Record
	RetainedOperations  []string
	RestoreBackupID     string
	RestoreBackupSHA256 string
	FailureEvidence     struct {
		ExcludedVersions map[string][]string
		T02YanksStatus   string
		RecoveryResult   string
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
	return l.ActiveOperationFile()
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
		// 直接运行安装器时没有旧进程交接，调用方已独占 mutation/backend 且事务为空。
		if m.Kind == "first_run" || m.Kind == "existing_install_repair" || m.Kind == "full_upgrade" {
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
		return nil, lockFailure(err)
	}
	defer func() { err = errors.Join(err, set.Close()) }()
	var lease lock.AcquisitionResult
	if action == "settle" || action == "prune-backups" {
		lease, err = set.AcquireStaging(ctx)
	} else {
		lease, err = set.AcquireMutation(ctx)
	}
	if err != nil {
		return nil, lockFailure(err)
	}
	defer func() { err = errors.Join(err, lease.Lease().Close()) }()
	m, err := load(ctx, l, id)
	if err != nil {
		return nil, fail("INVALID_OPERATION", false, err)
	}
	if action == "discard-candidate" {
		if m.Backup.Lifecycle || m.Status != "needs_repair" || (m.Stage != "preparing" && m.Stage != "backing_up" && m.Stage != "handoff_pending" && m.Stage != "draining_and_preparing") {
			return nil, fail("INVALID_STAGE", false, errors.New("discard requires unapplied repair candidate"))
		}
		dir := filepath.Join(l.AppRoot(), "runtime", "candidates", id)
		return cleanup(ctx, l, id, auditor, filesystem.DeleteHandoff, dir)
	}
	if action == "prune-backups" {
		if m.Kind != "online_plugin_batch" || m.Stage != "backing_up" || m.Status != "in_progress" {
			return nil, fail("INVALID_STAGE", false, errors.New("rotation outside online backup"))
		}
		return rotateBackups(ctx, l, dataRoot, m), nil
	}
	if action == "settle" {
		result, err := settle(ctx, l, m, auditor)
		if err == nil && result["cleanupPending"] == false {
			maps.Copy(result, rotateBackups(ctx, l, dataRoot, m))
		}
		return result, err
	}
	if err = confirmExit(ctx, l, m); err != nil {
		return nil, err
	}
	result = map[string]any{"oldBackendExited": true}
	if action == "verify-takeover" && m.Stage != "swapping" {
		return result, nil
	}
	if action == "latest-backup" || action == "restore-backup" {
		return historicalBackup(ctx, l, dataRoot, m, action, auditor)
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
		if rollback || m.Backup.VerifiedAtStop != "not_needed" || !emptyData(dataRoot, m.Backup.Directories) {
			return nil, fail("BACKUP_REQUIRED", false, errors.New("invalid first_run exemption"))
		}
	} else {
		switch m.Backup.VerifiedAtStop {
		case "pending":
			// 拆卸后、换入前旧端可能中断。仅允许核验执行前归档并回退。
			if !rollback || !m.Backup.Lifecycle || m.Kind != "online_plugin_batch" {
				return nil, fail("BACKUP_REQUIRED", false, errors.New("missing final lifecycle evidence"))
			}
		case "created_quiescent", "reused", "rebacked_up":
		default:
			return nil, fail("BACKUP_REQUIRED", false, errors.New("backup not verified at stop"))
		}
	}
	if rollback {
		maps.Copy(result, rotateBackups(ctx, l, dataRoot, m))
		// 回退策略取决于旧目录的实际包。历史排除集中与旧目录无关的条目不妨碍正常回退。
		// 撤包查询暂未完成时仅恢复数据，不尝试切换到未经确认的版本。
		retain := m.Kind == "full_upgrade" || m.ReplacedRevoked || m.FailureEvidence.T02YanksStatus == "incomplete"
		if !retain && len(m.FailureEvidence.ExcludedVersions) > 0 {
			prev := filepath.Join(l.AppRoot(), "runtime", "previous", id, "venv")
			info, e := filesystem.InspectManagedDirectory(ctx, l, prev)
			if e != nil {
				return nil, e
			}
			if !info.Exists {
				prev = l.VenvDir()
			}
			_, e = uv.EnvironmentDigest(ctx, l, prev, m.FailureEvidence.ExcludedVersions)
			if e != nil && !errors.Is(e, uv.ErrVersionRevoked) {
				return nil, fail("ENVIRONMENT_MISMATCH", false, e)
			}
			retain = errors.Is(e, uv.ErrVersionRevoked)
		}
		if retain {
			return retainCurrent(ctx, l, dataRoot, m, auditor, result)
		}
		if m.Status != "in_progress" || !m.Backup.RestoreRequiredBeforeConfigLoad {
			return nil, fail("INVALID_STAGE", false, errors.New("offline recovery requires a backup"))
		}
	}
	switch m.FailureEvidence.T02YanksStatus {
	case "", "ok", "yanked":
	default:
		return nil, fail("YANKS_INCOMPLETE", true, errors.New("revocation query incomplete"))
	}
	return activate(ctx, l, m, action, auditor, result, verifyCandidate, offline, dataRoot)
}

func activate(ctx context.Context, l *config.Layout, m manifest, action string, auditor filesystem.Auditor, result map[string]any, verifyCandidate VerifyCandidate, offline bool, dataRoot string) (out map[string]any, err error) {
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
		staged, err := filesystem.InspectManagedDirectory(ctx, l, components[len(components)-1].candidate)
		if err != nil {
			return nil, fail("CANDIDATE_INVALID", false, err)
		}
		sourceActivated = !staged.Exists
	}
	var moves []move
	unstarted := true
	var revoked error
	parked := false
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
				OperationID: id, VenvDir: path, ExpectedDigest: c.newID, IncludeEnvironmentDigest: action == "swap",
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
			if verified.EnvironmentDigest != "" {
				result["environmentDigest"] = verified.EnvironmentDigest
			}
			for _, wheel := range verified.Wheels {
				if err := uv.CheckExcludedVersion(wheel.Package, wheel.Version, m.FailureEvidence.ExcludedVersions); err != nil {
					if errors.Is(err, uv.ErrVersionRevoked) {
						revoked = err
						continue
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
		componentKey := "venvState"
		if c.repo {
			componentKey = "sourceState"
		}
		switch len(plan) {
		case 0:
			result[componentKey] = "installed"
		case 1:
			if first {
				result[componentKey] = "pending"
			} else {
				result[componentKey] = "previous_saved"
			}
		case 2:
			result[componentKey] = "pending"
		}
		if len(plan) != 2 && !(first && len(plan) == 1) {
			unstarted = false
		}
		moves = append(moves, plan...)
	}
	// 首次换入需复核停稳水位，续做剩余换入前仍需确认有空间恢复数据。
	if !rollback && !(first && m.Backup.Executor == "none") {
		var err error
		if unstarted {
			err = oparchive.VerifyAtStop(ctx, dataRoot, id, m.Backup)
		} else if len(moves) > 0 && revoked == nil {
			err = oparchive.VerifyRecovery(ctx, dataRoot, id, m.Backup)
		} else {
			err = oparchive.Verify(ctx, dataRoot, id, m.Backup)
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
		result["nextStep"] = "resume_swap"
		if unstarted {
			result["nextStep"] = "replan"
		}
		if revoked != nil {
			return nil, fail("VERSION_REVOKED", false, revoked)
		}
		if len(moves) > 0 || !hasActivatedRevision(ctx, l, version, revision) {
			return result, nil
		}
	}
	// 换入中断后若发现撤包，只回退已发生的目录移动。此时后端从未启动，无须还原数据。
	if revoked != nil {
		if unstarted {
			return nil, fail("VERSION_REVOKED", true, revoked)
		}
		moves = nil
		for _, c := range components {
			plan, e := c.plan(ctx, l, first, true, m.FailureEvidence.ExcludedVersions, nil)
			var f *Failure
			if !first && !c.repo && (m.ReplacedRevoked || (errors.As(e, &f) && f.Code == "VERSION_REVOKED")) {
				// 双向撤包：正向核对已验证 previous 与候选。只撤下已换入的候选，
				// 旧 venv 继续隔离，源码按原提交复位，下一轮从同编号 previous 重建基线。
				parked = true
				if result["venvState"] == "installed" {
					info, err := filesystem.InspectManagedDirectory(ctx, l, c.active)
					if err != nil || !info.Exists {
						return nil, fail("ENVIRONMENT_MISMATCH", false, errors.New("missing revoked candidate"))
					}
					moves = append(moves, move{c.active, c.candidate, info.Identity})
				}
				continue
			}
			if e != nil {
				if errors.As(e, &f) {
					return nil, f
				}
				return nil, fail("ENVIRONMENT_MISMATCH", false, e)
			}
			moves = append(moves, plan...)
		}
		version, revision = m.Baseline.AppVersion, m.Baseline.SourceCommit
	}
	op, e := filesystem.New(ctx, l, auditor)
	if e != nil {
		return nil, e
	}
	// 状态、撤包结果和所有目录移动计划均已确认，首次移动前才解压并校验。
	var restore *oparchive.StagedRestore
	if rollback {
		restore, err = oparchive.StageRestore(ctx, l, dataRoot, id, m.Backup, auditor)
		if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, oparchive.ErrRestoreWorkspace) {
			return nil, restoreFailure(err)
		}
		if err != nil {
			return nil, fail("BACKUP_INVALID", false, err)
		}
		defer func() {
			if cleanup := restore.Finish(err); err == nil && cleanup != nil {
				out["cleanupPending"] = true
			} else {
				err = cleanup
			}
		}()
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
	if parked {
		// 未发布任何被撤回的版本。即使回执丢失，重放 swap 也会观察到相同的隔离状态。
		return map[string]any{"oldBackendExited": true, "nextStage": "preparing", "previousParked": true}, nil
	}
	if rollback {
		if e := restore.Install(ctx); e != nil {
			var pending *oparchive.CleanupPending
			if !errors.As(e, &pending) {
				return nil, fail("RESTORE_FAILED", true, e)
			}
			result["cleanupPending"] = true
		}
		result["dataRestored"] = true
	}
	if action != "verify-takeover" && !(first && revoked != nil) {
		if e := state.PublishActivatedRevision(ctx, l, version, revision); e != nil {
			return nil, fail("ENVIRONMENT_STATE_FAILED", true, e)
		}
	}
	if revoked != nil {
		return nil, fail("VERSION_REVOKED", true, revoked)
	}
	if rollback {
		result["recoveryResult"] = "restored_previous"
		if m.Kind == "same_sdk_hot_update" {
			result["skippedCommit"] = m.Target.TargetSourceCommit
		}
	} else {
		result["nextStage"] = "verifying_boot"
		if !first {
			previousVenv := previous + "venv"
			result["preservedPrevious"] = map[string]any{"venvDir": previousVenv, "sourceDir": sourceDir, "capturedAt": time.Now().UTC()}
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

func emptyData(root string, requested []string) bool {
	roots, err := oparchive.Directories(requested)
	if err != nil {
		return false
	}
	for _, name := range roots {
		entries, err := os.ReadDir(filepath.Join(root, name))
		if name == "config" && len(entries) == 1 && entries[0].Name() == "frontend_config.json" && entries[0].Type().IsRegular() {
			b, e := filesystem.ReadExternalFile(context.Background(), filepath.Join(root, name, entries[0].Name()), filesystem.MaxStateFileBytes)
			var config struct{ InitializedVersion string }
			if e == nil && json.Unmarshal(b, &config) == nil && config.InitializedVersion == "" {
				continue
			}
		}
		if !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
			return false
		}
	}
	return true
}

// 暂存失败沿用恢复错误码，只有释放空间、调整权限或解除占用后可重试。
func restoreFailure(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if !errors.Is(err, oparchive.ErrRestoreWorkspace) {
		return fail("RESTORE_FAILED", true, err)
	}
	// Windows 的 ERROR_HANDLE_DISK_FULL 和 ERROR_DISK_FULL。
	full := errors.Is(err, syscall.ENOSPC) || runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(39)) || errors.Is(err, syscall.Errno(112)))
	return fail("RESTORE_FAILED", full || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EBUSY) || occupied(err), err)
}

func occupied(err error) bool {
	return runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(32)) || errors.Is(err, syscall.Errno(33)))
}

func settle(ctx context.Context, l *config.Layout, m manifest, auditor filesystem.Auditor) (map[string]any, error) {
	id := m.OperationID
	if m.Stage != "completed" || (m.Status != "ready" && m.Status != "cancelled" && m.Status != "rolled_back") {
		return nil, fail("BUSINESS_NOT_READY", false, errors.New("settle requires a terminal operation"))
	}
	paths := []string{filepath.Join(l.AppRoot(), "runtime", "candidates", id)}
	if m.Status == "rolled_back" {
		// 回退已将旧副本移回现役。仅清理空目录，意外残留仍保留供诊断。
		previous := filepath.Join(l.AppRoot(), "runtime", "previous", id)
		info, err := filesystem.InspectManagedDirectory(ctx, l, previous)
		if err != nil {
			return nil, err
		}
		if info.Exists {
			entries, err := os.ReadDir(previous)
			if err != nil {
				return nil, err
			}
			if len(entries) == 0 {
				paths = append(paths, previous)
			}
		}
	}
	if m.Status == "ready" {
		for _, prior := range m.RetainedOperations {
			old, err := historyRecord(ctx, l, prior)
			if err != nil || old.Stage != "rolling_back" || old.Status != "needs_repair" || (old.FailureEvidence.RecoveryResult != "retained_new_sdk_restored_data" && old.FailureEvidence.RecoveryResult != "retained_current") {
				return nil, fail("INVALID_OPERATION", false, errors.New("unverified repair predecessor"))
			}
			r, err := cleanup(ctx, l, prior, auditor, filesystem.DeleteHandoff, filepath.Join(l.AppRoot(), "runtime", "previous", prior), filepath.Join(l.AppRoot(), "runtime", "candidates", prior))
			if err != nil || r["cleanupPending"] != false {
				return r, err
			}
		}
		paths = append(paths, filepath.Join(l.AppRoot(), "runtime", "previous", id))
	}
	return cleanup(ctx, l, id, auditor, filesystem.DeleteHandoff, paths...)
}

func cleanup(ctx context.Context, l *config.Layout, id string, auditor filesystem.Auditor, kind filesystem.DeleteKind, paths ...string) (map[string]any, error) {
	op, err := filesystem.New(ctx, l, auditor)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		info, e := filesystem.InspectManagedDirectory(ctx, l, path)
		if occupied(e) {
			return map[string]any{"cleanupPending": true}, nil
		}
		if e != nil {
			return nil, e
		}
		if info.Exists {
			deleted, e := op.RemoveTree(ctx, filesystem.DeleteRequest{Kind: kind, OperationID: id, ExpectedIdentity: info.Identity, Target: path, Reason: "operation-cleanup"})
			if e != nil || deleted.Partial || !deleted.AuditCompleted {
				return map[string]any{"cleanupPending": true}, nil
			}
		}
	}
	return map[string]any{"cleanupPending": false}, nil
}

func backup(ctx context.Context, l *config.Layout, dataRoot string, m manifest, result map[string]any) (map[string]any, error) {
	id := m.OperationID
	first := m.Kind == "first_run"
	if m.Stage != "backing_up" && m.Stage != "handoff_pending" {
		return nil, fail("INVALID_STAGE", false, errors.New("backup outside handoff"))
	}
	roots, err := oparchive.Directories(m.Backup.Directories)
	if err != nil {
		return nil, fail("BACKUP_FAILED", false, err)
	}
	if first && emptyData(dataRoot, roots) {
		if _, e := os.Lstat(l.VenvDir()); errors.Is(e, os.ErrNotExist) {
			result["backup"] = map[string]any{"executor": "none", "verifiedAtStop": "not_needed", "directories": roots, "backupId": nil, "archivePath": nil, "archiveSha256": nil, "completedAt": nil, "restoreRequiredBeforeConfigLoad": false}
			return result, nil
		}
	}
	if m.Backup.Executor != "python_online" || !m.Backup.Lifecycle {
		maps.Copy(result, rotateBackups(ctx, l, dataRoot, m))
	}
	b, e := oparchive.Backup(ctx, dataRoot, id, &m.Backup)
	if e != nil {
		return nil, fail("BACKUP_FAILED", true, e)
	}
	result["backup"] = b
	return result, nil
}
