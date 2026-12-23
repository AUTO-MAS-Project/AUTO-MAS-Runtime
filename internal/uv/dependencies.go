package uv

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

const maxUVLockFileBytes = 16 << 20

// DependenciesRequest 描述一次主项目依赖操作的固定工作区和 Python 身份。
type DependenciesRequest struct {
	// 由受管源码或原生锁校验过的启动项目不重算锁，回退官方源和离线时也必须冻结。
	frozen bool
	// 缓存疑似写坏时置位，让 uv 重新下载并替换缓存条目。
	refresh       bool
	ProjectDir    string
	ProjectEnvDir string
	PythonVersion string
	OperationID   string
	Branch        string
	Commit        string
	MirrorPolicy  mirror.Policy
	Line          LineFunc
	// Attempt 在镜像轮换的每次尝试开始前报告当前源，可为 nil。
	Attempt MirrorAttemptFunc
	// Progress 接收经中继下载时的聚合字节进度（增补 2 C18），可为 nil。
	Progress func(relay.Progress) error
	// RelayLog 接收中继的诊断（换源、哈希不符、剔除、收口失败），可为 nil；level 为 info / warning / error。
	RelayLog func(level, message string, fields map[string]any)
}

// DependenciesResult 保存锁文件检查或同步后的稳定结果。
type DependenciesResult struct {
	LockfileChecked bool
	Synchronized    bool
	Rebuilt         bool
	// SourceKind 恒为 package-index，同步执行过才有值。
	SourceKind string
	// Source 是实际完成同步的源 key；回退原锁时为官方源 key，离线时为空。
	Source string
	// AttemptCount 是尝试过的源数，含回退那次；经中继时恒为 1，与是否跳过缓存重装无关。
	AttemptCount int
	// LockRewritten 报告成功那次是否用了改写后的锁副本。
	LockRewritten bool
	// Relay 是经中继同步时的下载摘要；没有走中继时为 nil。
	Relay *relay.Summary
}

// DependenciesService 负责锁文件契约、项目模式同步和 managed venv 重建。
type DependenciesService struct {
	layout         *config.Layout
	runner         Runner
	remover        TreeRemover
	catalog        *mirror.Catalog
	rotator        sourceRotator
	stagingRemover TreeRemover
	// plan 给出包索引源的尝试顺序；默认目录顺序，增补 2 C16 起可注入实测排序。
	plan mirror.PlanFunc
	// relay 非 nil 时在线同步先经回环中继（增补 2 C17）；中继起不来退回逐源轮换。
	relay RelayFactory
	// intel 为测速器，登记包索引探针目标并提供 Accept-Ranges 能力；可为 nil。
	intel              sourceIntel
	validateVenvPython func(context.Context, string) error
}

// NewDependenciesService 创建主项目依赖服务。
func NewDependenciesService(
	layout *config.Layout,
	runner Runner,
	remover TreeRemover,
	options ...DependenciesOption,
) (*DependenciesService, error) {
	if layout == nil || runner == nil || remover == nil {
		return nil, errors.New("dependencies service dependencies are incomplete")
	}
	configured := dependenciesOptions{
		stagingRemover: filesystemDependencyRemover{layout: layout, command: "dependencies-sync"},
	}
	for index, option := range options {
		if option == nil {
			return nil, fmt.Errorf("dependencies option at index %d is nil", index)
		}
		if err := option(&configured); err != nil {
			return nil, err
		}
	}
	if configured.catalog == nil {
		catalog, err := mirror.DefaultCatalog()
		if err != nil {
			return nil, fmt.Errorf("build dependencies mirror catalog: %w", err)
		}
		configured.catalog = catalog
	}
	if configured.rotator == nil {
		// 每个源只尝试一次，见 runStagedSync 的说明。
		rotator, err := mirror.NewRotator(mirror.WithMaxSourceAttempts(1))
		if err != nil {
			return nil, fmt.Errorf("build dependencies mirror rotator: %w", err)
		}
		configured.rotator = rotator
	}
	if configured.plan == nil {
		configured.plan = mirror.CatalogPlanFunc(configured.catalog)
	}
	return &DependenciesService{
		layout:         layout,
		runner:         runner,
		remover:        remover,
		catalog:        configured.catalog,
		rotator:        configured.rotator,
		stagingRemover: configured.stagingRemover,
		plan:           configured.plan,
		relay:          configured.relay,
		intel:          configured.intel,
	}, nil
}

