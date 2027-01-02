package cli

import (
	"context"
	"errors"
	"os"

	"github.com/spf13/cobra"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

// bootstrapCommand 注册固定顺序的 M5 准备编排。
func bootstrapCommand(deps *deps) *cobra.Command {
	command := &cobra.Command{
		Use:   "bootstrap",
		Short: "准备受管后端环境",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			deps.exitCode = runOperationWithStdinCancel(
				deps.ctx,
				deps,
				commandPath(cmd),
				protocol.StageBootstrap,
				[]string{string(protocol.CapabilityStdinCancel), string(protocol.CapabilityStateV1)},
				func(ctx context.Context, emitter *protocol.Emitter) (success sessionSuccess, returnErr error) {
					return runBootstrap(ctx, deps, cmd, emitter)
				},
			)
			return nil
		},
	}
	command.Flags().String("version", "", "目标版本（例如 v5.4.0-beta.1）")
	command.Flags().Bool("if-needed", false, "仅在仓库更新或环境未就绪时同步依赖")
	command.Flags().Bool("reuse-ready-environment", false, "复验并复用健康环境，不改变目标仓库查询")
	return command
}

func runBootstrap(
	ctx context.Context,
	deps *deps,
	command *cobra.Command,
	emitter *protocol.Emitter,
) (success sessionSuccess, returnErr error) {
	ifNeeded, err := command.Flags().GetBool("if-needed")
	if err != nil {
		return sessionSuccess{}, err
	}
	reuseReadyEnvironment, err := command.Flags().GetBool("reuse-ready-environment")
	if err != nil {
		return sessionSuccess{}, err
	}
	version, err := command.Flags().GetString("version")
	if err != nil || version == "" {
		return sessionSuccess{}, &commandError{
			code:    protocol.CodeInvalidVersion,
			stage:   protocol.StageBootstrap,
			message: "目标版本无效",
			details: map[string]any{},
			cause:   errors.New("bootstrap requires exactly one version"),
		}
	}
	target, err := gitrepo.ParseTarget(version)
	if err != nil {
		return sessionSuccess{}, &commandError{
			code:    protocol.CodeInvalidVersion,
			stage:   protocol.StageBootstrap,
			message: "目标版本无效",
			details: map[string]any{},
			cause:   err,
		}
	}
	store, err := deps.options.environmentStateStoreFactory(ctx, deps.global.layout, deps.options.clock)
	if err != nil {
		return sessionSuccess{}, stateStoreError(protocol.StageBootstrap, err)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, stateStoreError(protocol.StageWorkspaceCleanup, closeErr))
		}
	}()
	lease, coordinator, err := acquireMutation(ctx, deps)
	if err != nil {
		return sessionSuccess{}, err
	}
	defer func() {
		if closeErr := closeMutation(lease, coordinator); closeErr != nil {
			returnErr = errors.Join(returnErr, mutationCloseError(closeErr))
		}
	}()
	if err := requireLegacyDependencyEnvironment(deps.global.layout, protocol.StageBootstrap); err != nil {
		return sessionSuccess{}, err
	}
	if err := recoverPreparationTransaction(ctx, store, deps.global.layout, recoveryMode{bootstrap: true}); err != nil {
		return sessionSuccess{}, err
	}
	initial, err := readEnvironmentOrUninitialized(ctx, store)
	if err != nil {
		return sessionSuccess{}, err
	}
	machine, err := protocol.NewLifecycleMachine(initial.Status)
	if err != nil {
		return sessionSuccess{}, err
	}
	service, err := deps.options.environmentFactory(deps.global.layout)
	if err != nil {
		return sessionSuccess{}, err
	}
	operationLogger, err := openM5Logger(ctx, deps, "bootstrap", emitter.OperationID())
	if err != nil {
		return sessionSuccess{}, err
	}
	defer func() {
		if closeErr := operationLogger.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, stateStoreError(protocol.StageWorkspaceCleanup, closeErr))
		}
	}()
	uvTransaction, err := beginM5Transaction(
		ctx,
		store,
		emitter.OperationID(),
		"bootstrap",
		version,
		protocol.StageUVCheck,
	)
	if err != nil {
		return sessionSuccess{}, err
	}
	uvTransactionActive := true
	defer func() {
		if !uvTransactionActive || retainM5TransactionOnFailure(returnErr) {
			return
		}
		cleanupContext, cancelCleanup := m5TransactionCleanupContext(ctx)
		defer cancelCleanup()
		if cleanupErr := removeM5Transaction(cleanupContext, store, uvTransaction); cleanupErr != nil {
			returnErr = errors.Join(cleanupErr, returnErr)
		}
	}()

	if err := transitionM5State(emitter, machine, protocol.StageUVCheck, protocol.StatePreparingUV, "正在准备固定版本 uv"); err != nil {
		return sessionSuccess{}, err
	}
	if err := advanceM5Transaction(ctx, store, &uvTransaction, protocol.StageUVDownload); err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StageUVDownload, protocol.ProgressRunning, "正在准备固定版本 uv"); err != nil {
		return sessionSuccess{}, err
	}
	uvExecutable, err := ensureM5UV(
		ctx,
		service,
		emitter.OperationID(),
		deps.global.mirrorPolicy,
		uvLogLine(operationLogger),
		uvDownloadProgress(emitter),
	)
	if err != nil {
		revision, _ := activeEnvironmentRevision(initial)
		failure := persistM5FailureWithLifecycle(
			ctx,
			emitter,
			store,
			deps.global.layout,
			initial,
			revision,
			"",
			uv.PythonSpec{},
			operationLogger,
			machine,
			protocol.StageUVDownload,
			err,
		)
		return sessionSuccess{}, failure
	}
	if err := advanceM5Transaction(ctx, store, &uvTransaction, protocol.StageUVVerify); err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StageUVVerify, protocol.ProgressSucceeded, "固定版本 uv 已校验"); err != nil {
		return sessionSuccess{}, err
	}
	transactionCleanupContext, cancelTransactionCleanup := m5TransactionCleanupContext(ctx)
	removeErr := removeM5Transaction(transactionCleanupContext, store, uvTransaction)
	cancelTransactionCleanup()
	if removeErr != nil {
		return sessionSuccess{}, removeErr
	}
	uvTransactionActive = false
	if err := transitionM5State(emitter, machine, protocol.StageWorkspaceCheck, protocol.StateSyncingRepository, "正在同步后端仓库"); err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StageWorkspaceClone, protocol.ProgressRunning, "正在同步后端仓库"); err != nil {
		return sessionSuccess{}, err
	}

	workspace, err := deps.options.workspaceFactory(deps.global.layout)
	if err != nil {
		return sessionSuccess{}, err
	}
	control := workspaceControlFromContext(ctx)
	binding := &workspaceLogBinding{}
	workspaceResult, err := workspace.Sync(ctx, gitrepo.SyncRequest{
		UseCurrent:    target.Branch() != "dev" || ifNeeded,
		Target:        target,
		Policy:        deps.global.mirrorPolicy,
		OperationID:   emitter.OperationID(),
		PID:           uint32(os.Getpid()),
		MutationLease: lease,
		Emitter:       directWorkspaceEmitter{emitter: emitter, suppressWorkspaceStates: true},
		LoggerFactory: func(loggerContext context.Context, commandName, operationID string) (gitrepo.OperationLogger, error) {
			logger, loggerErr := deps.options.workspaceLoggerFactory(
				loggerContext,
				deps.global.layout,
				deps.io.Err,
				commandName,
				operationID,
				deps.options.clock,
			)
			if loggerErr == nil {
				binding.Set(logger)
				deps.opLog.Set(logger)
			}
			return logger, loggerErr
		},
		Auditor: binding,
		Clock:   deps.options.clock,
		StageReporter: func(stage protocol.Stage) {
			if control != nil {
				control.SetStage(stage)
			}
		},
		ControlCommandID: func() string {
			if control == nil {
				return ""
			}
			return control.CommandID()
		},
		DeferSourceCheck: ifNeeded && !reuseReadyEnvironment,
	})
	if err != nil {
		if committed := findCommittedOperationError(err); committed != nil {
			return sessionSuccess{}, errors.Join(
				err,
				transitionM5State(emitter, machine, protocol.StageWorkspaceSwap, protocol.StateEnvironmentBroken, "仓库已替换，运行环境已失效"),
			)
		}
		return sessionSuccess{}, errors.Join(
			err,
			rollbackM5Preparation(emitter, machine, protocol.StageWorkspaceCleanup, "仓库同步未改变当前工作区"),
		)
	}
	if err := emitM5Progress(emitter, protocol.StageWorkspaceClone, protocol.ProgressSucceeded, "后端仓库已同步"); err != nil {
		return sessionSuccess{}, err
	}
	revision := workspaceResult.Revision
	if revision.Version() == "" || revision.Commit() == "" {
		return sessionSuccess{}, &commandError{
			code:    protocol.CodeGitRepositoryInvalid,
			stage:   protocol.StageWorkspaceVerify,
			message: "同步后未取得有效仓库版本",
			details: map[string]any{},
			cause:   errors.New("workspace sync returned an empty revision"),
		}
	}
	// 结构完整仍可能指向失效的基础 Python，或已被重建成缺包的空环境；
	// 交给 --no-sync 启动之前必须让 uv 复验实际解释器与锁定依赖。
	venvIntact := filesystem.InspectVenv(deps.global.layout).Intact
	if (ifNeeded || reuseReadyEnvironment) && venvIntact && !workspaceResult.Changed && workspaceResult.Status == protocol.StateReadyToStart &&
		initial.Status == protocol.StateReadyToStart && initial.LastSuccessful.Version == revision.Version() && initial.LastSuccessful.Commit == revision.Commit() {
		ready, spec, err := checkBootstrapReadiness(ctx, deps, service, emitter, revision, operationLogger, reuseReadyEnvironment)
		if err != nil {
			if errors.Is(err, filesystem.ErrExecutableArchitecture) &&
				findOperationErrorCode(err, protocol.CodeDependencySyncFailed) != nil {
				return sessionSuccess{}, persistM5FailureWithLifecycle(ctx, emitter, store, deps.global.layout, initial,
					revision, uvExecutable, spec, operationLogger, machine, protocol.StageDependenciesCheck, err)
			}
			return sessionSuccess{}, errors.Join(err, rollbackM5Preparation(emitter, machine, protocol.StageDependenciesCheck, "运行环境检查未完成"))
		}
		if ready {
			if err := rollbackM5Preparation(emitter, machine, protocol.StageBootstrap, "当前运行环境已就绪"); err != nil {
				return sessionSuccess{}, err
			}
			details := map[string]any{"version": revision.Version(), "branch": revision.Branch(), "commit": revision.Commit()}
			if !workspaceResult.SourceCheckDeferred {
				details["unchanged"] = true
			}
			return sessionSuccess{message: "当前运行环境已就绪", status: string(protocol.StateReadyToStart), details: details}, nil
		}
	}
	if err := transitionM5State(emitter, machine, protocol.StagePythonCheck, protocol.StatePreparingPython, "正在准备受管 Python"); err != nil {
		return sessionSuccess{}, err
	}
	transaction, err := beginM5Transaction(
		ctx,
		store,
		emitter.OperationID(),
		"bootstrap",
		revision.Version(),
		protocol.StagePythonCheck,
	)
	if err != nil {
		return sessionSuccess{}, err
	}
	transactionActive := true
	defer func() {
		if !transactionActive || retainM5TransactionOnFailure(returnErr) {
			return
		}
		cleanupContext, cancelCleanup := m5TransactionCleanupContext(ctx)
		defer cancelCleanup()
		if cleanupErr := removeM5Transaction(cleanupContext, store, transaction); cleanupErr != nil {
			returnErr = errors.Join(cleanupErr, returnErr)
		}
	}()
	if err := emitM5Progress(emitter, protocol.StagePythonCheck, protocol.ProgressRunning, "正在读取项目 Python 契约"); err != nil {
		return sessionSuccess{}, err
	}
	pythonSpec, err := service.ReadPythonSpec(ctx, deps.global.layout.RepoDir())
	if err != nil {
		return sessionSuccess{}, persistM5FailureWithLifecycle(ctx, emitter, store, deps.global.layout, initial, revision, uvExecutable, uv.PythonSpec{}, operationLogger, machine, protocol.StagePythonCheck, err)
	}
	if err := advanceM5Transaction(ctx, store, &transaction, protocol.StagePythonInstall); err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StagePythonInstall, protocol.ProgressRunning, "正在准备受管 Python"); err != nil {
		return sessionSuccess{}, err
	}
	pythonResult, err := service.PreparePython(ctx, uv.PythonRequest{
		ProjectDir:       deps.global.layout.RepoDir(),
		PythonInstallDir: deps.global.layout.PythonDir(),
		ProjectEnvDir:    deps.global.layout.VenvDir(),
		CacheDir:         deps.global.layout.UVCacheDir(),
		Branch:           revision.Branch(),
		Commit:           revision.Commit(),
		MirrorPolicy:     deps.global.mirrorPolicy,
		Line:             uvLogLine(operationLogger),
		Progress:         relayProgress(emitter, protocol.StagePythonInstall, "正在下载受管 Python"),
		RelayLog:         relayLog(operationLogger),
	})
	if err != nil {
		return sessionSuccess{}, persistM5FailureWithLifecycle(ctx, emitter, store, deps.global.layout, initial, revision, uvExecutable, pythonSpec, operationLogger, machine, protocol.StagePythonInstall, err)
	}
	if err := emitM5Progress(emitter, protocol.StagePythonInstall, protocol.ProgressSucceeded, "受管 Python 已就绪"); err != nil {
		return sessionSuccess{}, err
	}
	if err := advanceM5Transaction(ctx, store, &transaction, protocol.StageDependenciesCheck); err != nil {
		return sessionSuccess{}, err
	}
	if err := transitionM5State(emitter, machine, protocol.StageDependenciesSync, protocol.StateSyncingEnvironment, "正在同步锁定依赖"); err != nil {
		return sessionSuccess{}, err
	}
	if err := advanceM5Transaction(ctx, store, &transaction, protocol.StageDependenciesSync); err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StageDependenciesSync, protocol.ProgressRunning, "正在同步锁定依赖"); err != nil {
		return sessionSuccess{}, err
	}
	dependencyResult, err := service.SyncDependencies(ctx, uv.DependenciesRequest{
		ProjectDir:    deps.global.layout.RepoDir(),
		ProjectEnvDir: deps.global.layout.VenvDir(),
		PythonVersion: pythonResult.Spec.Version.String(),
		OperationID:   emitter.OperationID(),
		Branch:        revision.Branch(),
		Commit:        revision.Commit(),
		MirrorPolicy:  deps.global.mirrorPolicy,
		Line:          uvLogLine(operationLogger),
		Attempt:       mirrorAttemptProgress(emitter),
		Progress:      relayProgress(emitter, protocol.StageDependenciesSync, "正在下载锁定依赖"),
		RelayLog:      relayLog(operationLogger),
	})
	if err != nil {
		return sessionSuccess{}, persistM5FailureWithLifecycle(ctx, emitter, store, deps.global.layout, initial, revision, uvExecutable, pythonResult.Spec, operationLogger, machine, protocol.StageDependenciesSync, err)
	}
	if err := emitM5Progress(emitter, protocol.StageDependenciesSync, protocol.ProgressSucceeded, "锁定依赖已同步"); err != nil {
		return sessionSuccess{}, err
	}
	if reuseReadyEnvironment {
		// uv sync 退出 0 仍可能留下失效的基础解释器；新路径在写入 ready 前严格复验，
		// 不把复验失败再折回准备，也不自动删除用户环境。
		if err := emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressRunning, "正在复验准备后的运行环境"); err != nil {
			return sessionSuccess{}, persistM5FailureWithLifecycle(ctx, emitter, store, deps.global.layout, initial, revision, uvExecutable, pythonResult.Spec, operationLogger, machine, protocol.StageDependenciesCheck, err)
		}
		offline, err := mirror.NewPolicy(mirror.PolicySpec{Offline: true})
		if err != nil {
			return sessionSuccess{}, err
		}
		verified, err := service.CheckDependencies(ctx, uv.DependenciesRequest{
			ProjectDir: deps.global.layout.RepoDir(), ProjectEnvDir: deps.global.layout.VenvDir(),
			PythonVersion: pythonResult.Spec.Version.String(), OperationID: emitter.OperationID(),
			Branch: revision.Branch(), Commit: revision.Commit(), MirrorPolicy: offline, Line: uvLogLine(operationLogger),
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		if err == nil && (!verified.LockfileChecked || !verified.Synchronized) {
			err = &commandError{
				code: protocol.CodeDependencySyncFailed, stage: protocol.StageDependenciesCheck,
				message: "准备后未确认运行环境就绪", details: map[string]any{},
				cause: errors.New("prepared environment did not pass dependency readiness check"),
			}
		}
		if err != nil {
			return sessionSuccess{}, persistM5FailureWithLifecycle(ctx, emitter, store, deps.global.layout, initial, revision, uvExecutable, pythonResult.Spec, operationLogger, machine, protocol.StageDependenciesCheck, err)
		}
		if err := emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressSucceeded, "准备后的运行环境检查通过"); err != nil {
			return sessionSuccess{}, err
		}
	}
	ready, err := store.NewReadyEnvironment(revision.Version(), revision.Commit())
	if err != nil {
		return sessionSuccess{}, stateStoreError(protocol.StageDependenciesSync, err)
	}
	if err := store.WriteEnvironment(ctx, ready); err != nil {
		return sessionSuccess{}, stateStoreError(protocol.StageDependenciesSync, err)
	}
	transactionCleanupContext, cancelTransactionCleanup = m5TransactionCleanupContext(ctx)
	removeErr = removeM5Transaction(transactionCleanupContext, store, transaction)
	cancelTransactionCleanup()
	if removeErr != nil {
		return sessionSuccess{}, removeErr
	}
	transactionActive = false
	if err := transitionM5State(emitter, machine, protocol.StageDependenciesSync, protocol.StateReadyToStart, "运行环境已就绪"); err != nil {
		return sessionSuccess{}, err
	}
	details := map[string]any{
		"version":         revision.Version(),
		"branch":          revision.Branch(),
		"commit":          revision.Commit(),
		"uvExecutable":    uvExecutable,
		"uvVersion":       uv.FixedVersion,
		"pythonVersion":   pythonResult.Spec.Version.String(),
		"lockfileChecked": dependencyResult.LockfileChecked,
		"synchronized":    dependencyResult.Synchronized,
		// bootstrap 同样跑 uv sync，因此和 dependencies sync 一样报告本次
		// 实际使用的镜像源（C10 第 7 条）；否则首装失败时调用方无从判断
		// 装的是哪个源。
		"sourceKind":    dependencyResult.SourceKind,
		"source":        dependencyResult.Source,
		"attemptCount":  dependencyResult.AttemptCount,
		"lockRewritten": dependencyResult.LockRewritten,
	}
	details = withRelayDetails(details, "relay", dependencyResult.Relay)
	details = withRelayDetails(details, "pythonRelay", pythonResult.Relay)
	return sessionSuccess{
		message: "运行环境准备完成",
		status:  string(protocol.StateReadyToStart),
		details: details,
	}, nil
}

