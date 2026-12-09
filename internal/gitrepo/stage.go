package gitrepo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
)

// StageRequest 使用同一套操作身份与日志依赖；暂存自己获取锁，不接受外部 mutation 租约。
type StageRequest = SyncRequest

// StageResult 只有已完整校验且不同于当前仓库时才报告 Staged。
type StageResult struct {
	Revision      Revision
	Staged        bool
	CommitMessage string
	BaseCommit    string
	StagedSource  string
	NeedsUpgrade  bool
	Skipped       bool
}

const maxStagedCommitMessageRunes = 1000

type stagingLockSet interface {
	AcquireStaging(context.Context) (mutationLease, error)
}

// Stage 只写独立暂存仓库与 update 事务，允许当前后端保持运行。
func (s *Service) Stage(ctx context.Context, request StageRequest) (result StageResult, returnErr error) {
	if ctx == nil || s == nil || s.newRuntime == nil || s.newLocks == nil {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errInvalidServiceRequest)
	}
	if err := validateSyncRequest(request); err != nil {
		return StageResult{}, err
	}
	if request.MutationLease != nil {
		return StageResult{}, serviceInvalidArgumentError(errors.New("staging requires its own mutex lease"))
	}
	if request.Clock == nil {
		request.Clock = time.Now
	}
	if err := requireExistingDirectory(ctx, s.layout); err != nil {
		return StageResult{}, serviceInvalidArgumentError(err)
	}
	logger, err := request.LoggerFactory(ctx, "workspace-stage", request.OperationID)
	if err != nil || nilOperationLogger(logger) {
		if err == nil {
			err = errInvalidServiceRequest
		}
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, err)
	}
	var locks mutationLockSet
	var lease mutationLease
	var runtime syncRuntime
	defer func() { returnErr = joinServiceCloseError(returnErr, runtime, lease, locks, logger, true) }()
	locks, err = s.newLocks(ctx, s.layout)
	if err != nil {
		return StageResult{}, mapMutexFailure(err)
	}
	stager, ok := locks.(stagingLockSet)
	if !ok {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errors.New("staging mutex is unavailable"))
	}
	lease, err = stager.AcquireStaging(ctx)
	if err != nil {
		return StageResult{}, mapMutexFailure(err)
	}
	if nilMutationLease(lease) {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errInvalidService)
	}
	current, err := s.Check(ctx)
	if err != nil {
		return StageResult{}, err
	}
	if !current.Healthy || current.Version != request.Target.Version() || current.Branch != request.Target.Branch() {
		return StageResult{}, serviceInvalidArgumentError(errors.New("stage target must match the active release branch"))
	}
	runtime, err = s.newRuntime(ctx, s.layout, request, logger)
	if err != nil {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, err)
	}
	if nilSyncRuntime(runtime) {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errInvalidService)
	}
	if request.StageCandidate {
		return s.stageCandidate(ctx, request, current, runtime)
	}
	pending, err := runtime.ReadTransaction(ctx, state.TransactionUpdate)
	if err == nil {
		tx := pending.State()
		if tx.Command != "workspace stage" || (tx.Stage != protocol.StageWorkspaceClone && tx.Stage != protocol.StageWorkspaceVerify) {
			return StageResult{}, newError(protocol.CodeMutationInProgress, protocol.StageWorkspaceClone, messageForCode(protocol.CodeMutationInProgress), nil, errors.New("workspace recovery is required before staging"))
		}
		if tx.Stage == protocol.StageWorkspaceVerify && tx.TargetVersion == current.Version && tx.BaseCommit == current.Commit {
			fetched, err := s.readPreparedFetch(ctx, tx, request.Target)
			if err != nil {
				return StageResult{}, err
			}
			return StageResult{Revision: fetched.Revision, Staged: fetched.Revision.Commit() != current.Commit, CommitMessage: fetched.CommitMessage}, nil
		}
		if _, err := runtime.Recover(ctx, RecoveryRequest{LogPath: logger.LogPath(), DiscardStaged: true}); err != nil {
			return StageResult{}, err
		}
	} else if !errors.Is(err, state.ErrNotFound) {
		return StageResult{}, serviceStateWriteError(protocol.StageWorkspaceCheck, err)
	}
	plan, err := s.buildPlan(ctx, request.Policy)
	if err != nil {
		return StageResult{}, servicePolicyArgumentError(err)
	}
	tx, err := runtime.NewTransaction(state.TransactionUpdate, state.TransactionInput{
		OperationID: request.OperationID, Command: "workspace stage", PID: request.PID,
		TargetVersion: current.Version, BaseCommit: current.Commit, Stage: protocol.StageWorkspaceClone,
	})
	if err != nil {
		return StageResult{}, serviceStateWriteError(protocol.StageWorkspaceClone, err)
	}
	if err := runtime.WriteTransaction(ctx, state.TransactionUpdate, tx); err != nil {
		return StageResult{}, serviceStateWriteError(protocol.StageWorkspaceClone, err)
	}
	fetched, err := runtime.Fetch(ctx, FetchRequest{Plan: plan, Target: request.Target, OperationID: request.OperationID, StageReporter: request.StageReporter})
	if err != nil {
		// 事务必须在删除目录之后移除；清理失败保留完整恢复线索。
		cleanupCtx, cancel := serviceCleanupContext(ctx)
		defer cancel()
		_, cleanupErr := runtime.Recover(cleanupCtx, RecoveryRequest{LogPath: logger.LogPath(), DiscardStaged: true})
		return StageResult{}, errors.Join(err, cleanupErr)
	}
	if fetched.Revision.Commit() == current.Commit {
		_, err := runtime.Recover(ctx, RecoveryRequest{LogPath: logger.LogPath(), DiscardStaged: true})
		return StageResult{Revision: fetched.Revision}, err
	}
	tx.Stage = protocol.StageWorkspaceVerify
	tx.TargetCommit = fetched.Revision.Commit()
	if err := runtime.WriteTransaction(ctx, state.TransactionUpdate, tx); err != nil {
		return StageResult{}, serviceStateWriteError(protocol.StageWorkspaceVerify, err)
	}
	prepared, err := s.readPreparedFetch(ctx, tx, request.Target)
	if err != nil {
		return StageResult{}, err
	}
	return StageResult{Revision: prepared.Revision, Staged: true, CommitMessage: prepared.CommitMessage}, nil
}

