package uv

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/process"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

const (
	uvPythonInstallDirEnv = "UV_PYTHON_INSTALL_DIR"
	uvCacheDirEnv         = "UV_CACHE_DIR"
	uvProjectEnvironment  = "UV_PROJECT_ENVIRONMENT"
	uvManagedPythonEnv    = "UV_MANAGED_PYTHON"
	uvNoModifyPathEnv     = "UV_NO_MODIFY_PATH"
	uvPythonInstallBinEnv = "UV_PYTHON_INSTALL_BIN"
	uvColorEnv            = "UV_COLOR"
	uvNoProgressEnv       = "UV_NO_PROGRESS"
	uvNoSystemConfigEnv   = "UV_NO_SYSTEM_CONFIG"
	// uvNoConfigEnv 让 uv 不去发现任何 uv.toml / pyproject [tool.uv] 设置层（增补 2 C20）：
	// UV_NO_SYSTEM_CONFIG 只挡系统级，用户级 %APPDATA%\uv\uv.toml 与项目父目录里的配置
	// 仍会把 index-url 之类塞进来，让 `uv lock --check` 对着别的索引判锁过期。
	// 项目自身的 [tool.uv.sources] 等元数据不属于设置层，不受影响（uv 0.12.3 实测）。
	uvNoConfigEnv = "UV_NO_CONFIG"
	// noProxyEnv 是 Runtime 唯一会改写的宿主代理变量：uv（reqwest）会把发往 127.0.0.1 回环中继的
	// 请求也送进 HTTP(S)_PROXY / ALL_PROXY，而 NO_PROXY=localhost 并不豁免 127.0.0.1（uv 0.12.3 实测），
	// 所以宿主值原样保留、缺的回环项补齐后以规范大写键下发。
	noProxyEnv                = "NO_PROXY"
	autoMASUVExecutable       = "AUTO_MAS_UV_EXE"
	autoMASProtocol           = "AUTO_MAS_RUNTIME_PROTOCOL"
	autoMASVersion            = "AUTO_MAS_EXPECTED_VERSION"
	autoMASCommit             = "AUTO_MAS_EXPECTED_COMMIT"
	autoMASOperationID        = "AUTO_MAS_OPERATION_ID"
	autoMASStartReason        = "AUTO_MAS_START_REASON"
	autoMASTimedResumeFrom    = "AUTO_MAS_TIMED_RESUME_FROM"
	autoMASRestoreManifest    = "AUTO_MAS_RESTORE_MANIFEST"
	autoMASSupervised         = "AUTO_MAS_SUPERVISED"
	autoMASDeferBusinessStart = "AUTO_MAS_DEFER_BUSINESS_START"
	// 以下四个键按增补 1 C11 下发受管基础设施与有序镜像源，与上面五个身份键
	// 同属受监督进程的环境契约：宿主同名变量被清除，调用方也不能经
	// RunOptions.Environment 覆盖。
	autoMASUVCacheDir         = "AUTO_MAS_UV_CACHE_DIR"
	autoMASUVPythonInstallDir = "AUTO_MAS_UV_PYTHON_INSTALL_DIR"
	autoMASMirrorPackageIndex = "AUTO_MAS_MIRROR_PACKAGE_INDEX"
	autoMASMirrorPython       = "AUTO_MAS_MIRROR_PYTHON"
	// mirrorSourceSeparator 是有序源列表的分隔符；单个源里不得出现它。
	mirrorSourceSeparator = ";"
	// autoMASSupervisedPort 按增补 1 C12 注入受监督后端的监听端口；它同样是受控键，
	// 宿主同名变量不得穿透——否则正式版与开发版并存时后端会听错端口。
	autoMASSupervisedPort = "AUTO_MAS_SUPERVISED_PORT"
	// 受监督端口的合法范围（增补 1 C12）：避开特权端口，不超过 TCP 上限。
	minSupervisedPort    = 1024
	maxSupervisedPort    = 65535
	autoMASTelemetry     = "AUTO_MAS_TELEMETRY"
	autoMASSentryDSN     = "AUTO_MAS_SENTRY_DSN"
	autoMASSentryEnv     = "AUTO_MAS_SENTRY_ENVIRONMENT"
	autoMASSentryRelease = "AUTO_MAS_SENTRY_RELEASE"
	maxUVOutputLineBytes = 1 << 20
	maxUVOutputBytes     = 4 << 20
	// uvCaptureTruncatedNotice 追加在诊断快照末尾，说明输出被截断而非 uv 失败。
	uvCaptureTruncatedNotice = "\n[uv 输出已截断：超过诊断保留上限]\n"
	maxUVStreamBytes         = 16 << 20
)

