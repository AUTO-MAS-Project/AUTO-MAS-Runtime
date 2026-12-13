package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	gitcfg "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	gitcache "github.com/go-git/go-git/v5/plumbing/cache"
	gitstorage "github.com/go-git/go-git/v5/storage"
	gitfilesystem "github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

const (
	// cloneHeartbeatInterval 是传输期 workspace.clone running 心跳的固定间隔。
	// 1 秒足以让 Electron 的不定进度动画感知到「还活着」，更密只增加 NDJSON 噪声，
	// 更疏在慢网下会让用户误以为卡死；心跳只报活，不携带任何数值。
	cloneHeartbeatInterval = time.Second
	cloneCleanupTimeout    = 60 * time.Second
	directoryCloseAttempts = 3

	cloneProgressStartMessage     = "正在获取后端仓库"
	cloneProgressPulseMessage     = "正在接收后端仓库数据"
	cloneProgressSuccessMessage   = "后端仓库获取完成"
	cloneProgressFailureMessage   = "后端仓库获取失败"
	cloneProgressCancelledMessage = "后端仓库获取已取消"
	cloneCleanupReason            = "git-fetch-attempt"

	failureResolve           mirror.FailureKind = "resolve_failed"
	failureBranchMissing     mirror.FailureKind = "branch_not_found"
	failureClone             mirror.FailureKind = "clone_failed"
	failureRepositoryInvalid mirror.FailureKind = "repository_invalid"
	failureVersionMismatch   mirror.FailureKind = "version_mismatch"
	failureCleanup           mirror.FailureKind = "cleanup_failed"
	failureOutput            mirror.FailureKind = "output_failed"
	failureCancelled         mirror.FailureKind = "cancelled"
	failureVerifierContract  mirror.FailureKind = "verifier_contract"
)

var (
	ErrInvalidFetcher             = errors.New("git fetcher is invalid")
	errDirectoryIdentityMissing   = errors.New("verified repository directory identity is unavailable")
	errGitReferenceBudgetExceeded = errors.New("git reference transport budget exceeded")
	errGitCloneBudgetExceeded     = errors.New("git clone transport budget exceeded")
)

// FetchRequest 固定一次 Git 获取操作的目标、镜像计划和目录所有者。
type FetchRequest struct {
	Plan          mirror.Plan
	Target        Target
	OperationID   string
	StageReporter StageReporter
	releaseCommit string
}

// FetchResult 保存已验证临时仓库的安全路径和最终来源事实。
type FetchResult struct {
	RepositoryPath    string
	Revision          Revision
	DirectoryIdentity *filesystem.DirectoryIdentity
	CommitMessage     string
}

type rotationRunner interface {
	Run(
		ctx context.Context,
		plan mirror.Plan,
		target mirror.Target,
		attempt mirror.AttemptFunc,
	) (mirror.RotationResult, error)
}

type gitClient interface {
	ListReferences(
		ctx context.Context,
		sourceURL string,
		caBundle []byte,
	) ([]*plumbing.Reference, error)
	Clone(ctx context.Context, access repositoryAccess, options git.CloneOptions) error
}

type treeRemover interface {
	RemoveTree(
		ctx context.Context,
		request filesystem.DeleteRequest,
	) (filesystem.DeleteResult, error)
}

type directoryLease interface {
	Close() error
	Identity() *filesystem.DirectoryIdentity
}

type directoryPreparer func(
	ctx context.Context,
	layout *config.Layout,
	path string,
) (directoryLease, error)

type cloneVerifier interface {
	Verify(
		ctx context.Context,
		request VerificationRequest,
	) (Revision, error)
}

// ProgressEmitter 是 Fetcher 消费的单方法协议进度出口。
type ProgressEmitter interface {
	EmitProgress(event protocol.ProgressEvent) error
}

type progressEmitter func(event protocol.ProgressEvent) error

type cleanupContextFactory func(
	ctx context.Context,
) (context.Context, context.CancelFunc)

// tickerFactory 创建按固定间隔投递时刻的 ticker，返回其通道与停止函数；
// 生产使用 time.NewTicker，测试注入假时钟以免依赖真实时间。
type tickerFactory func(interval time.Duration) (ticks <-chan time.Time, stop func())

type fetcherDependencies struct {
	layout         *config.Layout
	rotator        rotationRunner
	git            gitClient
	remover        treeRemover
	verifier       cloneVerifier
	prepareDir     directoryPreparer
	emitProgress   progressEmitter
	caBundle       []byte
	cleanupContext cleanupContextFactory
	newTicker      tickerFactory
	bindRevision   func(context.Context, repositoryAccess, Revision) error
}

// Fetcher 获取并验证一个固定目标分支，不负责激活仓库目录。
type Fetcher struct {
	layout         *config.Layout
	rotator        rotationRunner
	git            gitClient
	remover        treeRemover
	verifier       cloneVerifier
	prepareDir     directoryPreparer
	emitProgress   progressEmitter
	caBundle       []byte
	cleanupContext cleanupContextFactory
	newTicker      tickerFactory
	bindRevision   func(context.Context, repositoryAccess, Revision) error
}

