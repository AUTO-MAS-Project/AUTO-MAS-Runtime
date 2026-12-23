package cli

import (
	"context"
	"errors"
	"runtime"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/telemetry"
)

func startupCapabilities(capabilities []string) []string {
	if telemetry.StartupSampleInvitation() != "" {
		return append(capabilities, string(protocol.CapabilityStartupResources))
	}
	return capabilities
}

type telemetryFactory func(telemetry.Config) telemetry.Recorder

type sessionTelemetryState struct {
	deps            *deps
	recorder        telemetry.Recorder
	command         string
	stage           protocol.Stage
	runtimeVersion  string
	operationErr    error
	panicked        bool
	panicFrames     []telemetry.StackFrame
	terminalWritten bool
	sessionStarted  bool
}

// WithTelemetryFactory 注入遥测观察器工厂，供会话测试隔离真实 SDK 和网络。
func WithTelemetryFactory(factory telemetryFactory) Option {
	return func(values *options) error {
		if factory == nil {
			return errors.New("cli telemetry factory must not be nil")
		}
		values.telemetryFactory = factory
		return nil
	}
}

func newTelemetryRecorder(deps *deps, runtimeVersion string) telemetry.Recorder {
	if deps == nil {
		return nil
	}
	goos := deps.options.telemetryGOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "windows" && goos != "linux" {
		return nil
	}
	config := telemetry.LoadConfig()
	config.Offline = deps.global.mirrorPolicy.Offline()
	if !config.Enabled || config.Offline {
		return nil
	}
	if config.SentryRelease == "" {
		config.SentryRelease = strings.TrimSpace(runtimeVersion)
	}
	factory := deps.options.telemetryFactory
	if factory == nil {
		factory = telemetry.New
	}
	return safeTelemetryFactory(factory, config)
}

func safeTelemetryFactory(factory telemetryFactory, config telemetry.Config) (recorder telemetry.Recorder) {
	defer func() {
		if recover() != nil {
			recorder = nil
		}
	}()
	return factory(config)
}

func recordSessionTelemetry(
	recorder telemetry.Recorder,
	command string,
	fallbackStage protocol.Stage,
	runtimeVersion string,
	operationErr error,
	panicked bool,
	panicFrames []telemetry.StackFrame,
	operationID string,
	fileSystem string,
) string {
	if recorder == nil {
		return ""
	}
	if recoveredFrames, recovered := recoveredControlReaderPanic(operationErr); recovered {
		panicked = true
		if len(panicFrames) == 0 {
			panicFrames = recoveredFrames
		}
	}
	stage := fallbackStage
	code := protocol.CodeOK
	reason := ""
	diagnosticDetails := map[string]any{}
	if operationErr != nil {
		classifiedCode, classifiedStage, _, details := classifyFailure(operationErr, fallbackStage)
		code = classifiedCode
		stage = classifiedStage
		reason = telemetryReason(details)
		if telemetry.IsReportableFailure(code) && code != protocol.CodeInternalError {
			details = failureTelemetryDetails(operationErr, code, stage, details)
			if command == "backend supervise" {
				details = backendTelemetryDetails(operationErr, details)
			}
			diagnosticDetails = telemetry.SanitizeDiagnostics(details)
		}
	}
	if panicked {
		code = protocol.CodeInternalError
		diagnosticDetails = map[string]any{}
	}
	if telemetry.IsReportableFailure(code) {
		if code != protocol.CodeInternalError {
			diagnosticDetails["fileSystem"] = fileSystem
			diagnosticDetails = telemetry.SanitizeDiagnostics(diagnosticDetails)
		}
		receipt := safeTelemetryCaptureInternal(recorder, telemetry.InternalObservation{
			OperationID:       operationID,
			Command:           command,
			Stage:             string(stage),
			Code:              string(code),
			Reason:            reason,
			DiagnosticDetails: diagnosticDetails,
			RuntimeVersion:    runtimeVersion,
			ProtocolVersion:   protocol.Version,
			Platform:          runtime.GOOS + "/" + runtime.GOARCH,
			Panic:             panicked,
			PanicFrames:       append([]telemetry.StackFrame(nil), panicFrames...),
		})
		safeTelemetryClose(recorder)
		return receipt
	}
	safeTelemetryClose(recorder)
	return ""
}

