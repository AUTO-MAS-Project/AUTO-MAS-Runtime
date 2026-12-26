package protocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"unicode/utf8"
)

// ControlKind 标识一种 stdin 控制命令。
type ControlKind string

const (
	ControlCancel   ControlKind = "cancel"
	ControlShutdown ControlKind = "shutdown"
	ControlStatus   ControlKind = "status"
	ControlActivate ControlKind = "activate"

	// ShutdownTimeoutMinSeconds 和 ShutdownTimeoutMaxSeconds 由 CLI 与控制通道共用。
	ShutdownTimeoutMinSeconds = 1
	ShutdownTimeoutMaxSeconds = 120

	maxControlPayloadBytes  = 4096
	controlReaderBufferSize = maxControlPayloadBytes + 2
	controlLedgerCapacity   = 1024
	invalidControlMessage   = "已忽略无效的 stdin 控制命令"
)

// ControlCommand 是带协议版本的 stdin 控制请求。
type ControlCommand struct {
	Protocol               int         `json:"protocol"`
	Command                ControlKind `json:"command"`
	CommandID              string      `json:"commandId"`
	ShutdownTimeoutSeconds int         `json:"shutdownTimeoutSeconds,omitempty"`
}

// ControlDisposition 表示预处理后的命令能否被接受。
type ControlDisposition uint8

const (
	ControlDispositionUnknown ControlDisposition = iota
	ControlAccepted
	ControlNotApplicable
)

// ControlAction 提交一个已接受的控制命令。
type ControlAction func() error

// ControlHandler 预处理控制命令，但不立即施加副作用。
// PrepareControl、其返回的 action 与 CurrentControlStage 都在 ControlReader.mu 持有期间运行，
// 因此不得回调当前 ControlReader 的 StopAccepting。
type ControlHandler interface {
	PrepareControl(ControlCommand) (ControlDisposition, ControlAction, error)
	CurrentControlStage() Stage
}

// ControlShutdownPolicy 可选地决定 accepted shutdown 是否立即停止 reader。
// 未实现该接口时保持默认行为：shutdown 先停止 reader，再执行 action。
type ControlShutdownPolicy interface {
	StopAfterShutdown(ControlCommand) bool
}

// ControlWarningEmitter 发射无效控制输入产生的 warning。
// EmitWarning 在 ControlReader.mu 持有期间运行，因此不得回调当前 ControlReader 的 StopAccepting。
type ControlWarningEmitter interface {
	EmitWarning(WarningEvent) error
}

// ControlReader 读取并分派以换行符分隔的 stdin 控制命令。
type ControlReader struct {
	// mu 保护一次性运行状态和 commandId 去重账本，同时串行化 prepare、action 与 warning。
	mu      sync.Mutex
	started bool
	stopped bool
	// inputClosed 记录 Run 是否因输入到达 EOF 而结束；被 StopAccepting 或 ctx 终止时
	// 保持 false。backend supervise 据此把宿主断开解释为隐式 shutdown（增补 1 C13），
	// 其他命令不读它，Run 的返回值也不因此改变。
	inputClosed bool
	input       *bufio.Reader
	read        *controlReadTracker
	warnings    ControlWarningEmitter
	handler     ControlHandler
	allowed     map[ControlKind]struct{}
	seen        map[string]ControlKind
	order       [controlLedgerCapacity]string
	next        int
	size        int
}

// NewControlReader 构造带输入与去重上限的 stdin 控制读取器。
func NewControlReader(
	input io.Reader,
	warnings ControlWarningEmitter,
	handler ControlHandler,
	allowed ...ControlKind,
) (*ControlReader, error) {
	if interfaceIsNil(input) {
		return nil, fmt.Errorf("input must not be nil")
	}
	if interfaceIsNil(warnings) {
		return nil, fmt.Errorf("warning emitter must not be nil")
	}
	if interfaceIsNil(handler) {
		return nil, fmt.Errorf("control handler must not be nil")
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("at least one allowed control command is required")
	}

	allowedSet := make(map[ControlKind]struct{}, len(allowed))
	for _, command := range allowed {
		if !isKnownControlKind(command) {
			return nil, fmt.Errorf("unknown allowed control command %q", command)
		}
		if _, exists := allowedSet[command]; exists {
			return nil, fmt.Errorf("duplicate allowed control command %q", command)
		}
		allowedSet[command] = struct{}{}
	}

	trackedInput := &controlReadTracker{input: input}
	return &ControlReader{
		input:    bufio.NewReaderSize(trackedInput, controlReaderBufferSize),
		read:     trackedInput,
		warnings: warnings,
		handler:  handler,
		allowed:  allowedSet,
		seen:     make(map[string]ControlKind, controlLedgerCapacity),
	}, nil
}