// NewFetcher 创建使用 go-git 传输和真实静态校验器的仓库获取器。
func NewFetcher(
	layout *config.Layout,
	rotator *mirror.Rotator,
	remover *filesystem.Operator,
	verifier *Verifier,
	emitter ProgressEmitter,
) (*Fetcher, error) {
	if nilDependency(emitter) {
		return nil, ErrInvalidFetcher
	}
	return newFetcherWithDependencies(fetcherDependencies{
		layout:       layout,
		rotator:      rotator,
		git:          goGitClient{},
		remover:      remover,
		verifier:     verifier,
		prepareDir:   prepareManagedDirectoryLease,
		emitProgress: emitter.EmitProgress,
	})
}

func newFetcherWithDependencies(dependencies fetcherDependencies) (*Fetcher, error) {
	if dependencies.bindRevision == nil {
		dependencies.bindRevision = bindAlphaRevision
	}
	if dependencies.cleanupContext == nil {
		dependencies.cleanupContext = newCloneCleanupContext
	}
	if dependencies.newTicker == nil {
		dependencies.newTicker = newTimeTicker
	}
	if client, ok := dependencies.git.(goGitClient); ok && !client.policy.valid() {
		policy, err := newCheckoutPolicy(repositoryCheckoutExclusions())
		if err != nil {
			return nil, fmt.Errorf("%w: checkout policy: %v", ErrInvalidFetcher, err)
		}
		dependencies.git = goGitClient{policy: policy}
	}
	if dependencies.layout == nil ||
		nilDependency(dependencies.rotator) ||
		nilDependency(dependencies.git) ||
		nilDependency(dependencies.remover) ||
		nilDependency(dependencies.verifier) ||
		dependencies.emitProgress == nil ||
		dependencies.cleanupContext == nil {
		return nil, ErrInvalidFetcher
	}
	return &Fetcher{
		layout:         dependencies.layout,
		rotator:        dependencies.rotator,
		git:            dependencies.git,
		remover:        dependencies.remover,
		verifier:       dependencies.verifier,
		prepareDir:     dependencies.prepareDir,
		emitProgress:   dependencies.emitProgress,
		caBundle:       append([]byte(nil), dependencies.caBundle...),
		cleanupContext: dependencies.cleanupContext,
		newTicker:      dependencies.newTicker,
		bindRevision:   dependencies.bindRevision,
	}, nil
}

// Fetch 按镜像计划获取同一 Target，并只返回通过静态校验的临时仓库。
func (f *Fetcher) Fetch(ctx context.Context, request FetchRequest) (FetchResult, error) {
	if ctx == nil || !validFetcher(f) {
		return FetchResult{}, newError(
			protocol.CodeInternalError,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeInternalError),
			map[string]any{},
			ErrInvalidFetcher,
		)
	}
	if err := request.Target.validate(); err != nil {
		return FetchResult{}, newError(
			protocol.CodeInvalidVersion,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeInvalidVersion),
			map[string]any{},
			err,
		)
	}
	reportFetchStage(request, protocol.StageWorkspaceClone)
	if err := ctx.Err(); err != nil {
		return FetchResult{}, f.cancelledError(err)
	}
	repositoryPath, err := f.layout.RepoUpdateDir(request.OperationID)
	if request.releaseCommit != "" {
		repositoryPath, err = f.layout.ReleaseSourceStageDir(request.OperationID)
	}
	if err != nil {
		return FetchResult{}, newError(
			protocol.CodeInternalError,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeInternalError),
			map[string]any{},
			fmt.Errorf("derive repository update path: %w", err),
		)
	}
	if err := requireTemporaryAbsent(ctx, f.layout, repositoryPath); err != nil {
		if isCancellation(ctx, err) {
			return FetchResult{}, f.cancelledError(err)
		}
		return FetchResult{}, newError(
			protocol.CodeUpdateStateAmbiguous,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeUpdateStateAmbiguous),
			map[string]any{},
			err,
		)
	}
	mirrorTarget, err := mirror.NewTarget(mirror.TargetSpec{
		ProductVersion: request.Target.Version(),
		ReleaseBranch:  request.Target.Branch(),
	})
	if err != nil {
		return FetchResult{}, newError(
			protocol.CodeInternalError,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeInternalError),
			map[string]any{},
			fmt.Errorf("build mirror target: %w", err),
		)
	}

	var directoryIdentity *filesystem.DirectoryIdentity
	var diagnostics []map[string]any
	var lastFailure *Error
	rotationResult, err := f.rotator.Run(
		ctx,
		request.Plan,
		mirrorTarget,
		func(attemptCtx context.Context, attempt mirror.Attempt) mirror.AttemptOutcome {
			outcome := f.fetchAttempt(attemptCtx, request, repositoryPath, attempt, func(identity *filesystem.DirectoryIdentity) {
				directoryIdentity = identity
			})
			var details map[string]any
			var failure *Error
			if errors.As(outcome.Err, &failure) {
				details = failure.Details()
			}
			lastFailure = failure
			diagnostics = append(diagnostics, details)
			return outcome
		},
	)
	if err != nil {
		failure := mapFetchFailure(ctx, err, rotationResult.Reports)
		if lastFailure != nil && failure.Code() == lastFailure.Code() && failure.Stage() == lastFailure.Stage() {
			failure.diagnostics = lastFailure.diagnostics
		}
		attempts := failure.details["attempts"].([]map[string]any)
		for i, details := range diagnostics {
			if i >= len(attempts) {
				break
			}
			// 仅复制本次最终错误的白名单事实，清理或输出失败覆盖后不再附带网络状态。
			for _, key := range []string{"operation", "httpStatus"} {
				if value, present := details[key]; present {
					attempts[i][key] = value
				}
			}
		}
		return FetchResult{}, failure
	}
	revision, err := newRevision(
		request.Target,
		rotationResult.ActualCommit,
		rotationResult.Source,
	)
	if err != nil {
		return FetchResult{}, newError(
			protocol.CodeInternalError,
			protocol.StageWorkspaceVerify,
			messageForCode(protocol.CodeInternalError),
			map[string]any{},
			fmt.Errorf("build fetched revision: %w", err),
		)
	}
	return FetchResult{
		RepositoryPath:    repositoryPath,
		Revision:          revision,
		DirectoryIdentity: directoryIdentity,
	}, nil
}