// RunnerConfig 描述一个受管 uv 执行器的固定目录上下文。
type RunnerConfig struct {
	Executable       string
	ProjectDir       string
	PythonInstallDir string
	ProjectEnvDir    string
	CacheDir         string
	Clock            func() time.Time
}

// RunOptions 描述单次 uv 调用的可变信息。
type RunOptions struct {
	Stage protocol.Stage
	// WorkingDir 是子进程的工作目录；为空时回退 ProjectDir。
	// managed 后端按增补 1 C6 传 app-root，使用户数据不再落在会被
	// workspace sync 整体替换的 repo/ 里；一次性 uv 命令都不传，行为不变。
	WorkingDir       string
	ProjectDir       string
	PythonInstallDir string
	ProjectEnvDir    string
	CacheDir         string
	// Environment 只接受非受控诊断变量，以及 network.go 明确允许的 UV 网络键；
	// Runtime-only 遥测键会被拒绝，StartManaged 会清除并覆盖全部 AUTO_MAS 监督键。
	Environment   map[string]string
	PythonVersion string
	Branch        string
	Commit        string
	Line          LineFunc
}

// LineFunc 接收 uv stdout/stderr 的逐行诊断。
// Runner 同步调用回调，因此实现必须快速返回、尊重 ctx 取消，不能等待
// 不受控的外部事件；回调返回错误会立即终止 uv 进程。
type LineFunc func(ctx context.Context, stream, line string) error

// UVResult 保存一次 uv 进程的稳定结果与受限诊断摘要。
type UVResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Duration time.Duration
}

// runnerJob 是一次性 uv 命令消费的最小进程隔离能力。
type runnerJob interface {
	Assign(uint32) error
	Terminate(uint32) error
	Close() error
}

// UVRunner 是 Runtime 唯一的 uv 子进程执行入口。
type UVRunner struct {
	Executable       string
	ProjectDir       string
	PythonInstallDir string
	ProjectEnvDir    string
	CacheDir         string
	Clock            func() time.Time
	newJob           func() (runnerJob, error)
	resumeProcess    func(*os.Process) error
}

// NewRunner 创建固定可执行文件的 uv 执行器。
func NewRunner(config RunnerConfig) (*UVRunner, error) {
	if config.Executable == "" || config.PythonInstallDir == "" ||
		config.ProjectEnvDir == "" || config.CacheDir == "" {
		return nil, errors.New("uv runner configuration is incomplete")
	}
	if !process.Supported() {
		return nil, process.ErrUnsupported
	}
	return &UVRunner{
		Executable:       config.Executable,
		ProjectDir:       config.ProjectDir,
		PythonInstallDir: config.PythonInstallDir,
		ProjectEnvDir:    config.ProjectEnvDir,
		CacheDir:         config.CacheDir,
		Clock:            config.Clock,
	}, nil
}