// Check 只读检查 uv.lock 与现有主项目环境是否保持同步。
func (s *DependenciesService) Check(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	if err := s.validateRequest(ctx, &request); err != nil {
		return DependenciesResult{}, err
	}
	// sync --check 只校验包记录，基础解释器消失时仍可能退出 0。
	// 显式执行 venv 内解释器，禁止项目发现与下载，避免 uv 隐式重建环境。
	pythonExecutable := config.PythonExecutableInVenv(request.ProjectEnvDir)
	if err := s.checkLockfile(ctx, request, pythonExecutable); err != nil {
		return DependenciesResult{}, err
	}
	interpreterResult, err := s.runner.Run(ctx, []string{
		"run", "--no-project", "--no-python-downloads", "--python", pythonExecutable,
		pythonExecutable, "-I", "-S", "-c",
		"import sys; sys.exit('.'.join(map(str, sys.version_info[:3])) != sys.argv[1])",
		request.PythonVersion,
	}, withOfflineUV(s.runOptions(request, protocol.StageDependenciesCheck)))
	if err != nil || interpreterResult.ExitCode != 0 {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return DependenciesResult{}, err
		}
		return DependenciesResult{}, dependencyCheckError(interpreterResult, err)
	}
	result, err := s.runner.Run(ctx, []string{
		"sync",
		"--project",
		request.ProjectDir,
		"--python",
		request.PythonVersion,
		"--check",
		"--locked",
		"--no-default-groups",
		"--no-install-workspace",
	}, withOfflineUV(s.runOptions(request, protocol.StageDependenciesCheck)))
	if err != nil || result.ExitCode != 0 {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return DependenciesResult{}, err
		}
		return DependenciesResult{}, dependencyCheckError(result, err)
	}
	return DependenciesResult{LockfileChecked: true, Synchronized: true}, nil
}

// Sync 在只读锁文件检查通过后执行锁定依赖同步。
//
// 在线时按 C10 走包索引镜像轮换：每个镜像用改写后的锁副本安装，全部失败后
// 回退到 repo 原锁。离线时完全不改写，沿用原锁并只注入 UV_OFFLINE=1。
func (s *DependenciesService) Sync(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	if err := s.validateRequest(ctx, &request); err != nil {
		return DependenciesResult{}, err
	}
	if request.frozen {
		return s.syncLocked(ctx, request)
	}
	if err := s.checkLockfile(ctx, request, ""); err != nil {
		return DependenciesResult{}, err
	}
	result, err := s.syncLocked(ctx, request)
	if err != nil {
		return DependenciesResult{}, err
	}
	// uv 退出 0 后仍需确认实际解释器，以免把混装或缺失的环境标记为就绪。
	executable := config.PythonExecutableInVenv(request.ProjectEnvDir)
	if err := s.checkVenvInterpreter(ctx, executable, protocol.StageDependenciesSync, false); err != nil {
		return DependenciesResult{}, err
	}
	return result, nil
}

func (s *DependenciesService) syncLocked(ctx context.Context, request DependenciesRequest) (DependenciesResult, error) {
	if request.MirrorPolicy.Offline() {
		return s.syncOffline(ctx, request)
	}
	lock, projectFile, err := s.readSyncInputs(request)
	if err != nil {
		return DependenciesResult{}, err
	}
	if result, handled, err := s.syncWithRelay(ctx, request, lock, projectFile); handled {
		return result, err
	}
	return s.syncWithMirrors(ctx, request, lock, projectFile)
}