// failureTelemetryDetails 合并专用诊断副本，外层事实优先，协议 details 只作回退。
func failureTelemetryDetails(err error, code protocol.Code, stage protocol.Stage, selected map[string]any) map[string]any {
	details := make(map[string]any, len(selected)+4)
	var visit func(error)
	visit = func(current error) {
		if current == nil {
			return
		}
		// 不匹配的分类分支连同其底层诊断一起跳过，避免次要错误污染终态事实。
		if failure, ok := current.(operationError); ok && (failure.Code() != code || failure.Stage() != stage) {
			return
		}
		if failure, ok := current.(interface{ Code() protocol.Code }); ok && failure.Code() != code {
			return
		}
		if diagnostic, ok := current.(interface{ DiagnosticDetails() map[string]any }); ok {
			for key, value := range diagnostic.DiagnosticDetails() {
				if _, exists := details[key]; !exists {
					details[key] = value
				}
			}
		}
		if joined, ok := current.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				visit(child)
			}
		} else if wrapped, ok := current.(interface{ Unwrap() error }); ok {
			visit(wrapped.Unwrap())
		}
	}
	visit(err)
	for key, value := range selected {
		if _, exists := details[key]; !exists {
			details[key] = value
		}
	}
	return details
}

// backendTelemetryDetails 保留被清理错误遮盖的分类，不改变 result 的错误优先级。
func backendTelemetryDetails(err error, selected map[string]any) map[string]any {
	details := make(map[string]any, len(selected)+1)
	for key, value := range selected {
		details[key] = value
	}
	var primary, cleanup operationError
	var visit func(error)
	visit = func(current error) {
		if current == nil {
			return
		}
		if failure, ok := current.(operationError); ok && telemetry.IsReportableFailure(failure.Code()) {
			if failure.Stage() == protocol.StageBackendCleanup {
				if cleanup == nil {
					cleanup = failure
				}
			} else if strings.HasPrefix(string(failure.Stage()), "backend.") {
				primary = failure
			}
		}
		if joined, ok := current.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				visit(child)
			}
		} else if wrapped, ok := current.(interface{ Unwrap() error }); ok {
			visit(wrapped.Unwrap())
		}
	}
	visit(err)
	if primary != nil && cleanup != nil {
		details["failures"] = []map[string]any{
			{"phase": "primary", "code": string(primary.Code()), "stage": string(primary.Stage())},
			{"phase": "cleanup", "code": string(cleanup.Code()), "stage": string(cleanup.Stage())},
		}
	}
	return details
}

func telemetryReason(details map[string]any) string {
	reason, _ := details["reason"].(string)
	if reason == "" || len(reason) > 64 {
		return ""
	}
	for _, character := range reason {
		if !((character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') ||
			character == '.' || character == '-' || character == '_') {
			return ""
		}
	}
	return reason
}

func newSessionTelemetryState(
	deps *deps,
	command string,
	stage protocol.Stage,
	runtimeVersion string,
	panicked bool,
	panicFrames []telemetry.StackFrame,
) *sessionTelemetryState {
	return &sessionTelemetryState{
		deps:           deps,
		recorder:       newTelemetryRecorder(deps, runtimeVersion),
		command:        command,
		stage:          stage,
		runtimeVersion: runtimeVersion,
		panicked:       panicked,
		panicFrames:    append([]telemetry.StackFrame(nil), panicFrames...),
	}
}

func (s *sessionTelemetryState) finish() {
	if s == nil {
		return
	}
	if s.terminalWritten || (!s.sessionStarted && s.panicked) {
		operationID, fileSystem := "", "unknown"
		if s.deps != nil && s.deps.sessionLog != nil {
			log := s.deps.sessionLog
			log.observe(func() {
				operationID = log.operationID
				if log.logger != nil {
					fileSystem = log.logger.FileSystem()
				}
			})
		}
		receipt := recordSessionTelemetry(
			s.recorder,
			s.command,
			s.stage,
			s.runtimeVersion,
			s.operationErr,
			s.panicked,
			s.panicFrames,
			operationID,
			fileSystem,
		)
		if receipt != "" && s.deps != nil && s.deps.sessionLog != nil {
			log := s.deps.sessionLog
			log.observe(func() { log.record("telemetry.accepted", map[string]any{"sentryEventId": receipt, "accepted": true}) })
		}
		return
	}
	safeTelemetryClose(s.recorder)
}

func (s *sessionTelemetryState) addPanic(operationErr error, panicFrames []telemetry.StackFrame) {
	if s == nil {
		return
	}
	s.operationErr = operationErr
	s.panicked = true
	if len(panicFrames) > 0 {
		s.panicFrames = append([]telemetry.StackFrame(nil), panicFrames...)
	}
}

func unexpectedPanicError(stage protocol.Stage) error {
	return &commandError{
		code:    protocol.CodeInternalError,
		stage:   stage,
		message: "命令执行失败",
		details: map[string]any{},
		cause:   errors.New("unexpected panic"),
	}
}

func safeEmitPanicFailure(deps *deps, emitter *protocol.Emitter, stage protocol.Stage, err error) (exitCode int, terminalWritten bool) {
	exitCode = protocol.ExitCodePreconditionFailed
	defer func() {
		if recover() != nil {
			terminalWritten = false
		}
	}()
	return emitFailure(deps, emitter, stage, err)
}

func helloRuntimeVersionSafely(ctx context.Context, source versionSourceFunc) (runtimeVersion string, panicked bool, panicFrames []telemetry.StackFrame) {
	runtimeVersion = devRuntimeVersion
	defer func() {
		if recover() != nil {
			panicked = true
			panicFrames = capturePanicFrames()
		}
	}()
	runtimeVersion = helloRuntimeVersion(ctx, source)
	return runtimeVersion, false, nil
}

func telemetryOutputFailure(stage protocol.Stage) error {
	return &commandError{
		code:    protocol.CodeOutputWriteFailed,
		stage:   stage,
		message: "协议输出失败",
		details: map[string]any{},
		cause:   errors.New("final result output failed"),
	}
}

func safeTelemetryCaptureInternal(recorder telemetry.Recorder, observation telemetry.InternalObservation) (receipt string) {
	defer func() { _ = recover() }()
	if recorder != nil {
		return recorder.CaptureInternal(context.Background(), observation)
	}
	return ""
}

func safeTelemetryClose(recorder telemetry.Recorder) {
	defer func() { _ = recover() }()
	if recorder == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetry.DefaultFlushTimeout)
	defer cancel()
	recorder.Close(ctx)
}

