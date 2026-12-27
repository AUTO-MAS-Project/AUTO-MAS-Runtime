package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/logging"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/telemetry"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

type workspaceControlContextKey struct{}

func workspaceControlFromContext(ctx context.Context) *workspaceControl {
	if ctx == nil {
		return nil
	}
	control, _ := ctx.Value(workspaceControlContextKey{}).(*workspaceControl)
	return control
}

// devRuntimeVersion 是 T7.1 正式注入前的稳定占位版本号。
const devRuntimeVersion = "dev"

// sessionSuccess 描述命令成功后的 result 业务字段。
type sessionSuccess struct {
	message string
	details map[string]any
	status  string
}

// runOperation 是 hello → 执行 → result 的统一协议会话框架。
// 它创建唯一 ProcessOutput/Emitter，执行命令，并把成功或失败收口为唯一 result。
func runOperation(
	ctx context.Context,
	deps *deps,
	command string,
	stage protocol.Stage,
	run func(context.Context, *protocol.Emitter) (sessionSuccess, error),
) int {
	return runOperationWithCapabilities(ctx, deps, command, stage, nil, run)
}

func runOperationWithCapabilities(
	ctx context.Context,
	deps *deps,
	command string,
	stage protocol.Stage,
	capabilities []string,
	run func(context.Context, *protocol.Emitter) (sessionSuccess, error),
) int {
	return runOperationSession(ctx, deps, command, stage, capabilities, false, run)
}

// runOperationWithStdinCancel 为需要接收 stdin cancel 的 M5 操作创建独立控制读取器。
// workspace sync 保留自己的控制编排，因此不能把控制器嵌套到通用会话中。
func runOperationWithStdinCancel(
	ctx context.Context,
	deps *deps,
	command string,
	stage protocol.Stage,
	capabilities []string,
	run func(context.Context, *protocol.Emitter) (sessionSuccess, error),
) int {
	return runOperationSession(ctx, deps, command, stage, capabilities, true, run)
}

