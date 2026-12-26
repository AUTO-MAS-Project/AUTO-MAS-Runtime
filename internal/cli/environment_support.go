package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/logging"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

const m5TransactionCleanupTimeout = 30 * time.Second

func beginM5Transaction(
	ctx context.Context,
	store environmentStateStore,
	operationID string,
	command string,
	targetVersion string,
	stage protocol.Stage,
) (state.TransactionState, error) {
	transaction, err := store.NewTransaction(state.TransactionMutation, state.TransactionInput{
		OperationID:   operationID,
		Command:       command,
		PID:           uint32(os.Getpid()),
		TargetVersion: targetVersion,
		Stage:         stage,
	})
	if err != nil {
		return state.TransactionState{}, stateStoreError(stage, err)
	}
	if err := store.WriteTransaction(ctx, state.TransactionMutation, transaction); err != nil {
		return state.TransactionState{}, stateStoreError(stage, err)
	}
	return transaction, nil
}

func advanceM5Transaction(
	ctx context.Context,
	store environmentStateStore,
	transaction *state.TransactionState,
	stage protocol.Stage,
) error {
	if transaction == nil {
		return stateStoreError(stage, errors.New("m5 transaction is unavailable"))
	}
	transaction.Stage = stage
	if err := store.WriteTransaction(ctx, state.TransactionMutation, *transaction); err != nil {
		return stateStoreError(stage, err)
	}
	return nil
}

func removeM5Transaction(
	ctx context.Context,
	store environmentStateStore,
	expected state.TransactionState,
) error {
	err := store.RemoveOwnedTransaction(ctx, state.TransactionMutation, expected)
	if errors.Is(err, state.ErrNotFound) {
		return nil
	}
	if err != nil {
		return stateStoreError(protocol.StageWorkspaceCleanup, err)
	}
	return nil
}

// recoverM5Transaction 在取得 mutation 租约后处理上次进程留下的单槽事务。
// 只有 PID 已退出且 Mutex 已确认空闲时才允许恢复；危险阶段必须先把稳定状态
// 失效为 environment_broken，再条件删除事务。默认保留 workspace 现场。
func recoverM5Transaction(ctx context.Context, store environmentStateStore, layout *config.Layout) error {
	return recoverPreparationTransaction(ctx, store, layout, nil)
}

