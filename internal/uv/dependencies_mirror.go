package uv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/logging"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// stagingCleanupTimeout 是临时项目目录收口的有界预算。
//
// 清理走脱离业务取消的 context，因此需要自己的超时，否则取消后可能永远等下去。
const stagingCleanupTimeout = 15 * time.Second

// MirrorAttempt 描述依赖同步镜像轮换中的一次尝试。
type MirrorAttempt struct {
	SourceKind string
	Source     string
	SourceTry  int
	GlobalTry  int
	// Fallback 为真表示这次用的是 repo 原锁与 --locked，即 C10 的回退路径。
	Fallback bool
}

// MirrorAttemptFunc 在每次尝试开始前报告当前源；返回错误会中止整轮轮换。
type MirrorAttemptFunc func(ctx context.Context, attempt MirrorAttempt) error

// DependenciesOption 配置 DependenciesService 的可注入依赖。
type DependenciesOption func(*dependenciesOptions) error

type dependenciesOptions struct {
	catalog        *mirror.Catalog
	rotator        sourceRotator
	stagingRemover TreeRemover
	plan           mirror.PlanFunc
	relay          RelayFactory
	intel          packageIntel
}

// WithDependenciesPlanner 注入包索引源尝试顺序的构造函数（增补 2 C16 的实测排序）；默认按目录顺序。
func WithDependenciesPlanner(plan mirror.PlanFunc) DependenciesOption {
	return func(options *dependenciesOptions) error {
		if options == nil || plan == nil {
			return errors.New("dependencies planner is invalid")
		}
		options.plan = plan
		return nil
	}
}

// WithDependenciesCatalog 注入包索引源目录。
func WithDependenciesCatalog(catalog *mirror.Catalog) DependenciesOption {
	return func(options *dependenciesOptions) error {
		if options == nil || catalog == nil {
			return errors.New("dependencies mirror catalog is invalid")
		}
		options.catalog = catalog
		return nil
	}
}

// WithDependenciesRotator 注入镜像轮换器。
func WithDependenciesRotator(rotator sourceRotator) DependenciesOption {
	return func(options *dependenciesOptions) error {
		if options == nil || rotator == nil {
			return errors.New("dependencies mirror rotator is invalid")
		}
		options.rotator = rotator
		return nil
	}
}

// WithDependenciesStagingRemover 注入临时项目目录的受控删除能力。
func WithDependenciesStagingRemover(remover TreeRemover) DependenciesOption {
	return func(options *dependenciesOptions) error {
		if options == nil || remover == nil {
			return errors.New("dependencies staging remover is invalid")
		}
		options.stagingRemover = remover
		return nil
	}
}

// 镜像源使用改写后的锁副本执行 --frozen，官方源使用 repo 原锁执行 --locked。
type syncProject struct {
	root string
	core string
}

// readSyncInputs 只读取一次原锁和声明，中继启动失败后的镜像轮换使用相同的输入。
func (s *DependenciesService) readSyncInputs(request DependenciesRequest) (string, syncProject, error) {
	lock, err := readManagedRegularFile(s.lockfilePath(request.ProjectDir), maxUVLockFileBytes)
	if err != nil {
		return "", syncProject{}, newError(
			protocol.CodeLockfileMissing,
			protocol.StageDependenciesSync,
			"项目锁文件不可读取",
			map[string]any{},
			err,
		)
	}
	projectFile, err := readManagedRegularFile(
		filepath.Join(request.ProjectDir, "pyproject.toml"),
		maxPyProjectFileBytes,
	)
	if err != nil {
		return "", syncProject{}, newError(
			protocol.CodeDependencySyncFailed,
			protocol.StageDependenciesSync,
			"项目声明文件不可读取",
			map[string]any{},
			err,
		)
	}
	project := syncProject{root: string(projectFile)}
	// 候选项目总是显式引用 core。只读取 Runtime 生成的固定成员，禁止按任意成员路径复制文件。
	if request.frozen {
		dir := filepath.Join(request.ProjectDir, "core")
		info, err := os.Lstat(dir)
		if err == nil && (!info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0) {
			err = errors.New("invalid core workspace directory")
		}
		if err == nil {
			var core []byte
			core, err = readManagedRegularFile(filepath.Join(dir, "pyproject.toml"), maxPyProjectFileBytes)
			if err == nil && len(core) == 0 {
				err = errors.New("empty core workspace project")
			}
			project.core = string(core)
		}
		if err != nil {
			return "", syncProject{}, newError(protocol.CodeDependencySyncFailed, protocol.StageDependenciesSync, "候选工作区 core 声明不可读取", map[string]any{}, err)
		}
	}
	return string(lock), project, nil
}