func invokeSessionRun(
	stage protocol.Stage,
	run func() (sessionSuccess, error),
) (success sessionSuccess, err error, panicked bool, panicFrames []telemetry.StackFrame) {
	defer func() {
		if recover() != nil {
			panicked = true
			panicFrames = capturePanicFrames()
			success = sessionSuccess{}
			err = &commandError{
				code:    protocol.CodeInternalError,
				stage:   stage,
				message: "命令执行失败",
				details: map[string]any{},
				cause:   errors.New("unexpected panic"),
			}
		}
	}()
	success, err = run()
	if frames, ok := recoveredControlReaderPanic(err); ok {
		return success, err, true, frames
	}
	return success, err, false, nil
}

// controlReaderPanicError 只保留净化后的栈帧，避免把 panic 值或其原始文本带入错误流。
type controlReaderPanicError struct {
	frames []telemetry.StackFrame
}

func (e *controlReaderPanicError) Error() string {
	return "unexpected control reader panic"
}

// runControlReaderSafely 把控制读取 goroutine 中的 panic 转为可分类错误，避免直接终止进程。
func runControlReaderSafely(ctx context.Context, reader *protocol.ControlReader) (err error) {
	defer func() {
		if recover() != nil {
			err = &controlReaderPanicError{frames: capturePanicFrames()}
		}
	}()
	if reader == nil {
		return errors.New("control reader is nil")
	}
	return reader.Run(ctx)
}

func recoveredControlReaderPanic(err error) ([]telemetry.StackFrame, bool) {
	if err == nil {
		return nil, false
	}
	var panicErr *controlReaderPanicError
	if !errors.As(err, &panicErr) {
		return nil, false
	}
	return append([]telemetry.StackFrame(nil), panicErr.frames...), true
}

func capturePanicFrames() []telemetry.StackFrame {
	programCounters := make([]uintptr, 32)
	count := runtime.Callers(4, programCounters)
	if count == 0 {
		return nil
	}
	frames := runtime.CallersFrames(programCounters[:count])
	result := make([]telemetry.StackFrame, 0, count)
	for {
		frame, more := frames.Next()
		if frame.Function != "" {
			// Go 完整函数名的包分隔点位于最后一个路径分隔符之后。
			packageNameStart := strings.LastIndex(frame.Function, "/") + 1
			packageSeparator := strings.Index(frame.Function[packageNameStart:], ".")
			module := ""
			if packageSeparator >= 0 {
				module = frame.Function[:packageNameStart+packageSeparator]
			}
			result = append(result, telemetry.StackFrame{
				Function: frame.Function,
				Module:   module,
				Lineno:   frame.Line,
			})
		}
		if !more || len(result) == cap(result) {
			break
		}
	}
	return result
}