// Run 使用参数数组执行 uv，并在退出码非零时返回结构化错误。
func (r *UVRunner) Run(
	ctx context.Context,
	args []string,
	options RunOptions,
) (UVResult, error) {
	if ctx == nil {
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			map[string]any{"failureKind": "request_invalid"},
			errors.New("uv runner context is nil"),
		)
	}
	if r == nil || r.Executable == "" || len(args) == 0 {
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			map[string]any{"failureKind": "request_invalid"},
			errors.New("uv runner request is invalid"),
		)
	}
	if err := ctx.Err(); err != nil {
		return UVResult{}, runnerCancellationError(options.Stage, map[string]any{}, err)
	}
	resolved := r.resolveOptions(options)
	if err := validateRunnerPaths(resolved); err != nil {
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			map[string]any{"failureKind": "path_invalid"},
			err,
		)
	}
	if native, ok := r.runNative(ctx, args, options, resolved); ok {
		return native.result, native.err
	}
	runContext, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	command := exec.CommandContext(runContext, r.Executable, args...)
	configureUVCommand(command)
	command.Dir = resolved.WorkingDir
	command.Env = buildEnvironment(resolved)
	// 不使用 command.StdoutPipe/StderrPipe：那两者返回的读端归 exec 所有，
	// command.Wait() 会在子进程退出后立即关闭它们，导致仍在进行或尚未被调度的
	// 读取拿到 os.ErrClosed，进而把成功的 uv 运行误判为「输出读取失败」，
	// 并可能丢掉全部输出（例如 uv --version 的版本号）。
	// 这里自己持有读端，Wait 便无法提前关闭；写端在 Start 之后立刻关闭，
	// 于是 EOF 只取决于子进程树是否还持有写端句柄。
	stdout, stdoutWrite, err := os.Pipe()
	if err != nil {
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			map[string]any{"failureKind": "pipe_open_failed"},
			err,
		)
	}
	defer func() { _ = stdout.Close() }()
	stderr, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdoutWrite.Close()
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			map[string]any{"failureKind": "pipe_open_failed"},
			err,
		)
	}
	defer func() { _ = stderr.Close() }()
	command.Stdout = stdoutWrite
	command.Stderr = stderrWrite
	clock := r.Clock
	if clock == nil {
		clock = time.Now
	}
	started := clock()
	startErr := command.Start()
	// 子进程已持有写端的副本，父进程这一份必须立刻关闭，否则永远读不到 EOF。
	closeWriteErr := errors.Join(stdoutWrite.Close(), stderrWrite.Close())
	if startErr != nil {
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			startFailureDetails(resolved, startErr),
			errors.Join(startErr, closeWriteErr),
		)
	}
	if closeWriteErr != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return UVResult{}, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			map[string]any{"failureKind": "pipe_close_failed"},
			closeWriteErr,
		)
	}
	newJob := r.newJob
	if newJob == nil {
		newJob = func() (runnerJob, error) { return process.NewJob() }
	}
	job, jobErr := newJob()
	if errors.Is(jobErr, process.ErrUnsupported) {
		_ = command.Process.Kill()
		_ = command.Wait()
		return UVResult{}, newError(
			protocol.CodeUnsupportedMode,
			options.Stage,
			"当前平台尚不支持 uv 进程树监督",
			map[string]any{"failureKind": "process_isolation_unsupported"},
			jobErr,
		)
	}
	if jobErr != nil {
		_ = command.Process.Kill()
		waitErr := command.Wait()
		failure := newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 进程隔离失败",
			map[string]any{"failureKind": "process_isolation_failed"},
			jobErr,
		)
		failure.diagnostics = isolationDiagnostics(UVResult{ExitCode: exitCode(waitErr), Duration: clock().Sub(started)}, resolved, "create_job", jobErr)
		return UVResult{}, failure
	}
	if job != nil {
		if err := job.Assign(uint32(command.Process.Pid)); err != nil {
			_ = command.Process.Kill()
			waitErr := command.Wait()
			_ = job.Close()
			failure := newError(
				protocol.CodeUVExecFailed,
				options.Stage,
				"uv 进程隔离失败",
				map[string]any{"failureKind": "process_isolation_failed"},
				err,
			)
			failure.diagnostics = isolationDiagnostics(UVResult{ExitCode: exitCode(waitErr), Duration: clock().Sub(started)}, resolved, "assign_job", err)
			return UVResult{}, failure
		}
	}
	// 挂起创建阻止短命探针先于 Assign 退出，也阻止未纳管的后代逃出 Job。
	// 取消先于恢复检查，避免退出期间再开始 uv 的业务工作。
	if err := ctx.Err(); err != nil {
		killErr := command.Process.Kill()
		waitErr := command.Wait()
		var closeErr error
		if job != nil {
			closeErr = job.Close()
		}
		return UVResult{}, runnerCancellationError(options.Stage, map[string]any{}, errors.Join(err, killErr, waitErr, closeErr))
	}
	resumeProcess := r.resumeProcess
	if resumeProcess == nil {
		resumeProcess = process.ResumeSuspended
	}
	if err := resumeProcess(command.Process); err != nil {
		killErr := command.Process.Kill()
		waitErr := command.Wait()
		var closeErr error
		if job != nil {
			closeErr = job.Close()
		}
		// CommandContext 可能在上次检查后结束挂起进程，线程恢复失败仍应保留取消语义。
		if cancelErr := ctx.Err(); cancelErr != nil {
			return UVResult{}, runnerCancellationError(options.Stage, map[string]any{}, errors.Join(cancelErr, err, killErr, waitErr, closeErr))
		}
		failure := newError(protocol.CodeUVExecFailed, options.Stage, "uv 进程隔离失败",
			map[string]any{"failureKind": "process_isolation_failed"}, errors.Join(err, killErr, waitErr, closeErr))
		failure.diagnostics = isolationDiagnostics(UVResult{ExitCode: exitCode(waitErr), Duration: clock().Sub(started)}, resolved, "resume_process", err)
		return UVResult{}, failure
	}
	jobStop := make(chan struct{})
	jobDone := make(chan struct{})
	if job != nil {
		go func() {
			defer close(jobDone)
			select {
			case <-runContext.Done():
				_ = job.Terminate(1)
			case <-jobStop:
			}
		}()
	}
	callbackCtx, cancelCallback := context.WithCancel(runContext)
	defer cancelCallback()
	stdoutResult := make(chan streamResult, 1)
	stderrResult := make(chan streamResult, 1)
	lineSink := func(stream, line string) error {
		if resolved.Line == nil {
			return nil
		}
		if err := callbackCtx.Err(); err != nil {
			return err
		}
		if err := resolved.Line(callbackCtx, stream, line); err != nil {
			cancelCallback()
			cancelRun()
			if job != nil {
				_ = job.Terminate(1)
			}
			return err
		}
		return nil
	}
	outputOverflow := func() {
		cancelCallback()
		cancelRun()
		if job != nil {
			_ = job.Terminate(1)
		}
	}
	go readUVStream("stdout", stdout, lineSink, outputOverflow, stdoutResult)
	go readUVStream("stderr", stderr, lineSink, outputOverflow, stderrResult)
	waitErr := command.Wait()
	if job != nil {
		close(jobStop)
		<-jobDone
		if err := job.Close(); err != nil {
			waitErr = errors.Join(waitErr, err)
		}
	}
	stdoutValue, stderrValue, drainErr := awaitUVStreams(stdout, stderr, stdoutResult, stderrResult, time.Second, cancelCallback)
	duration := clock().Sub(started)
	result := UVResult{
		ExitCode: exitCode(waitErr),
		Stdout:   stdoutValue.output,
		Stderr:   stderrValue.output,
		Duration: duration,
	}
	streamErr := errors.Join(stdoutValue.err, stderrValue.err, drainErr)
	if err := ctx.Err(); err != nil {
		return result, runnerCancellationError(options.Stage, runnerDetails(result, resolved), err)
	}
	if streamErr != nil {
		return result, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 输出读取失败",
			runnerFailureDetails(result, resolved, "output_read_failed"),
			streamErr,
		)
	}
	if waitErr != nil {
		return result, newError(
			protocol.CodeUVExecFailed,
			options.Stage,
			"uv 执行失败",
			runnerFailureDetails(result, resolved, "nonzero_exit"),
			waitErr,
		)
	}
	return result, nil
}

