package gitrepo

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/logging"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

// StageRequest 使用同一套操作身份与日志依赖；暂存自己获取锁，不接受外部 mutation 租约。
type StageRequest = SyncRequest

// StageResult 只有已完整校验且不同于当前仓库时才报告 Staged。
type StageResult struct {
	Revision         Revision
	Staged           bool
	CommitMessage    string
	SDKVersion       string
	HostDependencies []string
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
	runtime, err = s.newRuntime(ctx, s.layout, request, logger)
	if err != nil {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, err)
	}
	if nilSyncRuntime(runtime) {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errInvalidService)
	}
	if request.ReleaseCommit != "" {
		return s.stageRelease(ctx, runtime, request)
	}
	current, err := s.Check(ctx)
	if err != nil {
		return StageResult{}, err
	}
	if !current.Healthy || current.Version != request.Target.Version() || current.Branch != request.Target.Branch() {
		return StageResult{}, serviceInvalidArgumentError(errors.New("stage target must match the active release branch"))
	}
	pending, err := runtime.ReadTransaction(ctx, state.TransactionUpdate)
	if err == nil {
		tx := pending.State()
		if tx.Command != "workspace stage" || (tx.Stage != protocol.StageWorkspaceClone && tx.Stage != protocol.StageWorkspaceVerify) {
			return StageResult{}, newError(protocol.CodeMutationInProgress, protocol.StageWorkspaceClone, messageForCode(protocol.CodeMutationInProgress), nil, errors.New("workspace recovery is required before staging"))
		}
		if tx.Stage == protocol.StageWorkspaceVerify && tx.TargetVersion == current.Version && tx.BaseCommit == current.Commit {
			fetched, err := s.readPreparedFetch(ctx, tx, request.Target)
			if err == nil {
				return StageResult{Revision: fetched.Revision, Staged: fetched.Revision.Commit() != current.Commit, CommitMessage: fetched.CommitMessage}, nil
			}
			if err := discardUnavailablePrepared(ctx, runtime, logger, request.StageReporter, tx, current, err); err != nil {
				return StageResult{}, err
			}
		} else if _, err := runtime.Recover(ctx, RecoveryRequest{LogPath: logger.LogPath(), DiscardStaged: true}); err != nil {
			return StageResult{}, err
		}
	} else if !errors.Is(err, state.ErrNotFound) {
		return StageResult{}, serviceStateWriteError(protocol.StageWorkspaceCheck, err)
	}
	plan, err := s.stagePlan(ctx, request.Policy)
	if err != nil {
		return StageResult{}, err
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

func (s *Service) readPreparedFetch(ctx context.Context, transaction state.TransactionState, target Target) (FetchResult, error) {
	path, err := s.layout.RepoUpdateDir(transaction.OperationID)
	if err != nil {
		return FetchResult{}, serviceInternalError(protocol.StageWorkspaceVerify, err)
	}
	return s.inspectPrepared(ctx, path, transaction.TargetCommit, target)
}

func (s *Service) inspectPrepared(ctx context.Context, path, expectedCommit string, target Target) (FetchResult, error) {
	lease, err := filesystem.PinManagedDirectory(ctx, s.layout, path)
	if err != nil || lease == nil {
		if err == nil {
			err = errDirectoryIdentityMissing
		}
		failure := serviceAmbiguousError(protocol.StageWorkspaceVerify, "prepared_update_missing", err)
		if errors.Is(err, os.ErrNotExist) && !isAmbiguousFilesystemError(err) {
			return FetchResult{}, &unavailablePreparedError{cause: failure}
		}
		return FetchResult{}, failure
	}
	identityToken := lease.Identity()
	snapshot, inspectErr := s.reader.Inspect(ctx, repositoryAccess{path: path, lease: lease})
	closeErr := lease.Close()
	if inspectErr != nil || closeErr != nil {
		failure := serviceAmbiguousError(protocol.StageWorkspaceVerify, "prepared_update_unreadable", errors.Join(inspectErr, closeErr))
		if closeErr == nil && identityToken != nil && isUnreadablePrepared(ctx, inspectErr) {
			return FetchResult{}, &unavailablePreparedError{cause: failure, directoryIdentity: identityToken}
		}
		return FetchResult{}, failure
	}
	identity, err := repositoryIdentityFromSnapshot(snapshot)
	if err != nil || identity.version != target.Version() || identity.branch != target.Branch() || identityToken == nil || (expectedCommit != "" && identity.commit != expectedCommit) {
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

// unavailablePreparedError 只允许复验后缺失目录或无法读取的暂存，保留原协议错误。
type unavailablePreparedError struct {
	cause             *Error
	directoryIdentity *filesystem.DirectoryIdentity
}

func (e *unavailablePreparedError) Error() string { return e.cause.Error() }
func (e *unavailablePreparedError) Unwrap() error { return e.cause }

func isUnreadablePrepared(ctx context.Context, err error) bool {
	if err == nil || isCancellation(ctx, err) || errors.Is(err, os.ErrPermission) ||
		isAmbiguousFilesystemError(err) || errors.Is(err, errInvalidRepositoryID) ||
		errors.Is(err, errVersionFileTooLarge) || errors.Is(err, errRepositoryReadCleanup) {
		return false
	}
	// go-git reports permission-denied HEAD/ref files as these missing-repository
	// or missing-reference errors. Neither proves a discardable stage.
	if errors.Is(err, git.ErrRepositoryNotExists) || errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false
	}
	// reader 可能把读取、关闭错误合并；不能仅凭其中一个读取错误忽略其他失败。
	for err != nil {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) != 1 {
				return false
			}
			err = causes[0]
		} else {
			err = errors.Unwrap(err)
		}
	}
	return true
}