func recoverPreparationTransaction(
	ctx context.Context, store environmentStateStore, layout *config.Layout,
	checkWorkspace func(state.TransactionState) error,
) error {
	if store == nil || layout == nil {
		return stateStoreError(protocol.StageWorkspaceCleanup, errors.New("m5 state store is unavailable"))
	}
	snapshot, err := store.ReadTransaction(ctx, state.TransactionMutation)
	if errors.Is(err, state.ErrNotFound) {
		return nil
	}
	if err != nil {
		return stateStoreError(protocol.StageWorkspaceCleanup, err)
	}
	transaction := snapshot.State()
	inspection := state.InspectTransaction(
		ctx,
		state.TransactionMutation,
		transaction,
		state.NewSystemPIDProbe(),
		m5FreeMutexProbe{},
	)
	if inspection.ProbeError != nil {
		return stateStoreError(transaction.Stage, inspection.ProbeError)
	}
	switch inspection.Activity {
	case state.ActivityStale:
		owned, invalidatesEnvironment := classifyStaleM5Stage(transaction.Stage)
		if !owned {
			if transaction.Command != "workspace sync" || checkWorkspace == nil {
				return staleM5TransactionOwnershipError(transaction)
			}
			if err := checkWorkspace(transaction); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		cleanupContext, cancelCleanup := m5TransactionCleanupContext(ctx)
		defer cancelCleanup()
		if invalidatesEnvironment {
			if err := persistStaleM5BrokenState(cleanupContext, store, layout, transaction); err != nil {
				return err
			}
		}
		if err := store.RemoveTransaction(cleanupContext, snapshot); err != nil {
			return stateStoreError(protocol.StageWorkspaceCleanup, err)
		}
		return nil
	case state.ActivityActive, state.ActivityInconsistent, state.ActivityUnknown:
		return &commandError{
			code:    protocol.CodeMutationInProgress,
			stage:   transaction.Stage,
			message: "已有运行中的环境变更操作",
			details: map[string]any{"command": transaction.Command, "pid": transaction.PID},
			cause:   errors.New("m5 mutation transaction is still active"),
		}
	default:
		return stateStoreError(protocol.StageWorkspaceCleanup, errors.New("m5 transaction activity is invalid"))
	}
}

// bootstrap 会在同一 mutation 租约内继续执行 gitrepo 恢复，保留 update.json 供其核对。
func bootstrapWorkspaceRecovery(tx state.TransactionState) error {
	switch tx.Stage {
	case protocol.StageWorkspaceCheck, protocol.StageWorkspaceClone, protocol.StageWorkspaceVerify,
		protocol.StageWorkspaceSwap, protocol.StageWorkspaceCleanup:
		return nil
	default:
		return staleM5TransactionOwnershipError(tx)
	}
}

// 旧版同步在写入或移除 update.json 的前后可能只留下 mutation。
// ensure 不执行换入恢复，只有能证明现役仓库未变且无待处理目录时才能释放该记录。
func checkInterruptedClone(
	ctx context.Context, store environmentStateStore, layout *config.Layout,
	factory workspaceFactory, tx state.TransactionState,
) error {
	if tx.Stage != protocol.StageWorkspaceClone {
		return staleM5TransactionOwnershipError(tx)
	}
	if _, err := store.ReadTransaction(ctx, state.TransactionUpdate); !errors.Is(err, state.ErrNotFound) {
		if err != nil {
			return stateStoreError(tx.Stage, err)
		}
		return staleM5TransactionOwnershipError(tx)
	}
	for _, dir := range []func(string) (string, error){layout.RepoUpdateDir, layout.RepoPreviousDir} {
		path, err := dir(tx.OperationID)
		if err != nil {
			return stateStoreError(tx.Stage, err)
		}
		entry, err := filesystem.InspectManagedDirectory(ctx, layout, path)
		if err != nil {
			return stateStoreError(tx.Stage, err)
		}
		if entry.Exists {
			return staleM5TransactionOwnershipError(tx)
		}
	}
	current, err := readEnvironmentOrUninitialized(ctx, store)
	if err != nil {
		return err
	}
	if current.Status != protocol.StateReadyToStart {
		return staleM5TransactionOwnershipError(tx)
	}
	workspace, err := factory(layout)
	if err != nil {
		return err
	}
	check, err := workspace.Check(ctx)
	if err != nil {
		return err
	}
	if !check.Healthy || check.Version != current.LastSuccessful.Version || check.Commit != current.LastSuccessful.Commit {
		return staleM5TransactionOwnershipError(tx)
	}
	return nil
}

func classifyStaleM5Stage(stage protocol.Stage) (owned bool, invalidatesEnvironment bool) {
	switch stage {
	case protocol.StageBootstrap, protocol.StageRepair,
		protocol.StageUVCheck, protocol.StagePythonCheck,
		protocol.StageDependenciesCheck:
		return true, false
	case protocol.StageUVDownload, protocol.StageUVVerify,
		protocol.StagePythonInstall, protocol.StageDependenciesSync,
		protocol.StageDependenciesRebuild:
		return true, true
	default:
		return false, false
	}
}

func persistStaleM5BrokenState(
	ctx context.Context,
	store environmentStateStore,
	layout *config.Layout,
	transaction state.TransactionState,
) error {
	current, err := store.ReadEnvironment(ctx)
	if errors.Is(err, state.ErrNotFound) {
		// 首次安装还没有稳定 ready 声明，无需构造不存在的 active revision。
		return nil
	}
	if err != nil {
		return stateStoreError(transaction.Stage, err)
	}
	revision, ok := activeEnvironmentRevision(current)
	if !ok {
		return stateStoreError(transaction.Stage, errors.New("stale m5 transaction has no active revision"))
	}
	if staleM5ToolsRequired(transaction.Stage) &&
		transaction.TargetVersion != "" && transaction.TargetVersion != revision.Version() {
		return staleM5TransactionOwnershipError(transaction)
	}

	stage := transaction.Stage
	python := uv.PythonSpec{}
	uvExecutable := ""
	if staleM5ToolsRequired(stage) {
		uvExecutable, err = layout.UVExecutable(uv.FixedVersion)
		if err != nil {
			return stateStoreError(stage, err)
		}
		python, err = uv.ReadPythonSpec(ctx, layout, layout.RepoDir())
		if err != nil {
			// 进入工具修改阶段本应已经解析过项目契约；若现场文件已无法复核，
			// 先以 python.check + unknown 工具事实失效旧 ready，绝不保留假就绪。
			stage = protocol.StagePythonCheck
			python = uv.PythonSpec{}
		}
	}
	persisted, err := persistBrokenState(
		ctx,
		store,
		layout,
		current,
		revision,
		uvExecutable,
		python,
		nil,
		stage,
		map[string]any{"exitCode": 1},
	)
	if err != nil {
		return err
	}
	if !persisted {
		return stateStoreError(stage, errors.New("stale m5 transaction could not invalidate environment"))
	}
	return nil
}

func staleM5ToolsRequired(stage protocol.Stage) bool {
	switch stage {
	case protocol.StagePythonInstall, protocol.StageDependenciesSync,
		protocol.StageDependenciesRebuild:
		return true
	default:
		return false
	}
}

func staleM5TransactionOwnershipError(transaction state.TransactionState) error {
	return &commandError{
		code:    protocol.CodeUpdateStateAmbiguous,
		stage:   transaction.Stage,
		message: "遗留变更事务需要专用恢复",
		details: map[string]any{"command": transaction.Command},
		cause:   errors.New("stale mutation transaction is outside m5 recovery ownership"),
	}
}

type m5FreeMutexProbe struct{}

func (m5FreeMutexProbe) Probe(ctx context.Context, kind state.MutexKind) (state.MutexProbeResult, error) {
	if err := ctx.Err(); err != nil {
		return state.MutexProbeResult{}, err
	}
	if !kind.Valid() {
		return state.MutexProbeResult{}, errors.New("invalid mutation mutex kind")
	}
	return state.MutexProbeResult{}, nil
}

var _ state.MutexProbe = m5FreeMutexProbe{}

func retainM5TransactionOnFailure(err error) bool {
	return findOperationErrorCode(err, protocol.CodeStateWriteFailed) != nil ||
		findOperationErrorCode(err, protocol.CodeUpdateStateAmbiguous) != nil
}

func m5TransactionCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), m5TransactionCleanupTimeout)
}