// CheckVersion 验证受管 uv 的 --version 输出是否报告固定版本。
func (r *UVRunner) CheckVersion(
	ctx context.Context,
	expected string,
	stage protocol.Stage,
	line LineFunc,
) error {
	return r.CheckVersionWithOptions(ctx, expected, RunOptions{Stage: stage, Line: line})
}

// CheckVersionWithOptions 使用调用方显式提供的路径上下文验证受管 uv 版本。
func (r *UVRunner) CheckVersionWithOptions(ctx context.Context, expected string, options RunOptions) error {
	if runtime.GOOS == "darwin" && r != nil && r.Executable != "" && ctx != nil && ctx.Err() == nil {
		if err := checkDarwinUVExecutable(ctx, r.Executable, expected, options.Stage); err != nil {
			return err
		}
	}
	result, err := r.Run(ctx, []string{"--version"}, options)
	if err != nil {
		return err
	}
	if !uvVersionOutputMatches(result.Stdout, expected) {
		return newError(
			protocol.CodeUVVersionMismatch,
			options.Stage,
			"uv 版本校验失败",
			map[string]any{
				"expectedVersion": expected,
			},
			errors.New("uv reported an unexpected version"),
		)
	}
	return nil
}

func uvVersionOutputMatches(output, expected string) bool {
	if expected == "" || strings.ContainsAny(expected, " \t\r\n") {
		return false
	}
	normalized := normalizeVersionOutput(output)
	if strings.ContainsAny(normalized, "\t\r\n") || !strings.HasPrefix(normalized, "uv ") {
		return false
	}
	reported, metadata, hasMetadata := strings.Cut(strings.TrimPrefix(normalized, "uv "), " ")
	if reported != expected {
		return false
	}
	if !hasMetadata {
		return true
	}
	if len(metadata) < 3 || metadata[0] != '(' || metadata[len(metadata)-1] != ')' {
		return false
	}
	inner := metadata[1 : len(metadata)-1]
	return inner != "" && strings.TrimSpace(inner) == inner && !strings.ContainsAny(inner, "()\r\n")
}