func runOperationSession(
	ctx context.Context,
	deps *deps,
	command string,
	stage protocol.Stage,
	capabilities []string,
	withStdinCancel bool,
	run func(context.Context, *protocol.Emitter) (sessionSuccess, error),
) (exitCode int) {
	runtimeVersion, versionPanicked, versionPanicFrames := helloRuntimeVersionSafely(ctx, deps.options.versionSource)
	telemetryState := newSessionTelemetryState(deps, command, stage, runtimeVersion, versionPanicked, versionPanicFrames)
	var install sessionInstallGuard
	defer install.close()
	var emitter *protocol.Emitter
	defer func() {
		if recover() != nil {
			failure := unexpectedPanicError(stage)
			telemetryState.addPanic(failure, capturePanicFrames())
			if emitter == nil {
				writeDiagnostic(deps.io, errors.New("unexpected panic"))
				exitCode = protocol.ExitCodePreconditionFailed
			} else {
				exitCode, telemetryState.terminalWritten = safeEmitPanicFailure(deps, emitter, stage, failure)
			}
		}
		deps.sessionLog.finish(exitCode)
		telemetryState.finish()
		deps.sessionLog.close()
	}()

	output, err := newProcessOutput(deps)
	if err != nil {
		return sessionSetupFailure(deps, err)
	}
	emitterOptions := []protocol.Option{protocol.WithClock(deps.options.clock)}
	if deps.handoffID != "" {
		emitterOptions = append(emitterOptions, protocol.WithOperationID(deps.handoffID))
	}
	emitter, err = output.NewEmitter(
		runtimeVersion,
		command,
		startupCapabilities(capabilities),
		emitterOptions...,
	)
	if err != nil {
		return sessionSetupFailure(deps, err)
	}
	telemetryState.sessionStarted = true
	// 测速器随会话建立：生产工厂从 holder 取实测顺序；建不出来只降级为目录顺序。
	if ranker, rankerErr := newNetworkRanker(emitter, deps.opLog); rankerErr == nil {
		deps.options.ranker.set(ranker)
	}
	if err := install.begin(ctx, deps, command, stage, command == "operation lease"); err != nil {
		telemetryState.operationErr = err
		exitCode, telemetryState.terminalWritten = emitFailure(deps, emitter, stage, err)
		return exitCode
	}
	if telemetry.StartupSampleRequested() {
		deps.archive = uv.NewArchiveObservation(deps.options.clock)
		ctx = uv.WithArchiveObservation(ctx, deps.archive)
	}
	operationContext := ctx
	var cancelOperation context.CancelFunc
	var control *workspaceControl
	var controlReader *protocol.ControlReader
	var controlDone chan error
	if withStdinCancel {
		operationContext, cancelOperation = context.WithCancel(ctx)
		control = newWorkspaceControl(cancelOperation, stage)
		controlReader, err = protocol.NewControlReader(
			deps.io.In,
			emitter,
			control,
			protocol.ControlCancel,
		)
		if err != nil {
			cancelOperation()
			failure := workspaceControlInfrastructureError(stage, err)
			telemetryState.operationErr = failure
			exitCode, telemetryState.terminalWritten = emitFailure(deps, emitter, stage, failure)
			return exitCode
		}
		operationContext = context.WithValue(operationContext, workspaceControlContextKey{}, control)
		controlDone = make(chan error, 1)
		go func() {
			readErr := runControlReaderSafely(operationContext, controlReader)
			if readErr != nil && !isWorkspaceControlContextCancellation(operationContext, readErr) {
				control.SetReaderError(readErr)
				cancelOperation()
			}
			controlDone <- readErr
		}()
	}
	success, err, panicked, panicFrames := invokeSessionRun(stage, func() (sessionSuccess, error) {
		return run(operationContext, emitter)
	})
	if controlReader != nil {
		cancelOperation()
		stopErr := stopWorkspaceControl(controlReader, deps.io.In, controlDone)
		if stopErr != nil {
			err = joinWorkspaceControlError(
				err,
				workspaceControlInfrastructureError(control.CurrentControlStage(), stopErr),
			)
		}
		if controlErr := control.ReaderError(); controlErr != nil {
			err = joinWorkspaceControlError(
				err,
				workspaceControlInfrastructureError(control.CurrentControlStage(), controlErr),
			)
		}
		if err != nil {
			err = addControlCommandID(err, control.CommandID())
		} else if control.CommandID() != "" {
			success.details = protocol.WithControlCommandID(success.details, control.CommandID())
		}
	}
	if err != nil {
		telemetryState.operationErr = err
		if panicked {
			telemetryState.addPanic(err, panicFrames)
		}
		// 独立终态 writer 记录命令收尾和业务日志建立前的错误。
		failureCode, _, _, _ := classifyFailure(err, stage)
		if !install.blocked && sessionRecordsFailure(command, failureCode) && (deps.opLog.Get() != nil || deps.sessionLog != nil) {
			deps.opLog.Set(nil)
			logContext, cancelLog := context.WithTimeout(context.WithoutCancel(ctx), m5TransactionCleanupTimeout)
			defer cancelLog()
			failureLogger, logErr := deps.options.workspaceLoggerFactory(
				// 磁盘诊断已经在首次打开时写过 stderr，终态追加不重复播报。
				logContext, deps.global.layout, io.Discard, command, emitter.OperationID(), deps.options.clock,
			)
			if logErr != nil {
				writeDiagnostic(deps.io, logErr)
			} else {
				deps.opLog.Set(failureLogger)
				defer func() {
					deps.opLog.Set(nil)
					if closeErr := failureLogger.Close(); closeErr != nil {
						writeDiagnostic(deps.io, closeErr)
					}
				}()
			}
		}
		exitCode, telemetryState.terminalWritten = emitFailure(deps, emitter, stage, err)
		return exitCode
	}
	if probe := networkProbeDetails(deps.options.ranker.get()); probe != nil {
		success.details = withNetworkProbeDetails(success.details, probe)
	}
	exitCode, telemetryState.terminalWritten = emitSuccess(deps, emitter, stage, success)
	if exitCode != protocol.ExitCodeSuccess {
		telemetryState.operationErr = telemetryOutputFailure(stage)
	}
	return exitCode
}

// helloRuntimeVersion 读取版本来源填充 hello.runtimeVersion；
// 读取失败时回退 dev 占位，不阻断协议会话（version 命令自身会报告该错误）。
func helloRuntimeVersion(ctx context.Context, source versionSourceFunc) string {
	if source == nil {
		return devRuntimeVersion
	}
	info, err := source(ctx)
	if err != nil {
		return devRuntimeVersion
	}
	if info.Version == "" {
		return devRuntimeVersion
	}
	return info.Version
}