func uvLogLine(logger workspaceLogger) uv.LineFunc {
	if logger == nil {
		return nil
	}
	return func(ctx context.Context, stream, line string) error {
		_, err := logger.Record(ctx, logging.LevelInfo, "uv 输出", map[string]any{
			"stream": stream,
			"line":   line,
		})
		return err
	}
}

func ensureM5UV(
	ctx context.Context,
	service environmentService,
	operationID string,
	policy mirror.Policy,
	line uv.LineFunc,
	progress mirror.ProgressFunc,
) (string, error) {
	if withProgress, ok := service.(interface {
		EnsureUVWithProgress(context.Context, string, mirror.Policy, uv.LineFunc, mirror.ProgressFunc) (string, error)
	}); ok {
		return withProgress.EnsureUVWithProgress(ctx, operationID, policy, line, progress)
	}
	if withLine, ok := service.(interface {
		EnsureUVWithLine(context.Context, string, mirror.Policy, uv.LineFunc) (string, error)
	}); ok {
		return withLine.EnsureUVWithLine(ctx, operationID, policy, line)
	}
	return service.EnsureUV(ctx, operationID, policy)
}

func repairM5UV(
	ctx context.Context,
	service environmentService,
	operationID string,
	policy mirror.Policy,
	line uv.LineFunc,
	progress mirror.ProgressFunc,
) (string, error) {
	if withProgress, ok := service.(interface {
		RepairUVWithProgress(context.Context, string, mirror.Policy, uv.LineFunc, mirror.ProgressFunc) (string, error)
	}); ok {
		return withProgress.RepairUVWithProgress(ctx, operationID, policy, line, progress)
	}
	if withLine, ok := service.(interface {
		RepairUVWithLine(context.Context, string, mirror.Policy, uv.LineFunc) (string, error)
	}); ok {
		return withLine.RepairUVWithLine(ctx, operationID, policy, line)
	}
	return service.RepairUV(ctx, operationID, policy)
}