func checkBootstrapReadiness(
	ctx context.Context,
	deps *deps,
	service environmentService,
	emitter *protocol.Emitter,
	revision gitrepo.Revision,
	logger workspaceLogger,
	checkManagedPython bool,
) (bool, uv.PythonSpec, error) {
	var spec uv.PythonSpec
	if err := emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressRunning, "正在检查当前运行环境"); err != nil {
		return false, spec, err
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{Offline: true})
	if err != nil {
		return false, spec, err
	}
	if checkManagedPython {
		python, err := service.CheckPython(ctx, uv.PythonRequest{
			ProjectDir: deps.global.layout.RepoDir(), PythonInstallDir: deps.global.layout.PythonDir(),
			ProjectEnvDir: deps.global.layout.VenvDir(), CacheDir: deps.global.layout.UVCacheDir(),
			Branch: revision.Branch(), Commit: revision.Commit(), MirrorPolicy: policy, Line: uvLogLine(logger),
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, spec, ctxErr
		}
		if err != nil {
			if !bootstrapCheckNeedsPreparation(err, protocol.CodePythonVersionMismatch) {
				return false, spec, err
			}
			return false, spec, emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressFailed, "受管 Python 未就绪，正在重新准备")
		}
		spec = python.Spec
	} else {
		spec, err = service.ReadPythonSpec(ctx, deps.global.layout.RepoDir())
		if err != nil {
			return false, spec, err
		}
	}
	result, err := service.CheckDependencies(ctx, uv.DependenciesRequest{
		ProjectDir: deps.global.layout.RepoDir(), ProjectEnvDir: deps.global.layout.VenvDir(),
		PythonVersion: spec.Version.String(), OperationID: emitter.OperationID(),
		Branch: revision.Branch(), Commit: revision.Commit(), MirrorPolicy: policy,
		Line: uvLogLine(logger),
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, spec, ctxErr
	}
	if err != nil {
		if !bootstrapCheckNeedsPreparation(err, protocol.CodeDependencySyncFailed) {
			return false, spec, err
		}
		return false, spec, emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressFailed, "当前运行环境未同步，正在重新准备")
	}
	if !result.LockfileChecked || !result.Synchronized {
		return false, spec, emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressFailed, "未确认运行环境就绪，正在重新准备")
	}
	return true, spec, emitM5Progress(emitter, protocol.StageDependenciesCheck, protocol.ProgressSucceeded, "当前运行环境检查通过")
}

