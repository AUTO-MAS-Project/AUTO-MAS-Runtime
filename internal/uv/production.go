package uv

import (
	"context"
	"errors"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

// ProductionEnvironment 把固定 uv 与共享 UVRunner 绑定到 Python/依赖服务。
// 构造本身不访问网络；Ensure/Check/Repair 才执行各自声明的副作用。
type ProductionEnvironment struct {
	layout    *config.Layout
	bootstrap *Bootstrapper
	// plan 给出全部网络源的尝试顺序；nil 表示各服务各自按目录顺序。
	plan mirror.PlanFunc
	// intel 为测速器（登记探针目标、读取实测结果）；nil 表示不登记。
	intel sourceIntel
	// relay 为回环中继工厂；生产默认启用，nil 表示不经中继（测试用）。
	relay RelayFactory
}

// ProductionOption 配置 ProductionEnvironment 的可注入依赖。
type ProductionOption func(*productionOptions) error

type productionOptions struct {
	plan     mirror.PlanFunc
	intel    sourceIntel
	relay    RelayFactory
	relaySet bool
}

// WithProductionRanker 注入测速器：既提供实测顺序，也接收 python / package-index 的探针目标登记。
func WithProductionRanker(ranker *mirror.Ranker) ProductionOption {
	return func(options *productionOptions) error {
		if options == nil || ranker == nil {
			return errors.New("production ranker is invalid")
		}
		options.plan = ranker.PlanFunc()
		options.intel = ranker
		return nil
	}
}

// WithProductionRelay 替换回环中继工厂；传 nil 表示关闭中继、退回逐源轮换（测试与诊断用）。
func WithProductionRelay(factory RelayFactory) ProductionOption {
	return func(options *productionOptions) error {
		if options == nil {
			return errors.New("production options are invalid")
		}
		options.relay = factory
		options.relaySet = true
		return nil
	}
}

// WithProductionPlanner 注入 uv / Python / 包索引三类源共用的尝试顺序构造函数（增补 2 C16 的实测排序）。
func WithProductionPlanner(plan mirror.PlanFunc) ProductionOption {
	return func(options *productionOptions) error {
		if options == nil || plan == nil {
			return errors.New("production planner is invalid")
		}
		options.plan = plan
		return nil
	}
}

// NewProductionEnvironment 创建 Windows 首版使用的受管环境适配器。
func NewProductionEnvironment(layout *config.Layout, options ...ProductionOption) (*ProductionEnvironment, error) {
	if layout == nil {
		return nil, errors.New("production environment layout is invalid")
	}
	var configured productionOptions
	for _, option := range options {
		if option == nil {
			return nil, errors.New("production option must not be nil")
		}
		if err := option(&configured); err != nil {
			return nil, err
		}
	}
	if !configured.relaySet {
		configured.relay = ProductionRelayFactory()
	}
	bootstrapOptions := make([]BootstrapOption, 0, 1)
	if configured.plan != nil {
		bootstrapOptions = append(bootstrapOptions, WithBootstrapPlanner(configured.plan))
	}
	bootstrap, err := NewBootstrapper(layout, bootstrapOptions...)
	if err != nil {
		return nil, err
	}
	return &ProductionEnvironment{
		layout:    layout,
		bootstrap: bootstrap,
		plan:      configured.plan,
		intel:     configured.intel,
		relay:     configured.relay,
	}, nil
}

// Ensure 按固定顺序准备 uv、Python 和锁定依赖。
func (s *ProductionEnvironment) Ensure(
	ctx context.Context,
	request EnvironmentRequest,
) (EnvironmentResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return EnvironmentResult{}, errors.New("production environment is invalid")
	}
	uvExecutable, err := s.bootstrap.EnsureWithLine(ctx, request.OperationID, request.BootstrapPolicy, request.Line)
	if err != nil {
		return EnvironmentResult{}, err
	}
	service, err := s.services(uvExecutable, request)
	if err != nil {
		return EnvironmentResult{}, err
	}
	return service.Ensure(ctx, request)
}

// EnsureUV 准备固定版本 uv，并返回已验证的可执行文件路径。
func (s *ProductionEnvironment) EnsureUV(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
) (string, error) {
	return s.ensureUV(ctx, operationID, policy, nil, nil)
}

// EnsureUVWithLine 准备固定版本 uv，并转发版本检查输出。
func (s *ProductionEnvironment) EnsureUVWithLine(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
	line LineFunc,
) (string, error) {
	return s.ensureUV(ctx, operationID, policy, line, nil)
}