func checkM5UV(
	ctx context.Context,
	service environmentService,
	line uv.LineFunc,
) (bool, error) {
	if withLine, ok := service.(interface {
		CheckUVWithLine(context.Context, uv.LineFunc) (bool, error)
	}); ok {
		return withLine.CheckUVWithLine(ctx, line)
	}
	return service.CheckUV(ctx)
}

func openM5Logger(ctx context.Context, deps *deps, command, operationID string) (workspaceLogger, error) {
	logger, err := deps.options.workspaceLoggerFactory(
		ctx,
		deps.global.layout,
		deps.io.Err,
		command,
		operationID,
		deps.options.clock,
	)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		return nil, errors.New("m5 logger is unavailable")
	}
	deps.opLog.Set(logger)
	return logger, nil
}

func acquireMutation(ctx context.Context, deps *deps) (gitrepo.MutationLease, gitrepo.MutationCoordinator, error) {
	coordinator, err := deps.options.mutationCoordinatorFactory(ctx, deps.global.layout)
	if err != nil {
		return nil, nil, mutationAcquireError(err)
	}
	if coordinator == nil {
		return nil, nil, mutationAcquireError(errors.New("mutation coordinator is nil"))
	}
	lease, err := coordinator.AcquireMutation(ctx)
	if err != nil || lease == nil {
		closeErr := coordinator.Close()
		if err == nil {
			err = errors.New("mutation coordinator returned an empty lease")
		}
		return nil, nil, mutationAcquireError(errors.Join(err, closeErr))
	}
	return lease, coordinator, nil
}

func closeMutation(lease gitrepo.MutationLease, coordinator gitrepo.MutationCoordinator) error {
	var closeErr error
	if lease != nil {
		closeErr = errors.Join(closeErr, lease.Close())
	}
	if coordinator != nil {
		closeErr = errors.Join(closeErr, coordinator.Close())
	}
	return closeErr
}

func readEnvironmentOrUninitialized(
	ctx context.Context,
	store environmentStateStore,
) (state.EnvironmentState, error) {
	value, err := store.ReadEnvironment(ctx)
	if errors.Is(err, state.ErrNotFound) {
		return state.EnvironmentState{
			SchemaVersion: state.SchemaVersion,
			Status:        protocol.StateUninitialized,
		}, nil
	}
	if err != nil {
		var validationErr *state.ValidationError
		if errors.As(err, &validationErr) && validationErr.Field == "status" {
			return state.EnvironmentState{}, &commandError{
				code:    protocol.CodeStateWriteFailed,
				stage:   protocol.StageBootstrap,
				message: "环境生命周期状态无效",
				details: map[string]any{"reason": "invalid_lifecycle_state"},
				cause:   err,
			}
		}
		return state.EnvironmentState{}, stateStoreError(protocol.StageBootstrap, err)
	}
	return value, nil
}

func transitionM5State(
	emitter *protocol.Emitter,
	machine *protocol.LifecycleMachine,
	stage protocol.Stage,
	next protocol.StateStatus,
	message string,
) error {
	if machine == nil {
		return &commandError{
			code:    protocol.CodeInternalError,
			stage:   stage,
			message: "生命周期状态机不可用",
			details: map[string]any{},
			cause:   errors.New("m5 lifecycle machine is unavailable"),
		}
	}
	if err := machine.Transition(next); err != nil {
		return &commandError{
			code:    protocol.CodeInternalError,
			stage:   stage,
			message: "生命周期状态迁移失败",
			details: map[string]any{"from": machine.Current(), "to": next},
			cause:   err,
		}
	}
	return emitM5State(emitter, stage, next, message)
}

func rollbackM5Preparation(
	emitter *protocol.Emitter,
	machine *protocol.LifecycleMachine,
	stage protocol.Stage,
	message string,
) error {
	if machine == nil {
		return errors.New("m5 lifecycle machine is unavailable")
	}
	if err := machine.RollbackPreparation(); err != nil {
		return &commandError{
			code:    protocol.CodeInternalError,
			stage:   stage,
			message: "生命周期状态回滚失败",
			details: map[string]any{},
			cause:   err,
		}
	}
	return emitM5State(emitter, stage, machine.Current(), message)
}