// Run 同步读取控制命令，直到 EOF 或基础设施错误。
// ControlReader 只能运行一次；并发或后续调用都会返回错误。
func (r *ControlReader) Run(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("control context must not be nil")
	}

	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return fmt.Errorf("protocol control reader already started")
	}
	r.started = true
	r.mu.Unlock()

	for {
		r.mu.Lock()
		if r.stopped {
			r.mu.Unlock()
			return nil
		}
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		r.mu.Unlock()

		line, lineBytes, tooLong, hasLine, reachedEOF, err := r.readPhysicalLine()

		r.mu.Lock()
		if r.stopped {
			r.mu.Unlock()
			return nil
		}
		if contextErr := ctx.Err(); contextErr != nil {
			r.mu.Unlock()
			return contextErr
		}
		if err != nil {
			r.mu.Unlock()
			return fmt.Errorf("read stdin control: %w", err)
		}
		if !hasLine {
			r.inputClosed = true
			r.mu.Unlock()
			return nil
		}

		if tooLong {
			if err := r.emitInvalidControl(map[string]any{
				"reason":    "line_too_long",
				"lineBytes": lineBytes,
			}); err != nil {
				r.mu.Unlock()
				return err
			}
		} else {
			command, invalidDetails := parseControlCommand(line)
			if invalidDetails != nil {
				if err := r.emitInvalidControl(invalidDetails); err != nil {
					r.mu.Unlock()
					return err
				}
			} else if err := r.dispatch(command); err != nil {
				r.mu.Unlock()
				return err
			}
		}
		if reachedEOF {
			r.inputClosed = true
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
	}
}

// StopAccepting 阻止后续控制处理，并等待执行中的 prepare、action 或 warning 完成。
// 它不会中断正在阻塞的 stdin 读取。
func (r *ControlReader) StopAccepting() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
}

// InputClosed 报告 Run 是否因输入到达 EOF 而结束。
// 因 StopAccepting 或 ctx 取消结束时返回 false；Run 之前恒为 false。
func (r *ControlReader) InputClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inputClosed
}

func (r *ControlReader) readPhysicalLine() (
	line []byte,
	lineBytes int,
	tooLong bool,
	hasLine bool,
	reachedEOF bool,
	err error,
) {
	fragment, readErr := r.input.ReadSlice('\n')
	if err := r.read.synchronousError(); err != nil {
		return nil, 0, false, false, false, err
	}
	switch {
	case readErr == nil:
		line = fragment[:len(fragment)-1]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		return line, len(line), len(line) > maxControlPayloadBytes, true, false, nil
	case errors.Is(readErr, io.EOF):
		if len(fragment) == 0 {
			return nil, 0, false, false, true, nil
		}
		return fragment, len(fragment), len(fragment) > maxControlPayloadBytes, true, true, nil
	case errors.Is(readErr, bufio.ErrBufferFull):
		return r.drainOverlongLine(fragment)
	default:
		return nil, 0, false, false, false, readErr
	}
}

// drainOverlongLine 丢弃超长行的剩余片段，只累计长度，避免为恶意输入继续分配内存。
func (r *ControlReader) drainOverlongLine(first []byte) (
	line []byte,
	lineBytes int,
	tooLong bool,
	hasLine bool,
	reachedEOF bool,
	err error,
) {
	totalBytes := len(first)
	previousByte := first[len(first)-1]

	for {
		fragment, readErr := r.input.ReadSlice('\n')
		if err := r.read.synchronousError(); err != nil {
			return nil, 0, false, false, false, err
		}
		totalBytes += len(fragment)
		switch {
		case readErr == nil:
			payloadBytes := totalBytes - 1
			byteBeforeLF := previousByte
			if len(fragment) >= 2 {
				byteBeforeLF = fragment[len(fragment)-2]
			}
			if byteBeforeLF == '\r' {
				payloadBytes--
			}
			return nil, payloadBytes, true, true, false, nil
		case errors.Is(readErr, io.EOF):
			return nil, totalBytes, true, true, true, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			if len(fragment) > 0 {
				previousByte = fragment[len(fragment)-1]
			}
		default:
			return nil, 0, false, false, false, readErr
		}
	}
}