func (f *Fetcher) fetchAttempt(
	ctx context.Context,
	request FetchRequest,
	repositoryPath string,
	attempt mirror.Attempt,
	captureDirectoryIdentity func(*filesystem.DirectoryIdentity),
) mirror.AttemptOutcome {
	reportFetchStage(request, protocol.StageWorkspaceClone)
	if attempt.Target.ProductVersion() != request.Target.Version() ||
		attempt.Target.ReleaseBranch() != request.Target.Branch() {
		return failedOutcome(
			mirror.OutcomeTargetFailure,
			failureVerifierContract,
			newError(
				protocol.CodeInternalError,
				protocol.StageWorkspaceClone,
				messageForCode(protocol.CodeInternalError),
				map[string]any{},
				ErrInvalidFetcher,
			),
		)
	}
	if err := f.emit(protocol.ProgressRunning, cloneProgressStartMessage); err != nil {
		return failedOutcome(
			mirror.OutcomeTargetFailure,
			failureOutput,
			f.outputError(err),
		)
	}

	listCtx, cancelList := context.WithTimeout(ctx, 45*time.Second)
	references, err := f.git.ListReferences(
		listCtx,
		attempt.Source.BaseURL(),
		append([]byte(nil), f.caBundle...),
	)
	if errors.Is(listCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		err = errGitReferenceBudgetExceeded
	}
	cancelList()
	if ctxErr := ctx.Err(); ctxErr != nil || isCancellation(ctx, err) {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureCancelled,
			f.cancelledError(errors.Join(ctxErr, err)),
			false,
		)
	}
	if err != nil {
		kind, details := fetchNetworkDiagnostics(err, "reference_discovery", failureResolve)
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeRetrySameSource,
			kind,
			newError(
				protocol.CodeGitRemoteResolveFailed,
				protocol.StageWorkspaceClone,
				messageForCode(protocol.CodeGitRemoteResolveFailed),
				details,
				err,
			),
			false,
		)
	}
	if request.releaseCommit == "" && !containsBranch(references, request.Target.Branch()) {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeSwitchSource,
			failureBranchMissing,
			newError(
				protocol.CodeGitBranchNotFound,
				protocol.StageWorkspaceClone,
				messageForCode(protocol.CodeGitBranchNotFound),
				map[string]any{},
				errors.New("target branch is absent"),
			),
			false,
		)
	}
	var lease directoryLease
	if f.prepareDir != nil {
		lease, err = f.prepareDir(ctx, f.layout, repositoryPath)
		if ctxErr := ctx.Err(); ctxErr != nil || isCancellation(ctx, err) {
			return f.finishFailedAttempt(
				ctx,
				request,
				repositoryPath,
				mirror.OutcomeTargetFailure,
				failureCancelled,
				f.cancelledError(errors.Join(ctxErr, err)),
				lease != nil,
				lease,
			)
		}
		if err != nil {
			return f.finishFailedAttempt(
				ctx,
				request,
				repositoryPath,
				mirror.OutcomeTargetFailure,
				failureVerifierContract,
				newError(
					protocol.CodeUpdateStateAmbiguous,
					protocol.StageWorkspaceClone,
					messageForCode(protocol.CodeUpdateStateAmbiguous),
					map[string]any{},
					err,
				),
				lease != nil,
				lease,
			)
		}
	}

	// 心跳输出失败时取消派生 context 让传输尽早结束；外层 ctx 不受影响，
	// 因此后续按外层 ctx 判定取消仍能区分「用户取消」与「输出故障」。
	cloneCtx, cancelClone := context.WithTimeout(ctx, 30*time.Minute)
	defer cancelClone()
	heartbeat := newCloneHeartbeat(f.emitProgress, f.newTicker, cloneHeartbeatInterval, cancelClone)
	heartbeat.start()
	access := repositoryAccess{path: repositoryPath, lease: lease}
	reference := plumbing.NewBranchReferenceName(request.Target.Branch())
	if request.releaseCommit != "" {
		ref, exact := pinnedReleaseReference(references, request)
		access.release = &pinnedRelease{branch: reference, commit: request.releaseCommit, exact: exact}
		reference = ref
	}
	cloneErr := f.git.Clone(cloneCtx, access, git.CloneOptions{
		URL:               attempt.Source.BaseURL(),
		RemoteName:        "origin",
		ReferenceName:     reference,
		SingleBranch:      true,
		NoCheckout:        true,
		Depth:             1,
		RecurseSubmodules: git.NoRecurseSubmodules,
		Progress:          heartbeat,
		Tags:              git.NoTags,
		InsecureSkipTLS:   false,
		CABundle:          append([]byte(nil), f.caBundle...),
	})
	if errors.Is(cloneCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		cloneErr = errGitCloneBudgetExceeded
	}
	// 先停心跳并等待 goroutine 退出，再判定结果与发终态：保证终态之后不会再有迟到的 running。
	heartbeat.stop()
	if progressErr := heartbeat.Err(); progressErr != nil {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureOutput,
			f.outputError(errors.Join(progressErr, cloneErr)),
			true,
			lease,
		)
	}
	if ctxErr := ctx.Err(); ctxErr != nil || isCancellation(ctx, cloneErr) {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureCancelled,
			f.cancelledError(errors.Join(ctxErr, cloneErr)),
			true,
			lease,
		)
	}
	if errors.Is(cloneErr, git.ErrRepositoryAlreadyExists) {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureVerifierContract,
			newError(
				protocol.CodeUpdateStateAmbiguous,
				protocol.StageWorkspaceClone,
				messageForCode(protocol.CodeUpdateStateAmbiguous),
				map[string]any{},
				cloneErr,
			),
			false,
			lease,
		)
	}
	if cloneErr != nil {
		kind, details := fetchNetworkDiagnostics(cloneErr, "clone", failureClone)
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeRetrySameSource,
			kind,
			newError(
				protocol.CodeGitCloneFailed,
				protocol.StageWorkspaceClone,
				messageForCode(protocol.CodeGitCloneFailed),
				details,
				cloneErr,
			),
			true,
			lease,
		)
	}

	reportFetchStage(request, protocol.StageWorkspaceVerify)
	verification, verifyErr := f.verifier.Verify(ctx, VerificationRequest{
		lease:          lease,
		RepositoryPath: repositoryPath,
		Target:         request.Target,
		Source:         attempt.Source,
		AllowedSources: request.Plan.Sources(),
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureCancelled,
			f.cancelledError(errors.Join(ctxErr, verifyErr)),
			true,
			lease,
		)
	}
	if verifyErr != nil {
		code := protocol.CodeGitRepositoryInvalid
		kind := failureRepositoryInvalid
		var operationErr *Error
		if errors.As(verifyErr, &operationErr) && operationErr.Code() == protocol.CodeGitVersionMismatch {
			code = protocol.CodeGitVersionMismatch
			kind = failureVersionMismatch
		}
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeIntegrityFailure,
			kind,
			newError(
				code,
				protocol.StageWorkspaceVerify,
				messageForCode(code),
				map[string]any{},
				verifyErr,
			),
			true,
			lease,
		)
	}
	if err := verification.validate(); err != nil ||
		verification.Version() != request.Target.Version() ||
		verification.Branch() != request.Target.Branch() ||
		verification.SourceKey() != attempt.Source.Key() {
		return f.finishFailedAttempt(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureVerifierContract,
			newError(
				protocol.CodeInternalError,
				protocol.StageWorkspaceVerify,
				messageForCode(protocol.CodeInternalError),
				map[string]any{},
				ErrInvalidFetcher,
			),
			true,
			lease,
		)
	}
	if request.releaseCommit != "" && verification.Commit() != request.releaseCommit {
		return f.finishFailedAttempt(ctx, request, repositoryPath, mirror.OutcomeIntegrityFailure,
			failureVersionMismatch, newError(protocol.CodeGitVersionMismatch, protocol.StageWorkspaceVerify,
				messageForCode(protocol.CodeGitVersionMismatch), nil, errors.New("release commit differs from installation")), true, lease)
	}
	if err := f.bindRevision(ctx, access, verification); err != nil {
		return f.finishFailedAttempt(ctx, request, repositoryPath, mirror.OutcomeTargetFailure,
			failureRepositoryInvalid, invalidRepositoryError("version_mismatch", err), true, lease)
	}
	var directoryIdentity *filesystem.DirectoryIdentity
	if lease != nil {
		identityLease, ok := lease.(interface {
			Identity() *filesystem.DirectoryIdentity
		})
		if !ok {
			return f.finishFailedAttempt(
				ctx,
				request,
				repositoryPath,
				mirror.OutcomeTargetFailure,
				failureVerifierContract,
				newError(
					protocol.CodeUpdateStateAmbiguous,
					protocol.StageWorkspaceVerify,
					messageForCode(protocol.CodeUpdateStateAmbiguous),
					map[string]any{"reason": "directory_identity_unavailable"},
					errDirectoryIdentityMissing,
				),
				true,
				lease,
			)
		}
		directoryIdentity = identityLease.Identity()
		if directoryIdentity == nil {
			return f.finishFailedAttempt(
				ctx,
				request,
				repositoryPath,
				mirror.OutcomeTargetFailure,
				failureVerifierContract,
				newError(
					protocol.CodeUpdateStateAmbiguous,
					protocol.StageWorkspaceVerify,
					messageForCode(protocol.CodeUpdateStateAmbiguous),
					map[string]any{"reason": "directory_identity_unavailable"},
					errDirectoryIdentityMissing,
				),
				true,
				lease,
			)
		}
	}
	if captureDirectoryIdentity != nil {
		captureDirectoryIdentity(directoryIdentity)
	}
	if lease != nil {
		if closeErr := closeDirectoryLease(lease); closeErr != nil {
			return f.finishFailedAttemptWithIdentity(
				ctx,
				request,
				repositoryPath,
				mirror.OutcomeTargetFailure,
				failureCleanup,
				withRepositoryCloseDiagnostics(newError(
					protocol.CodeGitRepoCleanupFailed,
					protocol.StageWorkspaceCleanup,
					messageForCode(protocol.CodeGitRepoCleanupFailed),
					map[string]any{},
					closeErr,
				), closeErr),
				false,
				directoryIdentity,
			)
		}
		lease = nil
	}
	if err := f.emit(protocol.ProgressSucceeded, cloneProgressSuccessMessage); err != nil {
		return f.finishFailedAttemptWithIdentity(
			ctx,
			request,
			repositoryPath,
			mirror.OutcomeTargetFailure,
			failureOutput,
			f.outputError(err),
			true,
			directoryIdentity,
			lease,
		)
	}
	return mirror.AttemptOutcome{
		Kind:         mirror.OutcomeSucceeded,
		ActualCommit: verification.Commit(),
	}
}