// bootstrapCheckNeedsPreparation 只将已完成的 uv 不健康检查归入准备，保留执行与输出故障。
func bootstrapCheckNeedsPreparation(err error, code protocol.Code) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		findOperationErrorCode(err, protocol.CodeOutputWriteFailed) != nil {
		return false
	}
	if executionErr := findOperationErrorCode(err, protocol.CodeUVExecFailed); executionErr != nil && executionErr.Details()["failureKind"] != "nonzero_exit" {
		return false
	}
	failure := findOperationErrorCode(err, code)
	return failure != nil && detailsExitCode(failure.Details()) > 0
}

type directWorkspaceEmitter struct {
	emitter                 *protocol.Emitter
	suppressWorkspaceStates bool
}

func (e directWorkspaceEmitter) EmitProgress(event protocol.ProgressEvent) error {
	return e.emitter.EmitProgress(event)
}

func (e directWorkspaceEmitter) EmitState(event protocol.StateEvent) error {
	if e.suppressWorkspaceStates {
		// workspace sync 的稳定状态由 M4 持久化，但 bootstrap 必须拥有整条
		// M5 生命周期的唯一事件序列，避免 swap 后的 environment_broken 或
		// no-op 的旧稳定态打断 preparing_python 等后续迁移。
		return nil
	}
	return e.emitter.EmitState(event)
}

var _ gitrepo.WorkspaceEmitter = directWorkspaceEmitter{}