func (s *DependenciesService) syncWithMirrors(
	ctx context.Context,
	request DependenciesRequest,
	lock string,
	projectFile syncProject,
) (DependenciesResult, error) {
	digest := sha256.Sum256([]byte(lock))
	target, err := mirror.NewTarget(mirror.TargetSpec{LockDigest: hex.EncodeToString(digest[:])})
	if err != nil {
		return DependenciesResult{}, fmt.Errorf("build package index mirror target: %w", err)
	}
	plan, err := s.buildPackageIndexPlan(ctx, request.MirrorPolicy)
	if err != nil {
		return DependenciesResult{}, err
	}

	state := mirrorSyncState{}
	history := mirror.PackageHistory{Layout: s.layout, Policy: request.MirrorPolicy}
	plan = history.OrderArtifacts(ctx, plan)
	rotationResult, rotationErr := s.rotator.Run(
		ctx,
		plan,
		target,
		func(attemptCtx context.Context, attempt mirror.Attempt) mirror.AttemptOutcome {
			return s.runMirrorAttempt(attemptCtx, request, attempt, lock, projectFile, &state)
		},
	)
	if rotationErr == nil {
		history.Remember(ctx, rotationResult.Source.Key(), rotationResult.Source.BaseURL())
		return DependenciesResult{
			LockfileChecked: true,
			Synchronized:    true,
			SourceKind:      mirror.KindPackageIndex.String(),
			Source:          rotationResult.Source.Key(),
			AttemptCount:    state.attempts,
			LockRewritten:   !rotationResult.Source.Official(),
			disturbed:       state.disturbed,
		}, nil
	}
	return DependenciesResult{}, s.mapRotationFailure(ctx, plan, state, rotationErr)
}

// buildPackageIndexPlan 生成包索引源的尝试顺序。
//
// 显式 --mirror package-index=<key> 由 BuildPlan 排在最前（C10 的 2026-09-01 修订）。
// 用户显式指定却选不出源时必须失败关闭，不能静默换成别的源；只有 Policy 自身结构
// 不合法（例如零值 Policy）才退回目录默认顺序，与 internal/uv 其他网络路径一致。
func (s *DependenciesService) buildPackageIndexPlan(ctx context.Context, policy mirror.Policy) (mirror.Plan, error) {
	plan, err := s.plan(ctx, policy, mirror.KindPackageIndex)
	if err == nil {
		return plan, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return mirror.Plan{}, err
	}
	if errors.Is(err, mirror.ErrPolicyRejected) {
		return mirror.Plan{}, invalidPackageIndexPolicy(err)
	}
	defaultPolicy, defaultErr := mirror.NewPolicy(mirror.PolicySpec{Preferred: map[mirror.Kind]string{}})
	if defaultErr != nil {
		return mirror.Plan{}, fmt.Errorf("build default package index policy: %w", defaultErr)
	}
	plan, defaultErr = s.plan(ctx, defaultPolicy, mirror.KindPackageIndex)
	if defaultErr != nil {
		return mirror.Plan{}, fmt.Errorf("build package index mirror plan: %w", errors.Join(err, defaultErr))
	}
	return plan, nil
}

func invalidPackageIndexPolicy(err error) error {
	return newError(protocol.CodeInvalidArgument, protocol.StageDependenciesSync, "镜像源选择无效",
		map[string]any{"sourceKind": mirror.KindPackageIndex.String()}, err)
}

// mirrorSyncState 累积轮换过程中的可变事实，只在 Rotator 的串行回调里被写。
type mirrorSyncState struct {
	attempts   int
	disturbed  bool
	lastResult UVResult
	lastErr    error
	notifyErr  error
}

