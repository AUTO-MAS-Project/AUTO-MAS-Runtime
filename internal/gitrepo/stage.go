package gitrepo

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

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
	StagedSource  string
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
	if request.ReleaseCommit != "" && (!validCommit(request.ReleaseCommit) || !protocol.ValidOperationID(request.OperationID)) {
		return StageResult{}, serviceInvalidArgumentError(errors.New("release staging requires an exact commit and operation ID"))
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
	if request.ReleaseCommit != "" {
		runtime, err = s.newRuntime(ctx, s.layout, request, logger)
		if err != nil || nilSyncRuntime(runtime) {
			return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errors.Join(err, errInvalidServiceRequest))
		}
		return s.stageRelease(ctx, request, runtime)
	}
	current, err := s.Check(ctx)
	if err != nil {
		return StageResult{}, err
	}
	if !current.Healthy || current.Version != request.Target.Version() || current.Branch != request.Target.Branch() {
		return StageResult{}, serviceInvalidArgumentError(errors.New("stage target must match the active release branch"))
	}
	skipped, err := skippedCommits(ctx, s.layout)
	if err != nil {
		return StageResult{}, err
	}
	runtime, err = s.newRuntime(ctx, s.layout, request, logger)
	if err != nil {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, err)
	}
	if nilSyncRuntime(runtime) {
		return StageResult{}, serviceInternalError(protocol.StageWorkspaceClone, errInvalidService)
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
			if !skipped[fetched.Revision.Commit()] {
				return StageResult{Revision: fetched.Revision, Staged: fetched.Revision.Commit() != current.Commit, CommitMessage: fetched.CommitMessage}, nil
			}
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
	if fetched.Revision.Commit() == current.Commit || skipped[fetched.Revision.Commit()] {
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

// An installed release has a fixed source revision. Retrying a verified candidate
// reuses it without consulting a moving remote or changing the active workspace.
func (s *Service) stageRelease(ctx context.Context, request StageRequest, runtime syncRuntime) (StageResult, error) {
	dir, err := s.layout.CandidateRepoDir(request.OperationID)
	if err != nil {
		return StageResult{}, err
	}
	info, err := filesystem.InspectManagedDirectory(ctx, s.layout, dir)
	if err != nil {
		return StageResult{}, err
	}
	if info.Exists {
		if err := VerifyTrackedCheckout(ctx, s.layout, dir, request.ReleaseCommit); err != nil {
			return StageResult{}, invalidRepositoryError("release_candidate_mismatch", err)
		}
		prepared, err := s.readPreparedFetchAt(ctx, dir, request.Target, request.ReleaseCommit)
		if err != nil {
			return StageResult{}, err
		}
		return StageResult{Revision: prepared.Revision, Staged: true, StagedSource: releaseCandidatePath(request.OperationID)}, nil
	}
	parent, err := filesystem.EnsureManagedDirectory(ctx, s.layout, filepath.Dir(dir))
	if err != nil {
		return StageResult{}, err
	}
	if err := parent.Close(); err != nil {
		return StageResult{}, err
	}
	temporary, err := s.layout.ReleaseSourceStageDir(request.OperationID)
	if err != nil {
		return StageResult{}, err
	}
	operator, err := filesystem.New(ctx, s.layout, request.Auditor)
	if err != nil {
		return StageResult{}, err
	}
	info, err = filesystem.InspectManagedDirectory(ctx, s.layout, temporary)
	if err != nil {
		return StageResult{}, err
	}
	if info.Exists {
		// 仅清理本操作专属的同盘暂存目录；最终候选和现役源码不参加清理。
		removed, err := operator.RemoveTree(ctx, filesystem.DeleteRequest{
			Kind: filesystem.DeleteReleaseSourceStage, Target: temporary, OperationID: request.OperationID,
			Reason: "discard interrupted release checkout", ExpectedIdentity: info.Identity,
		})
		if err != nil || removed.Partial || !removed.AuditCompleted {
			return StageResult{}, errors.Join(err, errors.New("interrupted release checkout was not fully cleaned"))
		}
	}
	plan, err := s.buildPlan(ctx, request.Policy)
	if err != nil {
		return StageResult{}, servicePolicyArgumentError(err)
	}
	fetched, err := runtime.Fetch(ctx, FetchRequest{Plan: plan, Target: request.Target, OperationID: request.OperationID,
		StageReporter: request.StageReporter, releaseCommit: request.ReleaseCommit})
	if err != nil {
		return StageResult{}, err
	}
	if fetched.RepositoryPath != temporary || fetched.DirectoryIdentity == nil ||
		fetched.Revision.Commit() != request.ReleaseCommit || fetched.Revision.Version() != request.Target.Version() {
		return StageResult{}, errors.New("release checkout did not match the installed receipt")
	}
	if err := VerifyTrackedCheckout(ctx, s.layout, temporary, request.ReleaseCommit); err != nil {
		return StageResult{}, invalidRepositoryError("release_candidate_mismatch", err)
	}
	if _, err := operator.AtomicRename(ctx, filesystem.RenameRequest{
		Kind: filesystem.RenameHandoff, Source: temporary, Destination: dir, OperationID: request.OperationID,
		Reason: "publish verified release checkout", ExpectedSourceIdentity: fetched.DirectoryIdentity,
	}); err != nil {
		return StageResult{}, err
	}
	return StageResult{Revision: fetched.Revision, Staged: true, StagedSource: releaseCandidatePath(request.OperationID)}, nil
}

func releaseCandidatePath(operationID string) string {
	return "runtime/candidates/" + operationID + "/repo"
}

func (s *Service) readPreparedFetch(ctx context.Context, transaction state.TransactionState, target Target) (FetchResult, error) {
	path, err := s.layout.RepoUpdateDir(transaction.OperationID)
	if err != nil {
		return FetchResult{}, serviceInternalError(protocol.StageWorkspaceVerify, err)
	}
	return s.readPreparedFetchAt(ctx, path, target, transaction.TargetCommit)
}

func (s *Service) readPreparedFetchAt(ctx context.Context, path string, target Target, commit string) (FetchResult, error) {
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
	if err != nil || identity.version != target.Version() || identity.branch != target.Branch() || identityToken == nil || (commit != "" && identity.commit != commit) {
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