func (s *Service) stageCandidate(ctx context.Context, request StageRequest, current CheckResult, runtime syncRuntime) (result StageResult, returnErr error) {
	if !protocol.ValidOperationID(request.OperationID) {
		return StageResult{}, serviceInvalidArgumentError(errors.New("candidate staging requires a canonical operation ID"))
	}
	parent, err := s.layout.CandidateDir(request.OperationID)
	if err != nil {
		return StageResult{}, serviceInvalidArgumentError(err)
	}
	lease, err := filesystem.EnsureManagedDirectory(ctx, s.layout, parent)
	if err != nil {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, err)
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Close()) }()
	plan, err := s.buildPlan(ctx, request.Policy)
	if err != nil {
		return StageResult{}, servicePolicyArgumentError(err)
	}
	fetched, err := runtime.Fetch(ctx, FetchRequest{
		Plan: plan, Target: request.Target, OperationID: request.OperationID, StageReporter: request.StageReporter, candidate: true,
	})
	if err != nil {
		return StageResult{}, err
	}
	result = StageResult{Revision: fetched.Revision, BaseCommit: current.Commit}
	keep := false
	defer func() {
		if keep {
			return
		}
		cleanupCtx, cancel := serviceCleanupContext(ctx)
		defer cancel()
		operator, err := filesystem.New(cleanupCtx, s.layout, request.Auditor)
		if err == nil {
			var removed filesystem.DeleteResult
			removed, err = operator.RemoveTree(cleanupCtx, filesystem.DeleteRequest{
				Kind: filesystem.DeleteCandidateRepo, Target: fetched.RepositoryPath, OperationID: request.OperationID,
				Reason: "discard unaccepted hot-update source", ExpectedIdentity: fetched.DirectoryIdentity,
			})
			if err == nil && (removed.Partial || !removed.AuditCompleted) {
				err = errors.New("candidate source cleanup is incomplete")
			}
		}
		if err != nil {
			returnErr = errors.Join(returnErr, serviceInternalError(protocol.StageWorkspaceCleanup, err))
		}
	}()
	if fetched.Revision.Commit() == current.Commit {
		return result, nil
	}
	skipped, err := s.skippedHotUpdate(ctx, fetched.Revision.Commit())
	if err != nil {
		return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "hot_update_skip_list_unreadable", err)
	}
	if skipped {
		result.Skipped = true
		return result, nil
	}
	active, _, err := s.hotUpdateContract(ctx, s.layout.RepoDir(), current.Commit, current.directoryIdentity)
	if err != nil {
		return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "active_sdk_contract_unreadable", err)
	}
	candidate, message, err := s.hotUpdateContract(ctx, fetched.RepositoryPath, fetched.Revision.Commit(), fetched.DirectoryIdentity)
	if err != nil {
		return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "candidate_sdk_contract_unreadable", err)
	}
	if !slices.Equal(active, candidate) {
		result.NeedsUpgrade = true
		return result, nil
	}
	keep = true
	result.Staged = true
	result.CommitMessage = message
	result.StagedSource = filepath.ToSlash(filepath.Join("runtime", "candidates", request.OperationID, "repo"))
	return result, nil
}