func newProcessOutput(deps *deps) (*protocol.ProcessOutput, error) {
	var renderer protocol.EventRenderer
	var err error
	switch deps.global.output {
	case outputNDJSON:
		renderer, err = protocol.NewNDJSONRenderer(deps.io.Out)
	case outputHuman:
		renderer, err = protocol.NewHumanRenderer(deps.io.Out, deps.io.Err)
	default:
		return nil, fmt.Errorf("unsupported output mode %q", deps.global.output)
	}
	if err != nil {
		return nil, err
	}
	deps.sessionLog = &sessionDiagnostics{EventRenderer: renderer, deps: deps}
	return protocol.NewProcessOutputWithRenderer(deps.sessionLog)
}

// sessionSetupFailure 发生在协议会话建立阶段，此时只能写 stderr 诊断。
func sessionSetupFailure(deps *deps, err error) int {
	writeDiagnostic(deps.io, err)
	return protocol.ExitCodePreconditionFailed
}

func archiveDetails(deps *deps, details map[string]any) map[string]any {
	a := deps.archive
	if a == nil || a.Cached == nil {
		return details
	}
	sample := map[string]any{"cached": *a.Cached}
	if a.Download != nil {
		sample["downloadMs"] = a.Download.Milliseconds()
	}
	if a.Verify != nil {
		sample["verifyMs"] = a.Verify.Milliseconds()
	}
	if a.Unpack != nil {
		sample["unpackMs"] = a.Unpack.Milliseconds()
	}
	if details == nil {
		details = map[string]any{}
	}
	details["startupArchive"] = sample
	return details
}

func emitSuccess(deps *deps, emitter *protocol.Emitter, stage protocol.Stage, success sessionSuccess) (int, bool) {
	status := success.status
	if status == "" {
		status = "succeeded"
	}
	result := protocol.NewSuccessResult(stage, status, success.message, archiveDetails(deps, success.details))
	if err := emitter.EmitResult(result); err != nil {
		writeDiagnostic(deps.io, err)
		return protocol.ExitCodePreconditionFailed, false
	}
	return protocol.ExitCodeSuccess, true
}

func emitFailure(deps *deps, emitter *protocol.Emitter, fallbackStage protocol.Stage, err error) (int, bool) {
	code, stage, message, details := classifyFailure(err, fallbackStage)
	if deps.sessionLog != nil && sessionRecordsFailure(deps.sessionLog.command, code) {
		deps.sessionLog.observe(func() { deps.sessionLog.open() })
	}
	recordOperationFailure(deps, code, stage, message, details, err)
	errorEvent, eventErr := protocol.NewErrorEvent(code, stage, message, details)
	if eventErr != nil {
		writeDiagnostic(deps.io, eventErr)
		return exitCodeFor(code), false
	}
	if emitErr := emitter.EmitError(errorEvent); emitErr != nil {
		writeDiagnostic(deps.io, emitErr)
		return exitCodeFor(code), false
	}
	status := "failed"
	if code == protocol.CodeOperationCancelled {
		status = "cancelled"
	} else {
		var terminal terminalStatusError
		if errors.As(err, &terminal) {
			candidate := protocol.StateStatus(terminal.TerminalStatus())
			if protocol.IsKnownStateStatus(candidate) {
				status = string(candidate)
			}
		}
	}
	result := protocol.NewFailureResult(errorEvent, status, message, archiveDetails(deps, details))
	if emitErr := emitter.EmitResult(result); emitErr != nil {
		writeDiagnostic(deps.io, emitErr)
		return exitCodeFor(code), false
	}
	return exitCodeFor(code), true
}