func (s *DependenciesService) runMirrorAttempt(
	ctx context.Context,
	request DependenciesRequest,
	attempt mirror.Attempt,
	lock string,
	projectFile syncProject,
	state *mirrorSyncState,
) mirror.AttemptOutcome {
	fallback := attempt.Source.Official()
	state.attempts++
	if err := notifyMirrorAttempt(ctx, request.Attempt, MirrorAttempt{
		SourceKind: attempt.Source.Kind().String(),
		Source:     attempt.Source.Key(),
		SourceTry:  attempt.SourceTry,
		GlobalTry:  attempt.GlobalTry,
		Fallback:   fallback,
	}); err != nil {
		// 报告失败意味着协议输出已经不可用，继续换源没有意义：
		// TargetFailure 是 Rotator 唯一会立刻结束整轮的失败结局。
		state.notifyErr = err
		return mirror.AttemptOutcome{
			Kind:        mirror.OutcomeTargetFailure,
			FailureKind: mirror.FailureKind("attempt_report"),
			Err:         err,
		}
	}
	if fallback {
		result, runErr := s.runner.Run(
			ctx,
			request.syncArguments(request.ProjectDir, ""),
			s.runOptions(request, protocol.StageDependenciesSync),
		)
		return s.finishAttempt(request, state, result, runErr)
	}
	rewrite, ok := attempt.Source.PackageIndexRewrite()
	if !ok {
		err := errors.New("package index source has no rewrite prefixes")
		state.lastErr = err
		return mirror.AttemptOutcome{
			Kind:        mirror.OutcomeSwitchSource,
			FailureKind: mirror.FailureKind("missing_rewrite"),
			Err:         err,
		}
	}
	result, runErr := s.runStagedSync(ctx, request, rewrite, lock, projectFile)
	return s.finishAttempt(request, state, result, runErr)
}

func (s *DependenciesService) finishAttempt(
	request DependenciesRequest,
	state *mirrorSyncState,
	result UVResult,
	err error,
) mirror.AttemptOutcome {
	state.lastResult = result
	if err == nil && result.ExitCode == 0 {
		state.lastErr = nil
		return mirror.AttemptOutcome{Kind: mirror.OutcomeSucceeded}
	}
	state.lastErr = nonNilRunError(err)
	state.disturbed = state.disturbed || request.disturbed()
	// 每个源只尝试一次：uv sync 是重操作，uv 自身对单个 artifact 已有重试，
	// 同源重试要重建临时目录并重跑整条安装流程，断网时只会把等待时间翻倍。
	return mirror.AttemptOutcome{
		Kind:        mirror.OutcomeSwitchSource,
		FailureKind: mirror.FailureKind("uv_exec"),
		Err:         state.lastErr,
	}
}

// runStagedSync 在受管临时项目目录里用改写后的锁执行一次 --frozen 安装。
//
// 目录在返回前一定被删除：成功、失败与取消都走同一个 defer，取消时使用脱离
// 业务 context 的收口预算，因此不会把临时目录留在盘上。
func (s *DependenciesService) runStagedSync(
	ctx context.Context,
	request DependenciesRequest,
	rewrite mirror.PackageIndexRewrite,
	lock string,
	projectFile syncProject,
) (UVResult, error) {
	return s.runStagedSyncWithEnvironment(ctx, request, rewrite, lock, projectFile, nil)
}