func normalizeVersionOutput(output string) string {
	if strings.HasSuffix(output, "\r\n") {
		return strings.TrimSuffix(output, "\r\n")
	}
	if strings.HasSuffix(output, "\n") {
		return strings.TrimSuffix(output, "\n")
	}
	return output
}

type resolvedRunOptions struct {
	WorkingDir       string
	ProjectDir       string
	PythonInstallDir string
	ProjectEnvDir    string
	CacheDir         string
	Environment      map[string]string
	Line             LineFunc
	PythonVersion    string
	Branch           string
	Commit           string
}

func (r *UVRunner) resolveOptions(options RunOptions) resolvedRunOptions {
	values := resolvedRunOptions{
		ProjectDir:       r.ProjectDir,
		PythonInstallDir: r.PythonInstallDir,
		ProjectEnvDir:    r.ProjectEnvDir,
		CacheDir:         r.CacheDir,
		Environment:      cloneEnvironment(options.Environment),
		Line:             options.Line,
		PythonVersion:    options.PythonVersion,
		Branch:           options.Branch,
		Commit:           options.Commit,
	}
	if options.ProjectDir != "" {
		values.ProjectDir = options.ProjectDir
	}
	if options.PythonInstallDir != "" {
		values.PythonInstallDir = options.PythonInstallDir
	}
	if options.ProjectEnvDir != "" {
		values.ProjectEnvDir = options.ProjectEnvDir
	}
	if options.CacheDir != "" {
		values.CacheDir = options.CacheDir
	}
	// WorkingDir 在 ProjectDir 解析完成之后再定，回退值必须是最终的
	// ProjectDir，否则 development 传 ProjectDir 时 cwd 会漂到 runner 默认值。
	values.WorkingDir = values.ProjectDir
	if options.WorkingDir != "" {
		values.WorkingDir = options.WorkingDir
	}
	return values
}

func validateRunnerPaths(options resolvedRunOptions) error {
	for name, path := range map[string]string{
		"working directory":             options.WorkingDir,
		"project directory":             options.ProjectDir,
		"python install directory":      options.PythonInstallDir,
		"project environment directory": options.ProjectEnvDir,
		"uv cache directory":            options.CacheDir,
	} {
		if path == "" || strings.ContainsRune(path, '\x00') {
			return errors.New(name + " is invalid")
		}
	}
	return nil
}

func buildEnvironment(options resolvedRunOptions) []string {
	return buildEnvironmentWithSupervision(options, nil)
}

func buildEnvironmentWithSupervision(options resolvedRunOptions, supervision map[string]string) []string {
	controlled := map[string]string{
		uvPythonInstallDirEnv: options.PythonInstallDir,
		uvCacheDirEnv:         options.CacheDir,
		uvProjectEnvironment:  options.ProjectEnvDir,
		uvManagedPythonEnv:    "1",
		uvNoModifyPathEnv:     "1",
		uvPythonInstallBinEnv: "0",
		uvColorEnv:            "never",
		uvNoProgressEnv:       "1",
		uvNoSystemConfigEnv:   "1",
		uvNoConfigEnv:         "1",
	}
	for key, value := range supervision {
		controlled[key] = value
	}
	reserved := make([]string, 0, len(controlled)+1)
	for key := range controlled {
		reserved = append(reserved, key)
	}
	overrides := make(map[string]string, len(options.Environment))
	optionKeys := make([]string, 0, len(options.Environment))
	for key := range options.Environment {
		optionKeys = append(optionKeys, key)
	}
	sort.Strings(optionKeys)
	for _, key := range optionKeys {
		value := options.Environment[key]
		canonicalKey, allowedUV := canonicalUVOverrideKey(key)
		_, supervisionKey := canonicalSupervisionEnvironmentKey(key)
		if strings.EqualFold(key, "PATH") || isRuntimeOnlyEnvironmentKey(key) || containsEnvironmentKey(reserved, key) ||
			(isUVEnvironmentKey(key) && !allowedUV) || supervisionKey {
			continue
		}
		if allowedUV {
			key = canonicalKey
		}
		overrides[key] = value
	}
	values := make([]string, 0, len(os.Environ())+len(controlled)+len(overrides))
	for _, entry := range os.Environ() {
		key, _, found := strings.Cut(entry, "=")
		if found {
			if isRuntimeOnlyEnvironmentKey(key) || isUVEnvironmentKey(key) || isSupervisionEnvironmentKey(key) || containsEnvironmentKey(reserved, key) ||
				isIsolatedHostEnvironmentKey(key) || containsEnvironmentKeyMap(overrides, key) {
				continue
			}
		}
		values = append(values, entry)
	}
	keys := make([]string, 0, len(controlled)+len(overrides))
	for key := range controlled {
		keys = append(keys, key)
	}
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value, managed := controlled[key]
		if !managed {
			value = overrides[key]
		}
		values = append(values, key+"="+value)
	}
	return ensureLoopbackNoProxy(values)
}