func (s *DependenciesService) syncOffline(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	empty := environmentEmpty(request)
	result, err := s.runner.Run(
		ctx,
		request.syncArguments(request.ProjectDir, ""),
		withOfflineUV(s.runOptions(request, protocol.StageDependenciesSync)),
	)
	if err != nil || result.ExitCode != 0 {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return DependenciesResult{}, err
		}
		// 缓存里的元数据写坏时 uv 装到一半才报错；留着半个环境，联网后的同步会沿用它而一直失败。
		if empty && !environmentEmpty(request) {
			if err := s.removeEnvironment(ctx, request, "remove partial offline environment"); err != nil {
				return DependenciesResult{}, err
			}
		}
		return DependenciesResult{}, newError(
			protocol.CodeNetworkUnavailable,
			protocol.StageDependenciesSync,
			"离线缓存不足，操作需要网络",
			mergeDetails(uvFailureDetails(result, "offline_cache_miss"), map[string]any{
				"sourceKind":   mirror.KindPackageIndex.String(),
				"attemptCount": 1,
			}),
			nonNilRunError(err),
		)
	}
	if empty {
		if damaged := damagedFiles(ctx, request); len(damaged) > 0 {
			logDamagedFiles(request, "offline environment differs from RECORD, removing it", damaged)
			// 离线换不回正确内容。先删再报错：留着坏环境，下次同步会当成现有环境沿用而不再核对。
			if err := s.removeEnvironment(ctx, request, "remove damaged offline environment"); err != nil {
				return DependenciesResult{}, err
			}
			return DependenciesResult{}, newError(
				protocol.CodeNetworkUnavailable,
				protocol.StageDependenciesSync,
				"离线缓存已损坏，需要联网重新下载依赖",
				map[string]any{
					"failureKind":  "offline_cache_damaged",
					"sourceKind":   mirror.KindPackageIndex.String(),
					"attemptCount": 1,
					"damagedCount": len(damaged),
				},
				errors.New("offline environment differs from RECORD"),
			)
		}
	}
	return DependenciesResult{
		LockfileChecked: true,
		Synchronized:    true,
		SourceKind:      mirror.KindPackageIndex.String(),
		AttemptCount:    1,
	}, nil
}

func (s *DependenciesService) checkLockfile(ctx context.Context, request DependenciesRequest, checkInterpreter string) error {
	if err := requireRegularLockfile(s.lockfilePath(request.ProjectDir)); err != nil {
		return err
	}
	payload, err := filesystem.ReadManagedFile(ctx, s.layout, s.lockfilePath(request.ProjectDir), maxUVLockFileBytes+1)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return newError(protocol.CodeLockfileCheckFailed, protocol.StageDependenciesCheck,
			"项目锁文件读取失败，请查看操作日志", map[string]any{"failureKind": "lockfile_read"}, err)
	}
	var lock map[string]any
	if len(payload) > maxUVLockFileBytes {
		return newError(protocol.CodeLockfileInvalid, protocol.StageDependenciesCheck, "项目锁文件超出支持大小", map[string]any{"failureKind": "lockfile_too_large"}, nil)
	}
	if _, err := toml.Decode(string(payload), &lock); err != nil {
		return newError(protocol.CodeLockfileInvalid, protocol.StageDependenciesCheck, "项目锁文件格式损坏", map[string]any{"failureKind": "lockfile_syntax"}, err)
	}
	// 同步可建立缺失的解释器。已有解释器须在 uv 发现项目环境前完成校验。
	allowMissing := checkInterpreter == ""
	if allowMissing {
		checkInterpreter = config.PythonExecutableInVenv(request.ProjectEnvDir)
	}
	if err := s.checkVenvInterpreter(ctx, checkInterpreter, protocol.StageDependenciesCheck, allowMissing); err != nil {
		return err
	}
	args := []string{
		"lock",
		"--project",
		request.ProjectDir,
		"--check",
	}
	options := s.runOptions(request, protocol.StageDependenciesCheck)
	if request.MirrorPolicy.Offline() {
		options = withOfflineUV(options)
	}
	result, err := s.runner.Run(ctx, args, options)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if result.ExitCode > 0 {
			return newError(
				protocol.CodeLockfileCheckFailed,
				protocol.StageDependenciesCheck,
				"项目锁文件检查失败，请查看操作日志",
				uvFailureDetails(result, "lock_check_nonzero"),
				err,
			)
		}
		return err
	}
	if result.ExitCode != 0 {
		return newError(
			protocol.CodeLockfileCheckFailed,
			protocol.StageDependenciesCheck,
			"项目锁文件检查失败，请查看操作日志",
			uvFailureDetails(result, "lock_check_nonzero"),
			nil,
		)
	}
	return nil
}