// classifyFailure 把命令错误映射为冻结错误码与中文 message。
// 已类型化或原始协议输出故障的 OUTPUT_WRITE_FAILED 优先于取消；已跨提交点的
// 类型化错误随后保留实际持久化事实；除此之外取消优先于业务码，避免被包装的取消
// 被业务错误码吞掉。实现了 operationError 的错误保留其四元组；
// 未知内部错误映射为 INTERNAL_ERROR。
//
// 兜底码不用 OUTPUT_WRITE_FAILED：那个码的语义是协议输出通道写失败，用它
// 兜底会把 Runtime 自身的缺陷伪装成输出故障，让排查从一开始就走错方向
// （T3.8 F13d）。服务可显式映射以保留精确 stage；会话层仍识别原始协议输出故障，
// 避免 version/cleanup 等直接发射 progress 的路径退化成 INTERNAL_ERROR。
func classifyFailure(err error, fallbackStage protocol.Stage) (protocol.Code, protocol.Stage, string, map[string]any) {
	if outputErr := findOperationErrorCode(err, protocol.CodeOutputWriteFailed); outputErr != nil {
		return outputErr.Code(), outputErr.Stage(), outputErr.Message(), outputErr.Details()
	}
	if errors.Is(err, protocol.ErrOutputWriteFailed) {
		return protocol.CodeOutputWriteFailed, fallbackStage, "协议输出失败", map[string]any{}
	}
	if controlErr := findControlInfrastructureError(err); controlErr != nil {
		return controlErr.Code(), controlErr.Stage(), controlErr.Message(), controlErr.Details()
	}
	if committedErr := findCommittedOperationError(err); committedErr != nil {
		code := committedErr.Code()
		if definition, ok := protocol.LookupErrorDefinition(code); ok && definition.ExitCode != protocol.ExitCodeSuccess {
			return code, committedErr.Stage(), committedErr.Message(), committedErr.Details()
		}
	}
	// 独立 cleanup context 的 deadline 需要保留 workspace.cleanup 的清理事实；
	// 其他阶段（例如 doctor）即使业务码恰好是 cleanup_failed，仍遵循取消优先。
	if cleanupErr := findOperationErrorCode(err, protocol.CodeGitRepoCleanupFailed); cleanupErr != nil &&
		cleanupErr.Stage() == protocol.StageWorkspaceCleanup {
		var primary operationError
		if !errors.As(err, &primary) || primary.Code() == protocol.CodeGitRepoCleanupFailed {
			return cleanupErr.Code(), cleanupErr.Stage(), cleanupErr.Message(), cleanupErr.Details()
		}
	}
	var internalDeadline interface {
		operationError
		InternalDeadline() bool
	}
	if errors.As(err, &internalDeadline) && internalDeadline.InternalDeadline() {
		// 外层错误带有进程/清理诊断；内部预算标记只负责与调用方取消区分。
		var primary operationError
		errors.As(err, &primary)
		return primary.Code(), primary.Stage(), primary.Message(), primary.Details()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		stage := fallbackStage
		details := map[string]any{}
		var operationErr operationError
		if errors.As(err, &operationErr) {
			if protocol.IsKnownStage(operationErr.Stage()) {
				stage = operationErr.Stage()
			}
			for key, value := range operationErr.Details() {
				details[key] = value
			}
		}
		return protocol.CodeOperationCancelled, stage, "操作已取消", details
	}
	var operationErr operationError
	if errors.As(err, &operationErr) {
		code := operationErr.Code()
		if definition, ok := protocol.LookupErrorDefinition(code); ok && definition.ExitCode != protocol.ExitCodeSuccess {
			return code, operationErr.Stage(), operationErr.Message(), operationErr.Details()
		}
	}
	return protocol.CodeInternalError, fallbackStage, "命令执行失败", map[string]any{}
}

func findCommittedOperationError(err error) operationError {
	if err == nil {
		return nil
	}
	var selected operationError
	var committedErr committedOperationError
	if errors.As(err, &committedErr) && committedErr.Committed() {
		selected = committedErr
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			selected = selectCommittedOperationError(selected, findCommittedOperationError(child))
		}
		return selected
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		selected = selectCommittedOperationError(selected, findCommittedOperationError(single.Unwrap()))
	}
	return selected
}

func selectCommittedOperationError(current, candidate operationError) operationError {
	if current == nil {
		return candidate
	}
	if candidate == nil {
		return current
	}
	if current.Stage() != protocol.StageBackendCleanup && candidate.Stage() == protocol.StageBackendCleanup {
		return candidate
	}
	return current
}

func findControlInfrastructureError(err error) operationError {
	if err == nil {
		return nil
	}
	var marked interface {
		operationError
		isControlInfrastructureError() bool
	}
	if errors.As(err, &marked) && marked.isControlInfrastructureError() {
		return marked
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			if found := findControlInfrastructureError(child); found != nil {
				return found
			}
		}
		return nil
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return findControlInfrastructureError(single.Unwrap())
	}
	return nil
}