func persistM5FailureWithLifecycle(
	ctx context.Context,
	emitter *protocol.Emitter,
	store environmentStateStore,
	layout *config.Layout,
	initial state.EnvironmentState,
	revision gitrepo.Revision,
	uvExecutable string,
	python uv.PythonSpec,
	logger workspaceLogger,
	machine *protocol.LifecycleMachine,
	fallbackStage protocol.Stage,
	cause error,
) error {
	persistContext, cancel := m5TransactionCleanupContext(ctx)
	defer cancel()
	stage, persisted, persistErr := persistBootstrapFailureState(
		persistContext,
		store,
		layout,
		initial,
		revision,
		uvExecutable,
		python,
		logger,
		fallbackStage,
		cause,
	)
	if persistErr != nil {
		return errors.Join(persistErr, cause)
	}
	if persisted {
		var transitionErr error
		if err := machine.Transition(protocol.StateEnvironmentBroken); err != nil {
			transitionErr = &commandError{
				code:    protocol.CodeInternalError,
				stage:   stage,
				message: "生命周期状态迁移失败",
				details: map[string]any{},
				cause:   err,
			}
		}
		var emitErr error
		if transitionErr == nil {
			emitErr = emitM5State(emitter, stage, protocol.StateEnvironmentBroken, "运行环境已损坏")
		}
		return errors.Join(transitionErr, emitErr, cause)
	}
	return errors.Join(rollbackM5Preparation(emitter, machine, stage, "运行环境保持原稳定状态"), cause)
}

func activeEnvironmentRevision(value state.EnvironmentState) (gitrepo.Revision, bool) {
	version := value.LastSuccessful.Version
	commit := value.LastSuccessful.Commit
	if value.Status == protocol.StateEnvironmentBroken && value.Broken != nil {
		version = value.Broken.TargetVersion
		commit = value.Broken.Commit
	}
	if version == "" || commit == "" {
		return gitrepo.Revision{}, false
	}
	revision, err := gitrepo.NewRevision(version, "release/"+version, commit, "state")
	if err != nil {
		return gitrepo.Revision{}, false
	}
	return revision, true
}

func persistBootstrapFailureState(
	ctx context.Context,
	store environmentStateStore,
	layout *config.Layout,
	initial state.EnvironmentState,
	revision gitrepo.Revision,
	uvExecutable string,
	python uv.PythonSpec,
	logger workspaceLogger,
	fallbackStage protocol.Stage,
	cause error,
) (protocol.Stage, bool, error) {
	_, stage, _, details := classifyFailure(cause, fallbackStage)
	persistCtx, cancel := m5TransactionCleanupContext(ctx)
	defer cancel()
	persisted, persistErr := persistBrokenState(
		persistCtx,
		store,
		layout,
		initial,
		revision,
		uvExecutable,
		python,
		logger,
		stage,
		details,
	)
	return stage, persisted, persistErr
}

func persistBrokenState(
	ctx context.Context,
	store environmentStateStore,
	layout *config.Layout,
	initial state.EnvironmentState,
	revision gitrepo.Revision,
	uvExecutable string,
	python uv.PythonSpec,
	logger workspaceLogger,
	stage protocol.Stage,
	details map[string]any,
) (bool, error) {
	if layout == nil || revision.Version() == "" || revision.Commit() == "" || !persistableEnvironmentFailureStage(stage) {
		return false, nil
	}
	lastSuccessful := initial.LastSuccessful
	if current, readErr := store.ReadEnvironment(ctx); readErr == nil {
		lastSuccessful = current.LastSuccessful
	} else if !errors.Is(readErr, state.ErrNotFound) {
		return false, stateStoreError(stage, readErr)
	}
	logPath := ""
	if logger != nil {
		logPath = logger.LogPath()
	}
	if logPath == "" {
		logPath = filepath.Join(layout.RuntimeLogDir(), "m5.log")
	}
	exit := detailsExitCode(details)
	if exit <= 0 {
		exit = 1
	}
	pythonVersion := ""
	if python.Version != (uv.PythonVersion{}) {
		pythonVersion = python.Version.String()
	}
	uvVersion := uv.FixedVersion
	if uvExecutable == "" && (stage == protocol.StageUVCheck ||
		stage == protocol.StageUVDownload || stage == protocol.StageUVVerify) {
		uvVersion = ""
	}
	broken := state.BrokenEnvironment{
		TargetVersion: revision.Version(),
		Branch:        revision.Branch(),
		Commit:        revision.Commit(),
		PythonVersion: pythonVersion,
		UVVersion:     uvVersion,
		Reason:        state.ReasonOperationFailed,
		Stage:         stage,
		ExitCode:      exit,
		LogPath:       logPath,
	}
	value, err := store.NewBrokenEnvironment(lastSuccessful, broken)
	if err != nil {
		return false, stateStoreError(stage, err)
	}
	if err := store.WriteEnvironment(ctx, value); err != nil {
		return false, stateStoreError(stage, err)
	}
	return true, nil
}