func pinnedReleaseReference(references []*plumbing.Reference, request FetchRequest) (plumbing.ReferenceName, bool) {
	tag := plumbing.NewTagReferenceName(request.Target.Version())
	branch := plumbing.NewBranchReferenceName(request.Target.Branch())
	for _, ref := range references {
		if ref != nil && ref.Hash().String() == request.releaseCommit {
			if ref.Name() == tag || ref.Name().String() == tag.String()+"^{}" {
				return tag, false
			}
			if ref.Name() == branch {
				return branch, false
			}
		}
	}
	return branch, true
}

func (f *Fetcher) finishFailedAttempt(
	ctx context.Context,
	request FetchRequest,
	repositoryPath string,
	outcomeKind mirror.OutcomeKind,
	failureKind mirror.FailureKind,
	operationErr *Error,
	cleanup bool,
	leaseValues ...directoryLease,
) mirror.AttemptOutcome {
	return f.finishFailedAttemptWithIdentity(
		ctx,
		request,
		repositoryPath,
		outcomeKind,
		failureKind,
		operationErr,
		cleanup,
		nil,
		leaseValues...,
	)
}

func (f *Fetcher) finishFailedAttemptWithIdentity(
	ctx context.Context,
	request FetchRequest,
	repositoryPath string,
	outcomeKind mirror.OutcomeKind,
	failureKind mirror.FailureKind,
	operationErr *Error,
	cleanup bool,
	expectedIdentity *filesystem.DirectoryIdentity,
	leaseValues ...directoryLease,
) mirror.AttemptOutcome {
	var lease directoryLease
	if len(leaseValues) > 0 {
		lease = leaseValues[0]
	}
	if expectedIdentity == nil && lease != nil {
		if identityLease, ok := lease.(interface {
			Identity() *filesystem.DirectoryIdentity
		}); ok {
			expectedIdentity = identityLease.Identity()
		}
	}
	if lease != nil {
		if closeErr := closeDirectoryLease(lease); closeErr != nil {
			operationErr = withRepositoryCloseDiagnostics(newError(
				protocol.CodeGitRepoCleanupFailed,
				protocol.StageWorkspaceCleanup,
				messageForCode(protocol.CodeGitRepoCleanupFailed),
				map[string]any{},
				errors.Join(operationErr, closeErr),
			), closeErr)
			failureKind = failureCleanup
			outcomeKind = mirror.OutcomeTargetFailure
			cleanup = false
		}
	}
	status := protocol.ProgressFailed
	message := cloneProgressFailureMessage
	if operationErr.Code() == protocol.CodeOperationCancelled {
		status = protocol.ProgressCancelled
		message = cloneProgressCancelledMessage
	}
	if operationErr.Code() != protocol.CodeOutputWriteFailed {
		if emitErr := f.emit(status, message); emitErr != nil {
			operationErr = f.outputError(errors.Join(operationErr, emitErr))
			outcomeKind = mirror.OutcomeTargetFailure
			failureKind = failureOutput
		}
	}
	if cleanup {
		reportFetchStage(request, protocol.StageWorkspaceCleanup)
		if cleanupErr := f.cleanupTemporary(ctx, request, repositoryPath, expectedIdentity); cleanupErr != nil {
			if operationErr.Code() == protocol.CodeOutputWriteFailed ||
				operationErr.Code() == protocol.CodeOperationCancelled {
				operationErr = newError(
					operationErr.Code(),
					operationErr.Stage(),
					operationErr.Message(),
					operationErr.Details(),
					errors.Join(operationErr, cleanupErr),
				)
			} else {
				operationErr = newError(
					protocol.CodeGitRepoCleanupFailed,
					protocol.StageWorkspaceCleanup,
					messageForCode(protocol.CodeGitRepoCleanupFailed),
					map[string]any{},
					errors.Join(operationErr, cleanupErr),
				)
				failureKind = failureCleanup
				var cleanupFailure *Error
				if errors.As(cleanupErr, &cleanupFailure) {
					operationErr.diagnostics = cleanupFailure.diagnostics
				}
			}
			outcomeKind = mirror.OutcomeTargetFailure
		}
	}
	return failedOutcome(outcomeKind, failureKind, operationErr)
}