func findOperationErrorCode(err error, want protocol.Code) operationError {
	if err == nil {
		return nil
	}
	var operationErr operationError
	if errors.As(err, &operationErr) && operationErr.Code() == want {
		return operationErr
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			if found := findOperationErrorCode(child, want); found != nil {
				return found
			}
		}
		return nil
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return findOperationErrorCode(single.Unwrap(), want)
	}
	return nil
}

func exitCodeFor(code protocol.Code) int {
	definition, ok := protocol.LookupErrorDefinition(code)
	if !ok {
		return protocol.ExitCodeInvalidArgument
	}
	return definition.ExitCode
}

// recordOperationFailure 把命令失败写进操作日志。
//
// 操作日志此前只有 uv 输出透传与清理审计，全是 info：真机上取到 2468 行日志零 warn
// 零 error，失败本身、错误码与 stage 一条都不落盘，用户报上来无从查起。这里在失败的
// 唯一出口补一条 error 记录。状态写入失败另在本地日志保留底层 cause，
// 以便区分文件系统能力、占用与权限；其他失败也保留有界错误链，协议仍只含稳定字段。
//
// 日志器不可用时，状态写入失败把有界错误链写到 stderr，其余失败静默跳过；
// 写日志失败不改变命令结局。
func recordOperationFailure(
	deps *deps,
	code protocol.Code,
	stage protocol.Stage,
	message string,
	details map[string]any,
	cause error,
) {
	if deps == nil {
		return
	}
	logger := deps.opLog.Get()
	if logger == nil && code == protocol.CodeStateWriteFailed && cause != nil {
		writeStateFailureDiagnostic(deps.io, cause)
	}
	if logger == nil && deps.sessionLog != nil {
		deps.sessionLog.observe(func() {
			if deps.sessionLog.logger != nil {
				logger = deps.sessionLog.logger
			}
		})
	}
	if logger == nil {
		return
	}
	entry := make(map[string]any, len(details)+2)
	for key, value := range details {
		entry[key] = value
	}
	entry["code"] = string(code)
	entry["stage"] = string(stage)
	for key, value := range failureTelemetryDetails(cause, code, stage, nil) {
		entry[key] = value
	}
	if code == protocol.CodeStateWriteFailed {
		var commandErr *commandError
		if errors.As(cause, &commandErr) && commandErr.cause != nil {
			entry["cause"] = commandErr.cause.Error()
		}
	}
	entry["causes"], entry["causesTruncated"] = localStateErrorChain(cause)
	ctx := deps.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// 取消导致的失败同样要落盘，所以剥掉取消信号再写。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m5TransactionCleanupTimeout)
	defer cancel()
	if _, err := logger.Record(ctx, logging.LevelError, message, entry); err != nil {
		writeDiagnostic(deps.io, err)
		if code == protocol.CodeStateWriteFailed {
			writeStateFailureDiagnostic(deps.io, cause)
		}
	}
}

// sessionInstallGuard 供普通命令和独立监督会话共用。先注册释放，再注册终态处理，
// 让监督、恢复、日志收口均在共享安装锁内完成。只读核验也可能打开诊断日志。
type sessionInstallGuard struct {
	file    *os.File
	blocked bool
}

func (g *sessionInstallGuard) begin(ctx context.Context, deps *deps, capability string, stage protocol.Stage, createLock bool) error {
	if err := ctx.Err(); err != nil {
		// 尚未拿锁，取消也不能在安装目录生成诊断文件。
		deps.sessionLog.openAttempted = true
		return err
	}
	if failure := platformCommandError(runtime.GOOS, runtime.GOARCH, capability, stage); failure != nil {
		return failure
	}
	file, err := filesystem.GuardInstallation(ctx, deps.global.layout, createLock)
	if err == nil {
		g.file = file
		return nil
	}
	g.blocked = true
	deps.sessionLog.openAttempted = true
	// 版本与进程身份查询可供安装器探测，冲突时仍允许查询，但禁止写入任何失败日志。
	if capability == "version" || capability == "operation identity" {
		return nil
	}
	return &commandError{code: protocol.CodeMutationInProgress, stage: stage, message: "安装尚未完成，请稍后重试", cause: err}
}

func (g *sessionInstallGuard) close() {
	if g.file != nil {
		// 终态已经发出，关闭只读锁句柄不改变命令结果。
		_ = g.file.Close()
	}
}