func (s *DependenciesService) checkVenvInterpreter(ctx context.Context, executable string, stage protocol.Stage, allowMissing bool) error {
	if s.validateVenvPython == nil {
		return nil
	}
	err := s.validateVenvPython(ctx, executable)
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if allowMissing && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return newError(protocol.CodeDependencySyncFailed, stage,
		"主项目虚拟环境的解释器不可用", map[string]any{"failureKind": "venv_interpreter_unavailable"}, err)
}

// Rebuild 通过 T2.5 删除能力重建 managed venv，不触碰源码、锁文件和用户数据。
func (s *DependenciesService) Rebuild(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	if err := s.validateRequest(ctx, &request); err != nil {
		return DependenciesResult{}, err
	}
	result, err := s.remover.RemoveTree(ctx, filesystem.DeleteRequest{
		Kind:        filesystem.DeleteManagedVenv,
		Target:      request.ProjectEnvDir,
		OperationID: request.OperationID,
		Reason:      "rebuild managed environment",
	})
	if err != nil {
		return DependenciesResult{}, rebuildFailure(result, err)
	}
	return DependenciesResult{Rebuilt: result.Removed}, nil
}

// removeEnvironment 删除本次同步的目标环境：现役 venv 或当前操作的候选 venv。
func (s *DependenciesService) removeEnvironment(ctx context.Context, request DependenciesRequest, reason string) error {
	kind := filesystem.DeleteManagedVenv
	if !sameManagedPath(request.ProjectEnvDir, s.layout.VenvDir()) {
		kind = filesystem.DeleteCandidateVenv
	}
	result, err := s.remover.RemoveTree(ctx, filesystem.DeleteRequest{
		Kind: kind, Target: request.ProjectEnvDir, OperationID: request.OperationID, Reason: reason,
	})
	if err == nil && result.Partial {
		err = errors.New("environment removal was partial")
	}
	if err != nil {
		return rebuildFailure(result, err)
	}
	return nil
}