func discardUnavailablePrepared(ctx context.Context, rt syncRuntime, logger OperationLogger, reporter StageReporter, tx state.TransactionState, current CheckResult, cause error) error {
	var unavailable *unavailablePreparedError
	if !errors.As(cause, &unavailable) || isCancellation(ctx, cause) || !current.Healthy ||
		current.Version != tx.TargetVersion || current.Commit != tx.BaseCommit {
		return cause
	}
	result, err := rt.Recover(ctx, RecoveryRequest{
		DiscardStaged: true, LogPath: logger.LogPath(), StageReporter: reporter,
		discardPrepared: &preparedDiscardRequest{transaction: tx, active: current, updateIdentity: unavailable.directoryIdentity},
	})
	if err != nil {
		return err
	}
	if !result.TransactionRemoved {
		return cause
	}
	// 已完成受审计的恢复；本地诊断日志故障不应再次阻止健康仓库启动。
	_, _ = logger.Record(ctx, logging.LevelWarn, "已清理不可读取的后台暂存更新", map[string]any{
		"operationId": tx.OperationID, "reason": unavailable.cause.Details()["reason"], "cause": unavailable.cause.Unwrap().Error(),
	})
	return nil
}

// discardObsoleteStage 保留正常旧版本暂存清理行为；损坏的 verify 暂存
// 仍须按原准备版本复验，并满足与正常启动相同的安全丢弃条件。
func (s *Service) discardObsoleteStage(ctx context.Context, rt syncRuntime, logger OperationLogger, reporter StageReporter, tx state.TransactionState, current CheckResult) error {
	if tx.Stage == protocol.StageWorkspaceVerify && current.Healthy &&
		current.Version == tx.TargetVersion && current.Commit == tx.BaseCommit {
		target, err := ParseTarget(tx.TargetVersion)
		if err == nil && target.Branch() == current.Branch {
			if _, err := s.readPreparedFetch(ctx, tx, target); err != nil {
				return discardUnavailablePrepared(ctx, rt, logger, reporter, tx, current, err)
			}
		}
	}
	_, err := rt.Recover(ctx, RecoveryRequest{LogPath: logger.LogPath(), DiscardStaged: true})
	return err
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

func (s *Service) stagePlan(ctx context.Context, policy mirror.Policy) (mirror.Plan, error) {
	plan, err := s.buildPlan(ctx, policy)
	if ctx.Err() != nil {
		return mirror.Plan{}, serviceCancelledError(protocol.StageWorkspaceClone, ctx.Err())
	}
	if err != nil {
		if isCancellation(ctx, err) {
			return mirror.Plan{}, serviceCancelledError(protocol.StageWorkspaceClone, err)
		}
		return mirror.Plan{}, servicePolicyArgumentError(err)
	}
	return plan, nil
}

// stageRelease 使用主根的暂存锁和下载目录，只有精确命中目标提交后才原子发布到候选。
// 交接检查点归 Electron 管理，不创建或消费后台热更的 update 事务。
func (s *Service) stageRelease(ctx context.Context, rt syncRuntime, req StageRequest) (StageResult, error) {
	if !protocol.ValidOperationID(req.OperationID) {
		return StageResult{}, serviceInvalidArgumentError(errors.New("invalid candidate operation id"))
	}
	dest, err := s.layout.CandidateRepoDir(req.OperationID)
	if err != nil {
		return StageResult{}, err
	}
	if req.VerifyExisting {
		// 不能让上次中断遗留的工作树绕过固定提交和跟踪文件核验。
		fetched, err := s.inspectPrepared(ctx, dest, req.ReleaseCommit, req.Target)
		if err != nil {
			return StageResult{}, err
		}
		if err = VerifyTrackedCheckout(ctx, s.layout, dest, req.ReleaseCommit); err != nil {
			return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "candidate_source_changed", err)
		}
		metadata, err := uv.ReadStagedMetadata(s.layout, dest, req.ReleaseCommit)
		if err != nil {
			return StageResult{}, newError(protocol.CodeGitRepositoryInvalid, protocol.StageWorkspaceVerify, "暂存源码的 SDK 或宿主依赖声明无效", nil, err)
		}
		return StageResult{Revision: fetched.Revision, Staged: true, SDKVersion: metadata.SDKVersion, HostDependencies: metadata.HostDependencies}, nil
	}
	if err = requireTemporaryAbsent(ctx, s.layout, dest); err != nil {
		return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceClone, "candidate_exists", err)
	}
	src, err := s.layout.RepoUpdateDir(req.OperationID)
	if err != nil {
		return StageResult{}, err
	}
	info, err := filesystem.InspectManagedDirectory(ctx, s.layout, src)
	if err != nil {
		return StageResult{}, err
	}
	op, err := filesystem.New(ctx, s.layout, req.Auditor)
	if err != nil {
		return StageResult{}, err
	}
	var fetched FetchResult
	needFetch := !info.Exists
	if info.Exists {
		// 仅处置本次发行下载的临时目录。不能消费后台暂存或换入事务的工作树。
		for _, kind := range []state.TransactionKind{state.TransactionUpdate, state.TransactionMutation} {
			tx, readErr := rt.ReadTransaction(ctx, kind)
			if readErr != nil && !errors.Is(readErr, state.ErrNotFound) {
				return StageResult{}, serviceStateWriteError(protocol.StageWorkspaceCheck, readErr)
			}
			if readErr == nil && tx.State().OperationID == req.OperationID {
				return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "staging_in_use", errors.New("staging directory belongs to another transaction"))
			}
		}
		// 下载完成后、发布前中断，只复用同一编号下可重新核验的工作树。
		fetched, err = s.readPreparedFetch(ctx, state.TransactionState{OperationID: req.OperationID, TargetCommit: req.ReleaseCommit}, req.Target)
		if err == nil {
			err = VerifyTrackedCheckout(ctx, s.layout, src, req.ReleaseCommit)
		}
		if err != nil {
			if isCancellation(ctx, err) {
				return StageResult{}, serviceCancelledError(protocol.StageWorkspaceVerify, err)
			}
			if info.Identity == nil || isAmbiguousFilesystemError(err) {
				return StageResult{}, err
			}
			if err := removeTemporaryCheckout(ctx, op, src, req.OperationID, info.Identity); err != nil {
				return StageResult{}, err
			}
			needFetch = true
		}
	}
	if needFetch {
		plan, planErr := s.stagePlan(ctx, req.Policy)
		if planErr != nil {
			return StageResult{}, planErr
		}
		fetched, err = rt.Fetch(ctx, FetchRequest{Plan: plan, Target: req.Target, OperationID: req.OperationID, ReleaseCommit: req.ReleaseCommit, StageReporter: req.StageReporter})
	}
	if err != nil {
		return StageResult{}, err
	}
	if fetched.Revision.Commit() != req.ReleaseCommit || fetched.DirectoryIdentity == nil {
		return StageResult{}, serviceAmbiguousError(protocol.StageWorkspaceVerify, "release_commit_mismatch", errors.New("unverified release checkout"))
	}
	metadata, err := uv.ReadStagedMetadata(s.layout, src, fetched.Revision.Commit())
	if err != nil {
		return StageResult{}, newError(protocol.CodeGitRepositoryInvalid, protocol.StageWorkspaceVerify, "暂存源码的 SDK 或宿主依赖声明无效", nil, err)
	}
	parent, err := s.layout.CandidateDir(req.OperationID)
	if err != nil {
		return StageResult{}, err
	}
	dir, err := filesystem.EnsureManagedDirectory(ctx, s.layout, parent)
	if err != nil {
		return StageResult{}, err
	}
	if err = dir.Close(); err != nil {
		return StageResult{}, err
	}
	_, err = op.AtomicRename(ctx, filesystem.RenameRequest{
		Kind: filesystem.RenameHandoff, Source: src, Destination: dest, OperationID: req.OperationID,
		ExpectedSourceIdentity: fetched.DirectoryIdentity, Reason: "stage-release-candidate",
	})
	if err != nil {
		return StageResult{}, err
	}
	return StageResult{
		Revision: fetched.Revision, Staged: true, CommitMessage: stagedCommitMessage(fetched.CommitMessage),
		SDKVersion: metadata.SDKVersion, HostDependencies: metadata.HostDependencies,
	}, nil
}