// runStagedSyncWithEnvironment 与 runStagedSync 相同，另把 extraEnvironment 合入本次 uv 调用（中继路径用它注入 UV_HTTP_TIMEOUT）。
func (s *DependenciesService) runStagedSyncWithEnvironment(
	ctx context.Context,
	request DependenciesRequest,
	rewrite mirror.PackageIndexRewrite,
	lock string,
	projectFile syncProject,
	extraEnvironment map[string]string,
) (result UVResult, returnErr error) {
	stagingDir, err := s.layout.DependencySyncDir(request.OperationID)
	if err != nil {
		return UVResult{}, err
	}
	// 先做一次幂等清理：上一个源用完的目录已经删了，但进程崩溃可能留下残留，
	// 而 PrepareManagedDirectory 要求目标不存在。
	if err := s.removeStagingProject(ctx, request.OperationID, stagingDir); err != nil {
		return UVResult{}, err
	}
	defer func() {
		cleanupCtx, cancel := stagingCleanupContext(ctx)
		defer cancel()
		if cleanupErr := s.removeStagingProject(cleanupCtx, request.OperationID, stagingDir); cleanupErr != nil {
			returnErr = errors.Join(returnErr, cleanupErr)
		}
	}()
	rewritten := rewriteLockfile(lock, rewrite)
	if err := writeStagingProject(ctx, s.layout, stagingDir, projectFile, rewritten.Lock); err != nil {
		return UVResult{}, err
	}
	options := s.runOptions(request, protocol.StageDependenciesSync)
	if len(extraEnvironment) > 0 {
		options = cloneRunOptions(options)
		for key, value := range extraEnvironment {
			options.Environment[key] = value
		}
	}
	return s.runner.Run(ctx, request.syncArguments(stagingDir, rewrite.SimpleBase()), options)
}

func (s *DependenciesService) removeStagingProject(
	ctx context.Context,
	operationID string,
	stagingDir string,
) error {
	if s.stagingRemover == nil {
		return errors.New("dependencies staging remover is unavailable")
	}
	result, err := s.stagingRemover.RemoveTree(ctx, filesystem.DeleteRequest{
		Kind:        filesystem.DeleteDependencySync,
		Target:      stagingDir,
		OperationID: operationID,
		Reason:      "remove dependency sync staging project",
	})
	if err != nil {
		return fmt.Errorf("remove dependency sync staging project: %w", err)
	}
	if result.Partial {
		return errors.New("dependency sync staging project removal was partial")
	}
	return nil
}

func (s *DependenciesService) mapRotationFailure(
	ctx context.Context,
	plan mirror.Plan,
	state mirrorSyncState,
	rotationErr error,
) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(rotationErr, context.Canceled) || errors.Is(rotationErr, context.DeadlineExceeded) {
		return rotationErr
	}
	if state.notifyErr != nil {
		return state.notifyErr
	}
	details := map[string]any{
		"sourceKind":   mirror.KindPackageIndex.String(),
		"attemptCount": state.attempts,
		"exitCode":     state.lastResult.ExitCode,
	}
	var rotationError *mirror.RotationError
	if errors.As(rotationErr, &rotationError) && rotationError.Code() == protocol.CodeMirrorExhausted {
		code := protocol.CodeMirrorExhausted
		message := "所有镜像源均不可用"
		cause := rotationErr
		if planHasOfficialSource(plan) {
			// 回退那次也失败了，语义与今天的单次 --locked 失败完全一致。
			code = protocol.CodeDependencySyncFailed
			message = "Python 依赖同步失败"
			cause = errors.Join(state.lastErr, rotationErr)
		}
		failure := newError(
			code,
			protocol.StageDependenciesSync,
			message,
			details,
			cause,
		)
		failure.diagnostics = executionDiagnostics(state.lastResult, state.lastErr, "dependency_sync")
		return failure
	}
	return rotationErr
}

func planHasOfficialSource(plan mirror.Plan) bool {
	for _, source := range plan.Sources() {
		if source.Official() {
			return true
		}
	}
	return false
}

func notifyMirrorAttempt(
	ctx context.Context,
	notify MirrorAttemptFunc,
	attempt MirrorAttempt,
) error {
	if notify == nil {
		return nil
	}
	return notify(ctx, attempt)
}

func (r DependenciesRequest) syncArguments(project, index string) []string {
	args := r.lockArguments(project, index)
	if r.refresh {
		args = append(args, "--refresh")
	}
	for _, name := range r.reinstall {
		// 自带 --refresh-package，经中继时会真的重新下载。
		args = append(args, "--reinstall-package", name)
	}
	if len(r.reinstall) > 0 && !mirror.IsLoopbackBase(index) {
		// 镜像与官方源声明制品长期有效，uv 刷新时仍直接用缓存，只能绕开它。
		args = append(args, "--no-cache")
	}
	return args
}