// EnsureUVWithProgress 准备固定版本 uv，并转发版本检查输出与真实下载字节进度。
func (s *ProductionEnvironment) EnsureUVWithProgress(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
	line LineFunc,
	progress mirror.ProgressFunc,
) (string, error) {
	return s.ensureUV(ctx, operationID, policy, line, progress)
}

func (s *ProductionEnvironment) ensureUV(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
	line LineFunc,
	progress mirror.ProgressFunc,
) (string, error) {
	if s == nil || s.bootstrap == nil {
		return "", errors.New("production environment is invalid")
	}
	return s.bootstrap.EnsureWithProgress(ctx, operationID, policy, line, progress)
}

// RepairUV 删除固定版本 uv 受管事实并重新下载校验。
func (s *ProductionEnvironment) RepairUV(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
) (string, error) {
	return s.repairUV(ctx, operationID, policy, nil, nil)
}

// RepairUVWithLine 删除固定版本 uv 受管事实并重新下载校验，同时转发输出。
func (s *ProductionEnvironment) RepairUVWithLine(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
	line LineFunc,
) (string, error) {
	return s.repairUV(ctx, operationID, policy, line, nil)
}

// RepairUVWithProgress 删除固定版本 uv 受管事实并重新下载校验，同时转发输出与真实下载字节进度。
func (s *ProductionEnvironment) RepairUVWithProgress(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
	line LineFunc,
	progress mirror.ProgressFunc,
) (string, error) {
	return s.repairUV(ctx, operationID, policy, line, progress)
}

func (s *ProductionEnvironment) repairUV(
	ctx context.Context,
	operationID string,
	policy mirror.Policy,
	line LineFunc,
	progress mirror.ProgressFunc,
) (string, error) {
	if s == nil || s.bootstrap == nil {
		return "", errors.New("production environment is invalid")
	}
	return s.bootstrap.RepairWithProgress(ctx, operationID, policy, line, progress)
}

// CheckUV 只检查固定版本 uv，不触碰网络或创建目录。
func (s *ProductionEnvironment) CheckUV(ctx context.Context) (bool, error) {
	return s.checkUV(ctx, nil)
}

// CheckUVWithLine 只检查固定版本 uv，并转发版本检查输出。
func (s *ProductionEnvironment) CheckUVWithLine(ctx context.Context, line LineFunc) (bool, error) {
	return s.checkUV(ctx, line)
}

func (s *ProductionEnvironment) checkUV(ctx context.Context, line LineFunc) (bool, error) {
	if s == nil || s.bootstrap == nil {
		return false, errors.New("production environment is invalid")
	}
	return s.bootstrap.CheckWithLine(ctx, line)
}

// ReadPythonSpec 只读取并校验项目声明的精确 Python 契约。
func (s *ProductionEnvironment) ReadPythonSpec(ctx context.Context, projectDir string) (PythonSpec, error) {
	if s == nil || s.layout == nil {
		return PythonSpec{}, errors.New("production environment is invalid")
	}
	return ReadPythonSpec(ctx, s.layout, projectDir)
}

// PreparePython 准备项目声明的精确受管 Python。
func (s *ProductionEnvironment) PreparePython(
	ctx context.Context,
	request PythonRequest,
) (PythonResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return PythonResult{}, errors.New("production environment is invalid")
	}
	service, err := s.servicesForPython(request)
	if err != nil {
		return PythonResult{}, err
	}
	return service.PreparePython(ctx, request)
}

// CheckPython 只读取项目 Python 契约和已安装事实。
func (s *ProductionEnvironment) CheckPython(
	ctx context.Context,
	request PythonRequest,
) (PythonCheckResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return PythonCheckResult{}, errors.New("production environment is invalid")
	}
	service, err := s.servicesForPython(request)
	if err != nil {
		return PythonCheckResult{}, err
	}
	return service.CheckPython(ctx, request)
}

// SyncDependencies 执行锁定依赖同步。
func (s *ProductionEnvironment) SyncDependencies(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return DependenciesResult{}, errors.New("production environment is invalid")
	}
	service, err := s.servicesForDependencies(request)
	if err != nil {
		return DependenciesResult{}, err
	}
	return service.SyncDependencies(ctx, request)
}

// CheckDependencies 只读检查锁文件与现有主项目环境是否同步。
func (s *ProductionEnvironment) CheckDependencies(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return DependenciesResult{}, errors.New("production environment is invalid")
	}
	service, err := s.servicesForDependencies(request)
	if err != nil {
		return DependenciesResult{}, err
	}
	return service.CheckDependencies(ctx, request)
}

// RebuildDependencies 只删除受管 venv。
func (s *ProductionEnvironment) RebuildDependencies(
	ctx context.Context,
	request DependenciesRequest,
) (DependenciesResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return DependenciesResult{}, errors.New("production environment is invalid")
	}
	service, err := s.servicesForDependencies(request)
	if err != nil {
		return DependenciesResult{}, err
	}
	return service.RebuildDependencies(ctx, request)
}