func closeDirectoryLease(lease directoryLease) error {
	if lease == nil {
		return nil
	}
	closeErrors := make([]error, 0, directoryCloseAttempts)
	for range directoryCloseAttempts {
		if err := lease.Close(); err != nil {
			closeErrors = append(closeErrors, err)
			continue
		}
		return nil
	}
	return errors.Join(closeErrors...)
}

func (f *Fetcher) cleanupTemporary(
	ctx context.Context,
	request FetchRequest,
	repositoryPath string,
	expectedIdentity *filesystem.DirectoryIdentity,
) error {
	cleanupCtx, cancel := f.cleanupContext(ctx)
	if cleanupCtx == nil || cancel == nil {
		return ErrInvalidFetcher
	}
	defer cancel()
	kind := filesystem.DeleteRepositoryUpdate
	if request.releaseCommit != "" {
		kind = filesystem.DeleteReleaseSourceStage
	}
	result, err := f.remover.RemoveTree(cleanupCtx, filesystem.DeleteRequest{
		Kind:             kind,
		Target:           repositoryPath,
		OperationID:      request.OperationID,
		Reason:           cloneCleanupReason,
		ExpectedIdentity: expectedIdentity,
	})
	if err != nil {
		return withRepositoryCleanupDiagnostics(newError(protocol.CodeGitRepoCleanupFailed, protocol.StageWorkspaceCleanup,
			messageForCode(protocol.CodeGitRepoCleanupFailed), map[string]any{}, fmt.Errorf("remove staged repository: %w", err)), kind, result)
	}
	if result.Partial || !result.AuditCompleted {
		return withRepositoryCleanupDiagnostics(newError(protocol.CodeGitRepoCleanupFailed, protocol.StageWorkspaceCleanup,
			messageForCode(protocol.CodeGitRepoCleanupFailed), map[string]any{}, errors.New("repository update cleanup is incomplete")), kind, result)
	}
	return nil
}