func (r DependenciesRequest) lockArguments(project, index string) []string {
	if !r.frozen {
		if index != "" {
			return mirrorSyncArguments(project, r.PythonVersion, index)
		}
		return lockedSyncArguments(project, r.PythonVersion)
	}
	args := []string{"sync", "--project", project, "--python", r.PythonVersion, "--frozen", "--no-install-workspace", "--no-python-downloads"}
	args = append(args, "--no-default-groups")
	if index != "" {
		args = append(args, indexArguments(index)...)
	}
	return args
}

// indexArguments 返回改写锁同步时的索引参数，源码包的构建依赖由它解析。
//
// uv 只在命令行给出的索引里查找已缓存的包，所以经中继时默认索引必须与锁内保留的 registry 逐字相同。
// 中继作为附加索引排在默认索引之前，且失败时只回 502，uv 不会越过它去访问官方源。
func indexArguments(index string) []string {
	if mirror.IsLoopbackBase(index) {
		return []string{"--index", index, "--default-index", officialIndexPrefix}
	}
	return []string{"--default-index", index}
}

func mirrorSyncArguments(projectDir, pythonVersion, index string) []string {
	args := []string{
		"sync",
		"--project",
		projectDir,
		"--python",
		pythonVersion,
		"--frozen",
		"--no-default-groups",
		"--no-install-workspace",
	}
	return append(args, indexArguments(index)...)
}

func lockedSyncArguments(projectDir, pythonVersion string) []string {
	return []string{
		"sync",
		"--project",
		projectDir,
		"--python",
		pythonVersion,
		"--locked",
		"--no-default-groups",
		"--no-install-workspace",
	}
}

func stagingCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), stagingCleanupTimeout)
}

// writeStagingProject 在受管临时目录里写入 pyproject.toml 与改写后的锁副本。
//
// --no-install-workspace 仍需解析工作区声明，无须复制成员源码。
func writeStagingProject(
	ctx context.Context,
	layout *config.Layout,
	stagingDir string,
	projectFile syncProject,
	lock string,
) (returnErr error) {
	if err := ensureManagedDirectory(ctx, layout, filepath.Dir(stagingDir)); err != nil {
		return err
	}
	lease, err := filesystem.PrepareManagedDirectory(ctx, layout, stagingDir)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := lease.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, closeErr)
		}
	}()
	if projectFile.core != "" {
		coreDir := filepath.Join(stagingDir, "core")
		if err := os.Mkdir(coreDir, 0700); err != nil {
			return err
		}
		if err := writeStagingFile(coreDir, "pyproject.toml", projectFile.core); err != nil {
			return err
		}
	}
	if err := writeStagingFile(stagingDir, "pyproject.toml", projectFile.root); err != nil {
		return err
	}
	return writeStagingFile(stagingDir, "uv.lock", lock)
}

func writeStagingFile(stagingDir, name, contents string) (returnErr error) {
	info, err := os.Lstat(stagingDir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("dependency sync staging project is not a regular directory")
	}
	file, err := os.OpenFile(
		filepath.Join(stagingDir, name),
		os.O_WRONLY|os.O_CREATE|os.O_EXCL,
		0o600,
	)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, closeErr)
		}
	}()
	_, err = io.WriteString(file, contents)
	return err
}

// filesystemDependencyRemover 用受控删除移除依赖服务管理的目录（同步用的临时项目目录、
// 重建时的受管 venv），审计写入 command 对应的操作日志。
type filesystemDependencyRemover struct {
	layout  *config.Layout
	command string
}

func (r filesystemDependencyRemover) RemoveTree(
	ctx context.Context,
	request filesystem.DeleteRequest,
) (filesystem.DeleteResult, error) {
	if r.layout == nil || r.command == "" {
		return filesystem.DeleteResult{}, errors.New("dependency remover is invalid")
	}
	logger, err := logging.New(ctx, r.layout, io.Discard, r.command, request.OperationID)
	if err != nil {
		return filesystem.DeleteResult{}, err
	}
	operator, err := filesystem.New(ctx, r.layout, deletionLogger{logger: logger})
	if err != nil {
		return filesystem.DeleteResult{}, errors.Join(err, logger.Close())
	}
	result, removeErr := operator.RemoveTree(ctx, request)
	return result, errors.Join(removeErr, logger.Close())
}