// controlReadTracker 保留底层 reader 与数据同时返回的非 EOF 错误，防止 bufio 延后后将其掩盖。
type controlReadTracker struct {
	input      io.Reader
	pendingErr error
}

func (r *controlReadTracker) Read(buffer []byte) (int, error) {
	n, err := r.input.Read(buffer)
	if err != nil {
		r.pendingErr = err
	}
	return n, err
}

func (r *controlReadTracker) synchronousError() error {
	if errors.Is(r.pendingErr, io.EOF) {
		return nil
	}
	return r.pendingErr
}

func (r *ControlReader) dispatch(command ControlCommand) error {
	if originalCommand, exists := r.seen[command.CommandID]; exists {
		if originalCommand == command.Command {
			return nil
		}
		return r.emitInvalidControl(WithControlCommandID(map[string]any{
			"reason":          "command_id_reused",
			"command":         command.Command,
			"originalCommand": originalCommand,
		}, command.CommandID))
	}
	r.remember(command)

	if _, allowed := r.allowed[command.Command]; !allowed {
		return r.emitCommandNotApplicable(command)
	}

	disposition, action, err := r.handler.PrepareControl(command)
	if err != nil {
		return fmt.Errorf("prepare stdin control %q: %w", command.Command, err)
	}
	switch disposition {
	case ControlAccepted:
		if action == nil {
			return fmt.Errorf("prepare stdin control %q: accepted command returned nil action", command.Command)
		}
		stopAfterShutdown := true
		if command.Command == ControlShutdown {
			if policy, ok := r.handler.(ControlShutdownPolicy); ok {
				stopAfterShutdown = policy.StopAfterShutdown(command)
			}
		}
		if command.Command == ControlShutdown && stopAfterShutdown {
			r.stopped = true
		}
		if err := action(); err != nil {
			return fmt.Errorf("apply stdin control %q: %w", command.Command, err)
		}
		return nil
	case ControlNotApplicable:
		if action != nil {
			return fmt.Errorf(
				"prepare stdin control %q: not-applicable command returned non-nil action",
				command.Command,
			)
		}
		return r.emitCommandNotApplicable(command)
	default:
		return fmt.Errorf(
			"prepare stdin control %q: disposition %d is not supported",
			command.Command,
			disposition,
		)
	}
}

// remember 用固定容量环形账本保存最近的 commandId，限制长期 supervise 进程的内存占用。
func (r *ControlReader) remember(command ControlCommand) {
	if r.size == controlLedgerCapacity {
		delete(r.seen, r.order[r.next])
	} else {
		r.size++
	}
	r.order[r.next] = command.CommandID
	r.next = (r.next + 1) % controlLedgerCapacity
	r.seen[command.CommandID] = command.Command
}

func (r *ControlReader) emitCommandNotApplicable(command ControlCommand) error {
	return r.emitInvalidControl(WithControlCommandID(map[string]any{
		"reason":  "command_not_applicable",
		"command": command.Command,
	}, command.CommandID))
}

func (r *ControlReader) emitInvalidControl(details map[string]any) error {
	stage := r.handler.CurrentControlStage()
	if !IsKnownStage(stage) {
		return fmt.Errorf("emit invalid stdin control warning: unknown current stage %q", stage)
	}
	warning, err := NewWarningEvent(
		CodeInvalidControlCommand,
		stage,
		invalidControlMessage,
		details,
	)
	if err != nil {
		return fmt.Errorf("construct invalid stdin control warning: %w", err)
	}
	if err := r.warnings.EmitWarning(warning); err != nil {
		return fmt.Errorf("emit invalid stdin control warning: %w", err)
	}
	return nil
}