func (f *Fetcher) emit(status protocol.ProgressStatus, message string) error {
	return f.emitProgress(protocol.ProgressEvent{
		Stage:   protocol.StageWorkspaceClone,
		Status:  status,
		Message: message,
	})
}

func (f *Fetcher) outputError(cause error) *Error {
	return newError(
		protocol.CodeOutputWriteFailed,
		protocol.StageWorkspaceClone,
		messageForCode(protocol.CodeOutputWriteFailed),
		map[string]any{},
		cause,
	)
}

func (f *Fetcher) cancelledError(cause error) *Error {
	return newError(
		protocol.CodeOperationCancelled,
		protocol.StageWorkspaceClone,
		messageForCode(protocol.CodeOperationCancelled),
		map[string]any{},
		cause,
	)
}

func mapFetchFailure(
	ctx context.Context,
	cause error,
	reports []mirror.AttemptReport,
) *Error {
	details := attemptDetails(reports)
	priority := []protocol.Code{
		protocol.CodeOutputWriteFailed,
		protocol.CodeUpdateStateAmbiguous,
		protocol.CodeGitRepoCleanupFailed,
		protocol.CodeGitVersionMismatch,
		protocol.CodeGitRepositoryInvalid,
		protocol.CodeGitCloneFailed,
		protocol.CodeGitRemoteResolveFailed,
		protocol.CodeGitBranchNotFound,
	}
	if hasErrorCode(cause, protocol.CodeOutputWriteFailed) {
		return newError(
			protocol.CodeOutputWriteFailed,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeOutputWriteFailed),
			details,
			cause,
		)
	}
	// Rotator 会把 attempt 的错误和 context 一起包装；清理使用的是脱离业务
	// context 的独立 deadline，因此不能仅凭 errors.Is(DeadlineExceeded) 把它
	// 误报为普通取消。只有当前 attempt 明确进入 cleanup_failed 时才提升该码；
	// 若 Rotator 已将当前 attempt 标记为 cancelled，业务取消仍保持最高优先级。
	if ctx.Err() == nil && lastAttemptWasCleanupFailure(reports) &&
		hasErrorCode(cause, protocol.CodeGitRepoCleanupFailed) {
		return newError(
			protocol.CodeGitRepoCleanupFailed,
			protocol.StageWorkspaceCleanup,
			messageForCode(protocol.CodeGitRepoCleanupFailed),
			details,
			cause,
		)
	}
	if ctx.Err() != nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return newError(
			protocol.CodeOperationCancelled,
			protocol.StageWorkspaceClone,
			messageForCode(protocol.CodeOperationCancelled),
			details,
			cause,
		)
	}
	for _, code := range priority[1:] {
		if hasErrorCode(cause, code) {
			stage := protocol.StageWorkspaceClone
			if code == protocol.CodeGitRepoCleanupFailed {
				stage = protocol.StageWorkspaceCleanup
			} else if code == protocol.CodeGitVersionMismatch || code == protocol.CodeGitRepositoryInvalid {
				stage = protocol.StageWorkspaceVerify
			}
			return newError(code, stage, messageForCode(code), details, cause)
		}
	}
	var rotationErr *mirror.RotationError
	if errors.As(cause, &rotationErr) {
		code := rotationErr.Code()
		if code == protocol.CodeNetworkUnavailable || code == protocol.CodeMirrorExhausted {
			return newError(code, protocol.StageWorkspaceClone, messageForCode(code), details, cause)
		}
	}
	return newError(
		protocol.CodeInternalError,
		protocol.StageWorkspaceClone,
		messageForCode(protocol.CodeInternalError),
		details,
		cause,
	)
}