func (s *Service) skippedHotUpdate(ctx context.Context, commit string) (bool, error) {
	path := filepath.Join(s.layout.OperationsDir(), "skipped-commits.json")
	raw, err := filesystem.ReadExternalFile(ctx, path, filesystem.MaxStateFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var ledger struct {
		SchemaVersion int      `json:"schemaVersion"`
		Commits       []string `json:"commits"`
	}
	// 某些平台达到上限时只返回前缀，拒绝等长结果以免把截断记录当作有效 JSON。
	if int64(len(raw)) >= filesystem.MaxStateFileBytes || json.Unmarshal(raw, &ledger) != nil ||
		ledger.SchemaVersion != 1 || ledger.Commits == nil {
		return false, errors.New("invalid hot-update skip list")
	}
	for _, skipped := range ledger.Commits {
		if !validCommit(skipped) {
			return false, errors.New("invalid commit in hot-update skip list")
		}
	}
	return slices.Contains(ledger.Commits, commit), nil
}

// hotUpdateContract 按实际提交比较 SDK 包及其直接复用的宿主契约代码。
// 热更期间不加载目标代码，也不以版本号相等代替契约核验。
func (s *Service) hotUpdateContract(ctx context.Context, repoPath, expectedCommit string, expectedIdentity *filesystem.DirectoryIdentity) (fingerprint []plumbing.Hash, message string, returnErr error) {
	lease, err := filesystem.PinManagedDirectory(ctx, s.layout, repoPath)
	if err != nil {
		return nil, "", err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Close()) }()
	if !expectedIdentity.Equal(lease.Identity()) {
		return nil, "", errors.New("repository identity changed during hot-update preparation")
	}
	repo, files, err := openGitRepository(ctx, repositoryAccess{path: repoPath, lease: lease})
	if err != nil {
		return nil, "", err
	}
	defer func() { returnErr = errors.Join(returnErr, files.close()) }()
	head, err := repo.Head()
	if err != nil {
		return nil, "", err
	}
	if head.Hash().String() != expectedCommit {
		return nil, "", errors.New("repository HEAD changed during hot-update preparation")
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, "", err
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, "", err
	}
	// 以下宿主实现由 auto_mas_core 直接导出或承担配置、生命周期与服务契约。
	contractPaths := []string{
		"plugins/auto_mas_core/src/auto_mas_core", "plugins/auto_mas_core/src/auto_mas_core/_version.py",
		"plugins/auto_mas_core/pyproject.toml",
		"app/config", "app/models", "app/plugin/base", "app/plugin/errors.py", "app/plugin/http.py",
		"app/plugin/services.py", "app/plugin/types.py", "app/plugin/ws_relay.py", "app/task",
		"app/core/__init__.py", "app/core/config", "app/core/desktop_session", "app/core/downloads.py", "app/core/background_tasks.py",
		"app/core/history.py", "app/core/plugin", "app/core/ws", "app/utils",
	}
	fingerprint = make([]plumbing.Hash, len(contractPaths))
	for i, name := range contractPaths {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		entry, err := tree.FindEntry(name)
		if i > 2 && (errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound)) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		fingerprint[i] = entry.Hash
	}
	return fingerprint, stagedCommitMessage(commit.Message), nil
}

func (s *Service) readPreparedFetch(ctx context.Context, transaction state.TransactionState, target Target) (FetchResult, error) {
	path, err := s.layout.RepoUpdateDir(transaction.OperationID)
	if err != nil {
		return FetchResult{}, serviceInternalError(protocol.StageWorkspaceVerify, err)
	}
	lease, err := filesystem.PinManagedDirectory(ctx, s.layout, path)
	if err != nil || lease == nil {
		if err == nil {
			err = errDirectoryIdentityMissing
		}
		return FetchResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "prepared_update_missing", err)
	}
	identityToken := lease.Identity()
	snapshot, inspectErr := s.reader.Inspect(ctx, repositoryAccess{path: path, lease: lease})
	closeErr := lease.Close()
	if inspectErr != nil || closeErr != nil {
		return FetchResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "prepared_update_unreadable", errors.Join(inspectErr, closeErr))
	}
	identity, err := repositoryIdentityFromSnapshot(snapshot)
	if err != nil || identity.version != target.Version() || identity.branch != target.Branch() || identityToken == nil || (transaction.TargetCommit != "" && identity.commit != transaction.TargetCommit) {
		if err == nil {
			err = errors.New("prepared repository identity does not match target")
		}
		return FetchResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "prepared_update_identity", err)
	}
	revision, err := NewRevision(identity.version, identity.branch, identity.commit, identity.sourceKey)
	if err != nil {
		return FetchResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "prepared_update_revision", err)
	}
	return FetchResult{RepositoryPath: path, Revision: revision, DirectoryIdentity: identityToken, CommitMessage: stagedCommitMessage(snapshot.commitMessage)}, nil
}

func stagedCommitMessage(message string) string {
	message = strings.TrimSpace(message)
	count := 0
	for index := range message {
		if count == maxStagedCommitMessageRunes {
			return message[:index] + "…"
		}
		count++
	}
	return message
}