// SolveCandidate 执行按源隔离的受管 uv 联合求解并产出原样原生锁与尝试证据。
func (s *ProductionEnvironment) SolveCandidate(
	ctx context.Context,
	request CandidateSolveRequest,
) (CandidateSolveResult, error) {
	service, err := s.candidateService()
	if err != nil {
		return CandidateSolveResult{}, err
	}
	return service.Solve(ctx, request)
}

// PrepareCandidate 按原样原生锁准备独立候选 venv 并完成全量完整性核验。
func (s *ProductionEnvironment) PrepareCandidate(
	ctx context.Context,
	request CandidatePrepareRequest,
) (CandidatePrepareResult, error) {
	service, err := s.candidateService()
	if err != nil {
		return CandidatePrepareResult{}, err
	}
	return service.Prepare(ctx, request)
}

// VerifyCandidate 对独立候选执行只读全量重验。
func (s *ProductionEnvironment) VerifyCandidate(
	ctx context.Context,
	request CandidateVerifyRequest,
) (CandidateVerifyResult, error) {
	service, err := s.candidateService()
	if err != nil {
		return CandidateVerifyResult{}, err
	}
	return service.Verify(ctx, request)
}

func (s *ProductionEnvironment) candidateService() (*CandidateService, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return nil, errors.New("production environment is invalid")
	}
	runner, err := NewRunner(RunnerConfig{
		Executable:       s.uvExecutable(),
		ProjectDir:       s.layout.RepoDir(),
		PythonInstallDir: s.layout.PythonDir(),
		ProjectEnvDir:    s.layout.VenvDir(),
		CacheDir:         s.layout.UVCacheDir(),
	})
	if err != nil {
		return nil, err
	}
	// 求解只逐源访问索引。共享测速器可能保留上轮制品目标，留给 syncFrozen 使用。
	metadataPlan := s.plan
	if s.intel != nil {
		metadataPlan = nil
	}
	candidate, err := NewCandidateService(
		s.layout,
		runner,
		filesystemDependencyRemover{layout: s.layout, command: "candidate"},
		metadataPlan,
	)
	if err != nil {
		return nil, err
	}
	candidate.preparePython = s.PreparePython
	candidate.syncFrozen = s.SyncDependencies
	return candidate, nil
}

// Check 只读取固定 uv、Python 契约和锁文件状态。
func (s *ProductionEnvironment) Check(
	ctx context.Context,
	request EnvironmentRequest,
) (EnvironmentResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return EnvironmentResult{}, errors.New("production environment is invalid")
	}
	ready, err := s.bootstrap.CheckWithLine(ctx, request.Line)
	if err != nil {
		return EnvironmentResult{}, err
	}
	if !ready {
		return EnvironmentResult{UVReady: false}, nil
	}
	uvExecutable, err := s.layout.UVExecutable(FixedVersion)
	if err != nil {
		return EnvironmentResult{}, err
	}
	service, err := s.services(uvExecutable, request)
	if err != nil {
		return EnvironmentResult{}, err
	}
	return service.Check(ctx, request)
}

// Repair 重新取得 uv、准备受管 Python 并重建 managed venv。
func (s *ProductionEnvironment) Repair(
	ctx context.Context,
	request EnvironmentRequest,
) (EnvironmentResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return EnvironmentResult{}, errors.New("production environment is invalid")
	}
	uvExecutable, err := s.bootstrap.RepairWithLine(ctx, request.OperationID, request.BootstrapPolicy, request.Line)
	if err != nil {
		return EnvironmentResult{}, err
	}
	service, err := s.services(uvExecutable, request)
	if err != nil {
		return EnvironmentResult{}, err
	}
	return service.Repair(ctx, request)
}

// RepairEnvironment 重新取得 uv 并准备受管 Python，但保留现有项目 venv。
func (s *ProductionEnvironment) RepairEnvironment(
	ctx context.Context,
	request EnvironmentRequest,
) (EnvironmentResult, error) {
	if s == nil || s.layout == nil || s.bootstrap == nil {
		return EnvironmentResult{}, errors.New("production environment is invalid")
	}
	uvExecutable, err := s.bootstrap.RepairWithLine(ctx, request.OperationID, request.BootstrapPolicy, request.Line)
	if err != nil {
		return EnvironmentResult{}, err
	}
	service, err := s.services(uvExecutable, request)
	if err != nil {
		return EnvironmentResult{}, err
	}
	return service.RepairEnvironment(ctx, request)
}