func lastAttemptWasCleanupFailure(reports []mirror.AttemptReport) bool {
	if len(reports) == 0 {
		return false
	}
	last := reports[len(reports)-1]
	return last.Outcome != mirror.OutcomeCancelled &&
		last.FailureKind == failureCleanup
}

func attemptDetails(reports []mirror.AttemptReport) map[string]any {
	attempts := make([]map[string]any, 0, len(reports))
	for _, report := range reports {
		attempts = append(attempts, map[string]any{
			"source":      report.SourceKey,
			"sourceTry":   report.SourceTry,
			"globalTry":   report.GlobalTry,
			"outcome":     report.Outcome.String(),
			"failureKind": report.FailureKind.String(),
			"durationMs":  max(int64(0), report.Duration.Milliseconds()),
		})
	}
	return map[string]any{"attempts": attempts}
}

func hasErrorCode(err error, code protocol.Code) bool {
	if err == nil {
		return false
	}
	if operationErr, ok := err.(*Error); ok && operationErr.Code() == code {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, nested := range wrapped.Unwrap() {
			if hasErrorCode(nested, code) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return hasErrorCode(wrapped.Unwrap(), code)
	}
	return false
}

func failedOutcome(
	kind mirror.OutcomeKind,
	failureKind mirror.FailureKind,
	err error,
) mirror.AttemptOutcome {
	return mirror.AttemptOutcome{
		Kind:        kind,
		FailureKind: failureKind,
		Err:         err,
	}
}

func containsBranch(references []*plumbing.Reference, branch string) bool {
	want := plumbing.NewBranchReferenceName(branch)
	for _, reference := range references {
		if reference != nil && reference.Name() == want {
			return true
		}
	}
	return false
}

func requireTemporaryAbsent(
	ctx context.Context,
	layout *config.Layout,
	path string,
) error {
	if ctx == nil {
		return fmt.Errorf("inspect repository update path: %w", ErrInvalidFetcher)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	inspection, err := filesystem.InspectManagedDirectory(ctx, layout, path)
	if err != nil {
		return fmt.Errorf("inspect repository update path: %w", err)
	}
	if inspection.Exists {
		return errors.New("repository update path already exists")
	}
	return nil
}

func prepareManagedDirectoryLease(
	ctx context.Context,
	layout *config.Layout,
	path string,
) (directoryLease, error) {
	return filesystem.PrepareManagedDirectory(ctx, layout, path)
}

func validCommit(commit string) bool {
	if len(commit) != 40 {
		return false
	}
	for i := 0; i < len(commit); i++ {
		character := commit[i]
		if (character >= '0' && character <= '9') ||
			(character >= 'a' && character <= 'f') {
			continue
		}
		return false
	}
	return true
}

func newCloneCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cloneCleanupTimeout)
}

func validFetcher(fetcher *Fetcher) bool {
	return fetcher != nil &&
		fetcher.layout != nil &&
		!nilDependency(fetcher.rotator) &&
		!nilDependency(fetcher.git) &&
		!nilDependency(fetcher.remover) &&
		!nilDependency(fetcher.verifier) &&
		fetcher.emitProgress != nil &&
		fetcher.cleanupContext != nil &&
		fetcher.newTicker != nil
}

func reportFetchStage(request FetchRequest, stage protocol.Stage) {
	if request.StageReporter != nil {
		request.StageReporter(stage)
	}
}