func persistableEnvironmentFailureStage(stage protocol.Stage) bool {
	switch stage {
	case protocol.StageUVCheck, protocol.StageUVDownload, protocol.StageUVVerify,
		protocol.StagePythonCheck, protocol.StagePythonInstall,
		protocol.StageDependenciesCheck, protocol.StageDependenciesSync,
		protocol.StageDependenciesRebuild:
		return true
	default:
		return false
	}
}

func detailsExitCode(details map[string]any) int {
	value, ok := details["exitCode"]
	if !ok {
		return 0
	}
	switch value := value.(type) {
	case int:
		return value
	case int32:
		return int(value)
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		parsed, _ := strconv.Atoi(value.String())
		return parsed
	default:
		return 0
	}
}

func stateStoreError(stage protocol.Stage, cause error) error {
	return &commandError{
		code:    protocol.CodeStateWriteFailed,
		stage:   stage,
		message: "环境状态写入失败",
		details: map[string]any{},
		cause:   cause,
	}
}

func mutationAcquireError(cause error) error {
	return &commandError{
		code:    protocol.CodeMutexOperationFailed,
		stage:   protocol.StageBootstrap,
		message: "无法获取运行环境变更锁",
		details: map[string]any{},
		cause:   cause,
	}
}

func mutationCloseError(cause error) error {
	return &commandError{
		code:    protocol.CodeMutexOperationFailed,
		stage:   protocol.StageWorkspaceCleanup,
		message: "运行环境变更锁收口失败",
		details: map[string]any{},
		cause:   cause,
	}
}

// mirrorAttemptProgress 把依赖同步的每次镜像尝试报成一条 progress。
//
// progress 没有 details 字段，message 只供人类查看；机器可读的源与尝试次数
// 由 result.details 承载（C10 第 7 条）。log 事件在本协议里专指受管进程输出
// 转发（能力标识 log.stream），依赖同步没有这种输出，因此不占用它。
func mirrorAttemptProgress(emitter *protocol.Emitter) uv.MirrorAttemptFunc {
	if emitter == nil {
		return nil
	}
	return func(_ context.Context, attempt uv.MirrorAttempt) error {
		message := fmt.Sprintf("正在从镜像源 %s 同步锁定依赖", attempt.Source)
		if attempt.Fallback {
			message = fmt.Sprintf("镜像源均不可用，正在从官方源 %s 按原锁同步依赖", attempt.Source)
		}
		return emitM5Progress(emitter, protocol.StageDependenciesSync, protocol.ProgressRunning, message)
	}
}

// uvDownloadProgress 把下载器确认写入的真实字节进度映射为协议进度。
//
// item 和 source 由 bootstrap 的轮换回调按当前制品和下载源填入；吞吐按相邻两次回调的
// 字节差与时钟差计算（下载器每 200 ms 报一次），第一次回调没有吞吐。
func uvDownloadProgress(emitter *protocol.Emitter) mirror.ProgressFunc {
	return uvDownloadProgressWithClock(emitter, time.Now)
}

func uvDownloadProgressWithClock(emitter *protocol.Emitter, clock func() time.Time) mirror.ProgressFunc {
	if emitter == nil {
		return nil
	}
	if clock == nil {
		clock = time.Now
	}
	var (
		lastAt       time.Time
		lastReceived int64
		hasLast      bool
	)
	return func(progress mirror.DownloadProgress) error {
		current := progress.Received
		total := progress.Total
		percent := progress.Percent
		event := protocol.ProgressEvent{
			Stage:   protocol.StageUVDownload,
			Status:  protocol.ProgressRunning,
			Current: &current,
			Total:   &total,
			Percent: &percent,
			Item:    progress.FileName,
			Source:  progress.Source,
			Message: "正在下载固定版本 uv",
		}
		now := clock()
		if hasLast && current >= lastReceived {
			if elapsed := now.Sub(lastAt); elapsed > 0 {
				rate := int64(float64(current-lastReceived) / elapsed.Seconds())
				event.BytesPerSecond = &rate
			}
		}
		lastAt, lastReceived, hasLast = now, current, true
		if err := emitter.EmitProgress(event); err != nil {
			return &commandError{
				code:    protocol.CodeOutputWriteFailed,
				stage:   protocol.StageUVDownload,
				message: "协议输出失败",
				details: map[string]any{},
				cause:   err,
			}
		}
		return nil
	}
}