func (s *ProductionEnvironment) services(
	uvExecutable string,
	request EnvironmentRequest,
) (*EnvironmentService, error) {
	if s == nil || s.layout == nil {
		return nil, errors.New("production environment is invalid")
	}
	projectDir := request.ProjectDir
	if projectDir == "" {
		projectDir = s.layout.RepoDir()
	}
	projectEnvDir := request.ProjectEnvDir
	if projectEnvDir == "" {
		projectEnvDir = s.layout.VenvDir()
	}
	pythonInstallDir := request.PythonInstallDir
	if pythonInstallDir == "" {
		pythonInstallDir = s.layout.PythonDir()
	}
	cacheDir := request.CacheDir
	if cacheDir == "" {
		cacheDir = s.layout.UVCacheDir()
	}
	runner, err := NewRunner(RunnerConfig{
		Executable:       uvExecutable,
		ProjectDir:       projectDir,
		PythonInstallDir: pythonInstallDir,
		ProjectEnvDir:    projectEnvDir,
		CacheDir:         cacheDir,
	})
	if err != nil {
		return nil, err
	}
	pythonOptions := make([]PythonOption, 0, 3)
	dependenciesOptions := make([]DependenciesOption, 0, 3)
	if s.plan != nil {
		pythonOptions = append(pythonOptions, WithPythonPlanner(s.plan))
		dependenciesOptions = append(dependenciesOptions, WithDependenciesPlanner(s.plan))
	}
	if s.intel != nil {
		pythonOptions = append(pythonOptions, WithPythonIntel(s.intel))
		dependenciesOptions = append(dependenciesOptions, WithDependenciesIntel(s.intel))
	}
	if s.relay != nil {
		pythonOptions = append(pythonOptions, WithPythonRelay(s.relay))
		dependenciesOptions = append(dependenciesOptions, WithDependenciesRelay(s.relay))
	}
	python, err := NewPythonService(s.layout, runner, pythonOptions...)
	if err != nil {
		return nil, err
	}
	// 依赖服务的删除器只用于重建时删受管 venv；uv 版本目录删除器会先按 uv 版本校验，
	// 删 venv 的请求不带版本，接错就让 rebuild / repair 必然失败（T13.19）。
	dependencies, err := NewDependenciesService(
		s.layout,
		runner,
		filesystemDependencyRemover{layout: s.layout, command: "dependencies-rebuild"},
		dependenciesOptions...,
	)
	if err != nil {
		return nil, err
	}
	dependencies.validateVenvPython = func(ctx context.Context, executable string) error {
		return filesystem.ValidateManagedVenvPython(ctx, s.layout, executable)
	}
	return NewEnvironmentService(verifiedUV{path: uvExecutable}, python, dependencies)
}

func (s *ProductionEnvironment) servicesForPython(
	request PythonRequest,
) (*EnvironmentService, error) {
	if s == nil || s.layout == nil {
		return nil, errors.New("production environment is invalid")
	}
	return s.services(s.uvExecutable(), EnvironmentRequest{
		ProjectDir:       request.ProjectDir,
		ProjectEnvDir:    request.ProjectEnvDir,
		PythonInstallDir: request.PythonInstallDir,
		CacheDir:         request.CacheDir,
		Branch:           request.Branch,
		Commit:           request.Commit,
		BootstrapPolicy:  request.MirrorPolicy,
		Line:             request.Line,
	})
}

func (s *ProductionEnvironment) servicesForDependencies(
	request DependenciesRequest,
) (*EnvironmentService, error) {
	if s == nil || s.layout == nil {
		return nil, errors.New("production environment is invalid")
	}
	return s.services(s.uvExecutable(), EnvironmentRequest{
		ProjectDir:      request.ProjectDir,
		ProjectEnvDir:   request.ProjectEnvDir,
		Branch:          request.Branch,
		Commit:          request.Commit,
		BootstrapPolicy: request.MirrorPolicy,
		Line:            request.Line,
	})
}

func (s *ProductionEnvironment) uvExecutable() string {
	if s == nil || s.layout == nil {
		return ""
	}
	path, _ := s.layout.UVExecutable(FixedVersion)
	return path
}

type verifiedUV struct{ path string }

func (u verifiedUV) Ensure(context.Context, string, mirror.Policy) (string, error) {
	return u.path, nil
}

func (u verifiedUV) Check(context.Context) (bool, error) { return u.path != "", nil }

var _ interface {
	Ensure(context.Context, EnvironmentRequest) (EnvironmentResult, error)
	Check(context.Context, EnvironmentRequest) (EnvironmentResult, error)
	Repair(context.Context, EnvironmentRequest) (EnvironmentResult, error)
} = (*ProductionEnvironment)(nil)