func nilDependency(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan,
		reflect.Func,
		reflect.Interface,
		reflect.Map,
		reflect.Pointer,
		reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

// cloneHeartbeat 在 go-git 传输期间按固定间隔发出不带数值的 workspace.clone running 事件。
//
// go-git 的 sideband 文本集中在握手阶段涌入，传输 packfile 的最长阶段没有任何输出，
// 因此脉冲不能按写入次数触发；这里只按时间报活。它同时充当 CloneOptions.Progress 的
// io.Writer 以保持传输协商不变，但写入内容一律丢弃——那是外部自然语言，可能含 URL 与凭据。
type cloneHeartbeat struct {
	emit      progressEmitter
	newTicker tickerFactory
	interval  time.Duration
	// abort 在协议输出失败时调用，用于取消传输；心跳自身不再继续发事件。
	abort func()

	// mu 保护 lastErr；goroutine 内写、stop 之后由调用方读。
	mu      sync.Mutex
	lastErr error

	stopOnce sync.Once
	quit     chan struct{}
	done     chan struct{}
}

func newCloneHeartbeat(
	emit progressEmitter,
	newTicker tickerFactory,
	interval time.Duration,
	abort func(),
) *cloneHeartbeat {
	return &cloneHeartbeat{
		emit:      emit,
		newTicker: newTicker,
		interval:  interval,
		abort:     abort,
		quit:      make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// start 启动心跳 goroutine。退出条件：Stop 被调用，或一次协议输出失败；
// 两条路径都会停止 ticker 并关闭 done。
func (h *cloneHeartbeat) start() {
	if h.emit == nil || h.newTicker == nil || h.interval <= 0 {
		h.setErr(ErrInvalidFetcher)
		close(h.done)
		return
	}
	ticks, stopTicker := h.newTicker(h.interval)
	go func() {
		defer close(h.done)
		defer stopTicker()
		for {
			select {
			case <-h.quit:
				return
			case <-ticks:
				if err := h.emit(protocol.ProgressEvent{
					Stage:   protocol.StageWorkspaceClone,
					Status:  protocol.ProgressRunning,
					Message: cloneProgressPulseMessage,
				}); err != nil {
					h.setErr(fmt.Errorf("emit clone progress: %w", err))
					if h.abort != nil {
						h.abort()
					}
					return
				}
			}
		}
	}()
}

// stop 通知心跳退出并阻塞到 goroutine 结束；可重复调用。
// 调用方必须在发终态事件前调用它，否则无法保证事件顺序。
func (h *cloneHeartbeat) stop() {
	h.stopOnce.Do(func() { close(h.quit) })
	<-h.done
}

// Write 满足 go-git 的 Progress 写入器契约：接受并丢弃 sideband 文本，不触发任何事件。
func (h *cloneHeartbeat) Write(payload []byte) (int, error) {
	return len(payload), nil
}

// Err 返回心跳期间发生的协议输出故障；应在 stop 之后读取。
func (h *cloneHeartbeat) Err() error {
	if h == nil {
		return ErrInvalidFetcher
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastErr
}

func (h *cloneHeartbeat) setErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastErr == nil {
		h.lastErr = err
	}
}

// newTimeTicker 是生产用的 tickerFactory，直接包装 time.NewTicker。
func newTimeTicker(interval time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(interval)
	return ticker.C, ticker.Stop
}

type goGitClient struct {
	policy checkoutPolicy
}

// cloneStorage 只暴露 go-git 必需的 Storer 方法，避免触发有截断 pack 句柄缺陷的快捷写入路径。
type cloneStorage struct {
	gitstorage.Storer
	init func() error
}

func (s cloneStorage) Init() error {
	return s.init()
}

func (goGitClient) ListReferences(
	ctx context.Context,
	sourceURL string,
	caBundle []byte,
) ([]*plumbing.Reference, error) {
	remote := git.NewRemote(memory.NewStorage(), &gitcfg.RemoteConfig{
		Name: "origin",
		URLs: []string{sourceURL},
	})
	return remote.ListContext(ctx, &git.ListOptions{
		InsecureSkipTLS: false,
		CABundle:        append([]byte(nil), caBundle...),
	})
}

func (c goGitClient) Clone(
	ctx context.Context,
	access repositoryAccess,
	options git.CloneOptions,
) (returnErr error) {
	if !c.policy.valid() || !options.NoCheckout {
		return errInvalidCheckoutPolicy
	}
	files, err := openGitFiles(ctx, access)
	if err != nil {
		return fmt.Errorf("open git filesystem: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, files.close()) }()
	diskStore := gitfilesystem.NewStorage(files.metadata, gitcache.NewObjectLRUDefault())
	store := cloneStorage{
		Storer: diskStore,
		init:   diskStore.Init,
	}
	var repository *git.Repository
	if access.release != nil && access.release.exact {
		repository, err = fetchPinnedRelease(ctx, store, files, options, *access.release)
	} else {
		repository, err = git.CloneContext(ctx, store, files.worktree, &options)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	head, err := repository.Head()
	if err != nil {
		return fmt.Errorf("read cloned HEAD: %w", err)
	}
	if access.release != nil && options.ReferenceName.IsTag() {
		if err := repository.Storer.SetReference(plumbing.NewHashReference(access.release.branch, head.Hash())); err != nil {
			return err
		}
		if err := repository.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, access.release.branch)); err != nil {
			return err
		}
		if err := repository.Storer.RemoveReference(options.ReferenceName); err != nil {
			return err
		}
	}
	commit, err := repository.CommitObject(head.Hash())
	if err != nil {
		return fmt.Errorf("read cloned commit: %w", err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return fmt.Errorf("read cloned tree: %w", err)
	}
	patterns, err := c.policy.patterns(tree)
	if err != nil {
		return fmt.Errorf("build sparse checkout: %w", err)
	}
	clonedWorktree, err := repository.Worktree()
	if err != nil {
		return fmt.Errorf("open cloned worktree: %w", err)
	}
	if err := clonedWorktree.ResetSparsely(&git.ResetOptions{
		Mode:   git.HardReset,
		Commit: head.Hash(),
	}, patterns); err != nil {
		return fmt.Errorf("sparse checkout repository: %w", err)
	}
	return ctx.Err()
}

func fetchPinnedRelease(ctx context.Context, store cloneStorage, files gitFiles, options git.CloneOptions, release pinnedRelease) (*git.Repository, error) {
	repository, err := git.InitWithOptions(store, files.worktree, git.InitOptions{DefaultBranch: release.branch})
	if err != nil {
		return nil, err
	}
	remote, err := repository.CreateRemote(&gitcfg.RemoteConfig{Name: options.RemoteName, URLs: []string{options.URL}})
	if err != nil {
		return nil, err
	}
	err = remote.FetchContext(ctx, &git.FetchOptions{
		RefSpecs: []gitcfg.RefSpec{gitcfg.RefSpec("+" + release.commit + ":" + release.branch.String())},
		Depth:    options.Depth, Tags: git.NoTags, Progress: options.Progress, CABundle: options.CABundle,
	})
	if err != nil {
		return nil, err
	}
	return repository, nil
}

var _ gitClient = goGitClient{}