func parseControlCommand(line []byte) (ControlCommand, map[string]any) {
	if len(line) == 0 {
		return ControlCommand{}, map[string]any{
			"reason":    "empty_line",
			"lineBytes": 0,
		}
	}
	if !utf8.Valid(line) {
		return ControlCommand{}, map[string]any{
			"reason":    "invalid_utf8",
			"lineBytes": len(line),
		}
	}
	if !json.Valid(line) {
		return ControlCommand{}, map[string]any{
			"reason":    "invalid_json",
			"lineBytes": len(line),
		}
	}

	fields, invalidDetails := decodeControlFields(line)
	if invalidDetails != nil {
		return ControlCommand{}, invalidDetails
	}
	for _, field := range []string{"protocol", "command", "commandId"} {
		if _, exists := fields[field]; !exists {
			return ControlCommand{}, map[string]any{
				"reason": "missing_field",
				"field":  field,
			}
		}
	}

	var command ControlCommand
	if isJSONNull(fields["protocol"]) || json.Unmarshal(fields["protocol"], &command.Protocol) != nil {
		return ControlCommand{}, invalidFieldDetails("protocol")
	}
	if isJSONNull(fields["command"]) || json.Unmarshal(fields["command"], &command.Command) != nil {
		return ControlCommand{}, invalidFieldDetails("command")
	}
	if isJSONNull(fields["commandId"]) || json.Unmarshal(fields["commandId"], &command.CommandID) != nil {
		return ControlCommand{}, invalidFieldDetails("commandId")
	}

	if raw, ok := fields["shutdownTimeoutSeconds"]; ok {
		if command.Command != ControlShutdown || json.Unmarshal(raw, &command.ShutdownTimeoutSeconds) != nil ||
			command.ShutdownTimeoutSeconds < ShutdownTimeoutMinSeconds || command.ShutdownTimeoutSeconds > ShutdownTimeoutMaxSeconds {
			return ControlCommand{}, invalidFieldDetails("shutdownTimeoutSeconds")
		}
	}

	if command.Protocol != Version {
		return ControlCommand{}, map[string]any{
			"reason":           "unsupported_protocol",
			"expectedProtocol": Version,
			"receivedProtocol": command.Protocol,
		}
	}
	if !validOperationID(command.CommandID) {
		return ControlCommand{}, map[string]any{
			"reason": "invalid_command_id",
			"field":  "commandId",
		}
	}
	if !isKnownControlKind(command.Command) {
		return ControlCommand{}, WithControlCommandID(map[string]any{
			"reason":  "unsupported_command",
			"command": command.Command,
		}, command.CommandID)
	}
	return command, nil
}

// decodeControlFields 使用 token 流拒绝重复字段和未知字段，避免普通 Unmarshal 的覆盖语义。
func decodeControlFields(line []byte) (map[string]json.RawMessage, map[string]any) {
	decoder := json.NewDecoder(bytes.NewReader(line))
	first, err := decoder.Token()
	if err != nil {
		return nil, invalidJSONDetails(len(line))
	}
	delimiter, ok := first.(json.Delim)
	if !ok || delimiter != '{' {
		return nil, invalidJSONDetails(len(line))
	}

	fields := make(map[string]json.RawMessage, 3)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, invalidJSONDetails(len(line))
		}
		field, ok := token.(string)
		if !ok {
			return nil, invalidJSONDetails(len(line))
		}
		if _, exists := fields[field]; exists {
			return nil, map[string]any{
				"reason": "duplicate_field",
				"field":  field,
			}
		}
		if !isControlField(field) {
			return nil, map[string]any{
				"reason": "unknown_field",
				"field":  field,
			}
		}

		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, invalidJSONDetails(len(line))
		}
		fields[field] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, invalidJSONDetails(len(line))
	}
	if token, err := decoder.Token(); err != io.EOF || token != nil {
		return nil, invalidJSONDetails(len(line))
	}
	return fields, nil
}

func invalidJSONDetails(lineBytes int) map[string]any {
	return map[string]any{
		"reason":    "invalid_json",
		"lineBytes": lineBytes,
	}
}

func invalidFieldDetails(field string) map[string]any {
	return map[string]any{
		"reason": "invalid_field",
		"field":  field,
	}
}

func isJSONNull(value json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

func isControlField(field string) bool {
	switch field {
	case "protocol", "command", "commandId", "shutdownTimeoutSeconds":
		return true
	default:
		return false
	}
}

func isKnownControlKind(command ControlKind) bool {
	switch command {
	case ControlCancel, ControlShutdown, ControlStatus, ControlActivate:
		return true
	default:
		return false
	}
}

// WithControlCommandID 复制 details，并把副本关联到一个控制命令。
func WithControlCommandID(details map[string]any, commandID string) map[string]any {
	copied := make(map[string]any, len(details)+1)
	for key, value := range details {
		copied[key] = value
	}
	copied["controlCommandId"] = commandID
	return copied
}