// loopbackNoProxyEntries 是 NO_PROXY 里必须出现的回环项：中继与受监督后端的本机端口都只用这两个名字。
var loopbackNoProxyEntries = []string{"127.0.0.1", "localhost"}

// ensureLoopbackNoProxy 把环境里所有大小写变体的 NO_PROXY 合并成唯一的规范键，并补上回环项；
// 值为 "*" 时已经豁免一切，原样保留。宿主与 RunOptions 都没给时也会注入，因为代理可能来自
// 系统设置而不是环境变量。
func ensureLoopbackNoProxy(values []string) []string {
	existing := ""
	kept := make([]string, 0, len(values)+1)
	for _, entry := range values {
		key, value, found := strings.Cut(entry, "=")
		if found && strings.EqualFold(key, noProxyEnv) {
			// 后出现的是 RunOptions 覆盖值（宿主同名项已在前面被剔除），以它为准。
			existing = value
			continue
		}
		kept = append(kept, entry)
	}
	return append(kept, noProxyEnv+"="+withLoopbackNoProxy(existing))
}

func withLoopbackNoProxy(value string) string {
	entries := make([]string, 0, 4)
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if item == "*" {
			return "*"
		}
		entries = append(entries, item)
	}
	for _, loopback := range loopbackNoProxyEntries {
		if !containsEnvironmentKey(entries, loopback) {
			entries = append(entries, loopback)
		}
	}
	return strings.Join(entries, ",")
}

// passthroughPythonEnvironmentKeys 是宿主 PYTHON* 变量里仅有的四个放行项：它们只影响编码、缓冲与
// 字节码落盘，不改变解释器加载什么代码、以什么模式运行。
var passthroughPythonEnvironmentKeys = []string{
	"PYTHONIOENCODING",
	"PYTHONUTF8",
	"PYTHONUNBUFFERED",
	"PYTHONDONTWRITEBYTECODE",
}

// isolatedHostEnvironmentKeys 列出 PYTHON* 之外同样不从宿主继承的变量：激活中的虚拟环境会让 uv 报警或
// 选错解释器；FORCE_COLOR / CLICOLOR_FORCE 会压过 UV_COLOR=never 往诊断里塞 ANSI 序列；RUST_LOG 不加 -v
// 也会让 uv 往 stderr 倾倒 TRACE 日志（uv 0.12.3 实测）。
var isolatedHostEnvironmentKeys = []string{
	"VIRTUAL_ENV",
	"VIRTUAL_ENV_PROMPT",
	"CONDA_PREFIX",
	"CONDA_DEFAULT_ENV",
	"__PYVENV_LAUNCHER__",
	"FORCE_COLOR",
	"CLICOLOR_FORCE",
	"CLICOLOR",
	"NO_COLOR",
	"RUST_LOG",
	"RUST_BACKTRACE",
	"RUST_MIN_STACK",
}

// isIsolatedHostEnvironmentKey 报告宿主变量是否属于会改变 uv 自身或它拉起的 Python 解释器行为的那一类
// （增补 2 C20）：PYTHONHOME 让解释器起不来、PYTHONPATH 让宿主的包盖住项目依赖、PYTHONSAFEPATH 让入口
// 找不到 app、PYTHONWARNINGS=error 直接崩、PYTHONINSPECT 让进程退不出。名单只作用于 os.Environ()，
// Runtime 自己经 RunOptions.Environment 显式注入的值不受影响。
func isIsolatedHostEnvironmentKey(key string) bool {
	if len(key) >= 6 && strings.EqualFold(key[:6], "PYTHON") {
		// 按前缀整体拒绝而不是逐个列举 CPython 的变量：新版本解释器加的变量默认也不放行。
		return !containsEnvironmentKey(passthroughPythonEnvironmentKeys, key)
	}
	return containsEnvironmentKey(isolatedHostEnvironmentKeys, key)
}