func emitM5Progress(
	emitter *protocol.Emitter,
	stage protocol.Stage,
	status protocol.ProgressStatus,
	message string,
) error {
	if err := emitter.EmitProgress(protocol.ProgressEvent{Stage: stage, Status: status, Message: message}); err != nil {
		return &commandError{
			code:    protocol.CodeOutputWriteFailed,
			stage:   stage,
			message: "协议输出失败",
			details: map[string]any{},
			cause:   err,
		}
	}
	return nil
}

func emitM5State(
	emitter *protocol.Emitter,
	stage protocol.Stage,
	status protocol.StateStatus,
	message string,
) error {
	if err := emitter.EmitState(protocol.StateEvent{Stage: stage, Status: status, Message: message}); err != nil {
		return &commandError{
			code:    protocol.CodeOutputWriteFailed,
			stage:   stage,
			message: "协议输出失败",
			details: map[string]any{},
			cause:   err,
		}
	}
	return nil
}

var _ filesystem.Auditor = (*workspaceLogBinding)(nil)
var _ environmentService = (*uv.EnvironmentService)(nil)
var _ environmentService = (*uv.ProductionEnvironment)(nil)

// relayProgress 把中继的聚合字节进度映射为 stage 的 running 事件（增补 2 C18 第 3、4 条）。
//
// 总量来自锁文件声明或 Content-Length，不是推算；中继已按 200 ms 节流，这里只保证
// 字节单调（分片重取时 Received 可能短暂回落）并在总量未知时不带数值。
func relayProgress(emitter *protocol.Emitter, stage protocol.Stage, message string) func(relay.Progress) error {
	if emitter == nil {
		return nil
	}
	var highWater int64
	return func(progress relay.Progress) error {
		event := protocol.ProgressEvent{
			Stage:   stage,
			Status:  protocol.ProgressRunning,
			Item:    filepath.Base(progress.Item),
			Source:  progress.Source,
			Message: message,
		}
		rate := progress.BytesPerSecond
		event.BytesPerSecond = &rate
		if progress.Total > 0 {
			received := progress.Received
			if received < highWater {
				received = highWater
			}
			if received > progress.Total {
				received = progress.Total
			}
			highWater = received
			total := progress.Total
			percent := float64(received) / float64(total) * 100
			event.Current = &received
			event.Total = &total
			event.Percent = &percent
		}
		if err := emitter.EmitProgress(event); err != nil {
			return &commandError{
				code:    protocol.CodeOutputWriteFailed,
				stage:   stage,
				message: "协议输出失败",
				details: map[string]any{},
				cause:   err,
			}
		}
		return nil
	}
}

// relayLog 把中继诊断写进本次操作日志；logger 为 nil 时返回 nil（中继静默）。
func relayLog(logger workspaceLogger) func(level, message string, fields map[string]any) {
	if logger == nil {
		return nil
	}
	return func(level, message string, fields map[string]any) {
		mapped := logging.LevelInfo
		switch level {
		case "warning", "warn":
			mapped = logging.LevelWarn
		case "error":
			mapped = logging.LevelError
		}
		details := make(map[string]any, len(fields)+1)
		for key, value := range fields {
			details[key] = value
		}
		details["component"] = "relay"
		// 诊断写失败不影响操作结局。
		_, _ = logger.Record(context.Background(), mapped, "relay: "+message, details)
	}
}

// withRelayDetails 把依赖同步或 Python 安装的中继摘要并入 details（增补 2 C18 第 7 条）；没有走中继时不写。
func withRelayDetails(details map[string]any, key string, summary *relay.Summary) map[string]any {
	if summary == nil {
		return details
	}
	if details == nil {
		details = map[string]any{}
	}
	details[key] = uv.RelaySummaryDetails(*summary)
	return details
}