func (s *DependenciesService) validateRequest(
	ctx context.Context,
	request *DependenciesRequest,
) error {
	if ctx == nil || s == nil || s.layout == nil || s.runner == nil || s.remover == nil || request == nil {
		return errors.New("dependencies request is invalid")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if request.ProjectDir == "" {
		request.ProjectDir = s.layout.RepoDir()
	}
	if request.ProjectEnvDir == "" {
		request.ProjectEnvDir = s.layout.VenvDir()
	}
	if request.PythonVersion == "" {
		return newError(
			protocol.CodePythonVersionMismatch,
			protocol.StageDependenciesCheck,
			"缺少受管 Python 版本",
			map[string]any{},
			errors.New("python version is required for dependency operation"),
		)
	}
	for name, value := range map[string]string{
		"project directory":   request.ProjectDir,
		"project environment": request.ProjectEnvDir,
		"operation id":        request.OperationID,
		"python version":      request.PythonVersion,
	} {
		if value == "" || containsNUL(value) {
			return fmt.Errorf("%s is invalid", name)
		}
	}
	// 显式 --mirror package-index=<键> 不再是参数错误：改写不是覆盖索引，
	// --locked 校验仍对原锁做，因此显式指定只是把该源排在尝试顺序最前
	// （见增补 1 C10 的 2026-09-01 修订）。不存在的 key 仍由 BuildPlan 拒绝。
	return nil
}

func (s *DependenciesService) lockfilePath(projectDir string) string {
	if projectDir == s.layout.RepoDir() {
		return s.layout.UVLockFile()
	}
	return filepath.Join(projectDir, "uv.lock")
}

func (s *DependenciesService) runOptions(
	request DependenciesRequest,
	stage protocol.Stage,
) RunOptions {
	return RunOptions{
		Stage:            stage,
		ProjectDir:       request.ProjectDir,
		ProjectEnvDir:    request.ProjectEnvDir,
		PythonInstallDir: s.layout.PythonDir(),
		CacheDir:         s.layout.UVCacheDir(),
		PythonVersion:    request.PythonVersion,
		Branch:           request.Branch,
		Commit:           request.Commit,
		Line:             request.Line,
	}
}

func requireRegularLockfile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newError(
			protocol.CodeLockfileMissing,
			protocol.StageDependenciesCheck,
			"缺少项目锁文件",
			map[string]any{},
			err,
		)
	}
	if err != nil {
		return newError(
			protocol.CodeLockfileMissing,
			protocol.StageDependenciesCheck,
			"项目锁文件不可读取",
			map[string]any{},
			err,
		)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return newError(
			protocol.CodeLockfileMissing,
			protocol.StageDependenciesCheck,
			"项目锁文件不是普通文件",
			map[string]any{},
			errors.New("uv.lock is not a regular file"),
		)
	}
	if info.Size() > maxUVLockFileBytes {
		return newError(
			protocol.CodeLockfileMissing,
			protocol.StageDependenciesCheck,
			"项目锁文件过大",
			map[string]any{"maxBytes": maxUVLockFileBytes},
			errors.New("uv.lock is too large"),
		)
	}
	return nil
}

func dependencySyncError(result UVResult, cause error) error {
	if cause == nil {
		cause = errors.New("uv sync exited with a non-zero status")
	}
	failure := newError(
		protocol.CodeDependencySyncFailed,
		protocol.StageDependenciesSync,
		"Python 依赖同步失败",
		uvFailureDetails(result, "dependency_sync_nonzero"),
		cause,
	)
	failure.diagnostics = executionDiagnostics(result, cause, "dependency_sync")
	return failure
}

func dependencyCheckError(result UVResult, cause error) error {
	if cause == nil {
		cause = errors.New("uv sync check exited with a non-zero status")
	}
	failure := newError(
		protocol.CodeDependencySyncFailed,
		protocol.StageDependenciesCheck,
		"主项目依赖环境未同步",
		uvFailureDetails(result, "dependency_check_nonzero"),
		cause,
	)
	failure.diagnostics = executionDiagnostics(result, cause, "dependency_check")
	return failure
}

func containsNUL(value string) bool {
	for _, character := range value {
		if character == '\x00' {
			return true
		}
	}
	return false
}

// rebuildFailure 构造 venv 重建失败，保留删除层给出的真实原因。
//
// 删除失败的常见原因是「树里有 reparse point」和「文件被占用」，它们在 filesystem 层
// 各自带着专属错误码与出事的路径；此前这里一律压成 ENVIRONMENT_REBUILD_FAILED 且只带
// removed/partial，用户界面与 Runtime 日志都看不出是哪个文件挡住了，只能反复重试。
// 现在底层错误码能透出就透出，并把操作与路径一并放进 details。
func rebuildFailure(result filesystem.DeleteResult, cause error) error {
	details := map[string]any{"removed": result.Removed, "partial": result.Partial}
	code := protocol.CodeEnvironmentRebuildFailed
	var coded interface{ Code() protocol.Code }
	if errors.As(cause, &coded) {
		if underlying := coded.Code(); underlying != "" {
			code = underlying
		}
	}
	var pathErr *filesystem.Error
	var fileErr *filesystem.FileError
	switch {
	case errors.As(cause, &pathErr):
		details["operation"] = pathErr.Operation
		details["path"] = pathErr.Path
	case errors.As(cause, &fileErr):
		details["operation"] = fileErr.Operation
		details["path"] = fileErr.Path
	}
	return newError(
		code,
		protocol.StageDependenciesRebuild,
		"主项目环境重建失败",
		details,
		cause,
	)
}