func canonicalSupervisionEnvironmentKey(key string) (string, bool) {
	for _, managed := range []string{
		autoMASUVExecutable,
		autoMASProtocol,
		autoMASVersion,
		autoMASCommit,
		autoMASOperationID,
		autoMASStartReason,
		autoMASTimedResumeFrom,
		autoMASRestoreManifest,
		autoMASSupervised,
		autoMASDeferBusinessStart,
		autoMASUVCacheDir,
		autoMASUVPythonInstallDir,
		autoMASMirrorPackageIndex,
		autoMASMirrorPython,
		autoMASSupervisedPort,
	} {
		if strings.EqualFold(key, managed) {
			return managed, true
		}
	}
	return "", false
}

func isSupervisionEnvironmentKey(key string) bool {
	_, ok := canonicalSupervisionEnvironmentKey(key)
	return ok
}

// isRuntimeOnlyEnvironmentKey 阻止仅供 Runtime 配置的观测键跨越 uv/Python 进程边界。
func isRuntimeOnlyEnvironmentKey(key string) bool {
	return strings.EqualFold(key, "AUTO_MAS_STARTUP_SAMPLE") || strings.EqualFold(key, autoMASTelemetry) ||
		strings.EqualFold(key, "AUTO_MAS_RUNTIME_DEFER_BUSINESS_START") ||
		strings.EqualFold(key, autoMASSentryDSN) ||
		strings.EqualFold(key, autoMASSentryEnv) ||
		strings.EqualFold(key, autoMASSentryRelease)
}

func isUVEnvironmentKey(key string) bool {
	return len(key) >= 3 && strings.EqualFold(key[:3], "UV_")
}

func canonicalUVOverrideKey(key string) (string, bool) {
	switch {
	case strings.EqualFold(key, uvOfflineEnv):
		return uvOfflineEnv, true
	case strings.EqualFold(key, uvPythonInstallMirrorEnv):
		return uvPythonInstallMirrorEnv, true
	case strings.EqualFold(key, uvHTTPTimeoutEnv):
		return uvHTTPTimeoutEnv, true
	case strings.EqualFold(key, uvConcurrentDownloadsEnv):
		return uvConcurrentDownloadsEnv, true
	default:
		return "", false
	}
}

func containsEnvironmentKey(keys []string, want string) bool {
	for _, key := range keys {
		if strings.EqualFold(key, want) {
			return true
		}
	}
	return false
}

func containsEnvironmentKeyMap(values map[string]string, want string) bool {
	for key := range values {
		if strings.EqualFold(key, want) {
			return true
		}
	}
	return false
}

type streamResult struct {
	output string
	err    error
}

func readUVStream(
	stream string,
	reader io.Reader,
	callback func(string, string) error,
	overflow func(),
	result chan<- streamResult,
) {
	var builder strings.Builder
	readerWithBuffer := bufio.NewReader(reader)
	var line []byte
	lineTooLong := false
	var streamErr error
	var consumed int64
	overflowed := false
	captureTruncated := false
	// maxUVOutputBytes 是「留多少输出用于诊断」的快照上限，不是流上限；
	// 流上限是 maxUVStreamBytes，超出它才会 overflow() 杀掉 uv。
	// 因此达到快照上限只截断并标记，不能记为错误——否则依赖数量足够多的
	// uv sync 会因为「日志太长」而确定性失败，且重试无效。
	// 截断标记要占用配额，故正文预算为 maxUVOutputBytes 减去标记长度，
	// 保证含标记的快照总长仍不超过 maxUVOutputBytes。
	captureBudget := maxUVOutputBytes - len(uvCaptureTruncatedNotice)
	markCaptureTruncated := func() {
		if captureTruncated {
			return
		}
		captureTruncated = true
		_, _ = builder.WriteString(uvCaptureTruncatedNotice)
	}
	processLine := func(value []byte, hasNewline bool) {
		if len(value) == 0 && !hasNewline {
			return
		}
		if builder.Len() < captureBudget {
			remaining := captureBudget - builder.Len()
			if len(value) > remaining {
				_, _ = builder.Write(value[:remaining])
				markCaptureTruncated()
			} else {
				_, _ = builder.Write(value)
			}
		} else {
			markCaptureTruncated()
		}
		if consumed > maxUVStreamBytes && !overflowed {
			overflowed = true
			recordFirstError(&streamErr, errors.New("uv output exceeds stream limit"))
			if overflow != nil {
				overflow()
			}
		}
		if callback != nil {
			lineValue := strings.TrimSuffix(string(value), "\n")
			lineValue = strings.TrimSuffix(lineValue, "\r")
			callbackErr := callback(stream, lineValue)
			recordFirstError(&streamErr, callbackErr)
		}
	}
	for {
		fragment, err := readerWithBuffer.ReadSlice('\n')
		if len(fragment) > 0 {
			consumed += int64(len(fragment))
			if consumed > maxUVStreamBytes && !overflowed {
				overflowed = true
				recordFirstError(&streamErr, errors.New("uv output exceeds stream limit"))
				if overflow != nil {
					overflow()
				}
			}
			if !lineTooLong {
				if len(line)+len(fragment) > maxUVOutputLineBytes {
					lineTooLong = true
					line = nil
					recordFirstError(&streamErr, errors.New("uv output line exceeds size limit"))
					if overflow != nil {
						overflow()
					}
				} else {
					line = append(line, fragment...)
				}
			}
			if fragment[len(fragment)-1] == '\n' {
				if !lineTooLong {
					processLine(line, true)
				}
				line = nil
				lineTooLong = false
			}
		}
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) {
				if !lineTooLong && len(line) > 0 {
					processLine(line, false)
				}
				break
			}
			recordFirstError(&streamErr, err)
			break
		}
	}
	result <- streamResult{output: builder.String(), err: streamErr}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func runnerDetails(result UVResult, options resolvedRunOptions) map[string]any {
	return map[string]any{
		"exitCode":            result.ExitCode,
		"durationMs":          result.Duration.Milliseconds(),
		"capturedStdoutBytes": len(result.Stdout),
		"capturedStderrBytes": len(result.Stderr),
		"pythonVersion":       options.PythonVersion,
		"branch":              options.Branch,
		"commit":              options.Commit,
	}
}

func runnerFailureDetails(result UVResult, options resolvedRunOptions, failureKind string) map[string]any {
	details := runnerDetails(result, options)
	details["failureKind"] = failureKind
	return details
}

func startFailureDetails(options resolvedRunOptions, err error) map[string]any {
	details := map[string]any{
		"failureKind":      "start_failed",
		"operation":        "start",
		"projectDir":       filepath.Clean(options.ProjectDir),
		"projectEnvDir":    filepath.Clean(options.ProjectEnvDir),
		"pythonInstallDir": filepath.Clean(options.PythonInstallDir),
		"cacheDir":         filepath.Clean(options.CacheDir),
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		details["windowsError"] = uint64(errno)
	}
	return details
}

func mergeDetails(left, right map[string]any) map[string]any {
	merged := cloneDetails(left)
	for key, value := range right {
		merged[key] = value
	}
	return merged
}

func cloneEnvironment(environment map[string]string) map[string]string {
	if len(environment) == 0 {
		return map[string]string{}
	}
	cloned := make(map[string]string, len(environment))
	for key, value := range environment {
		cloned[key] = value
	}
	return cloned
}

func runnerCancellationError(stage protocol.Stage, details map[string]any, cause error) error {
	return newError(
		protocol.CodeOperationCancelled,
		stage,
		"操作已取消",
		details,
		cause,
	)
}

func recordFirstError(target *error, cause error) {
	if target != nil && *target == nil && cause != nil {
		*target = cause
	}
}

// EnvironmentForTesting 返回受控环境的稳定键值视图，供假 uv 夹具断言。
func (r *UVRunner) EnvironmentForTesting(options RunOptions) map[string]string {
	values := buildEnvironment(r.resolveOptions(options))
	result := make(map[string]string, len(values))
	for _, value := range values {
		key, raw, found := strings.Cut(value, "=")
		if found {
			result[key] = raw
		}
	}
	return result
}

// CommandEnvironmentDetails 返回不会包含外部输出的调试字段。
func (r *UVRunner) CommandEnvironmentDetails(options RunOptions) map[string]any {
	resolved := r.resolveOptions(options)
	return map[string]any{
		"projectDir":       filepath.Clean(resolved.ProjectDir),
		"pythonInstallDir": filepath.Clean(resolved.PythonInstallDir),
		"projectEnvDir":    filepath.Clean(resolved.ProjectEnvDir),
		"cacheDir":         filepath.Clean(resolved.CacheDir),
		"pythonVersion":    resolved.PythonVersion,
		"branch":           resolved.Branch,
		"commit":           resolved.Commit,
	}
}
