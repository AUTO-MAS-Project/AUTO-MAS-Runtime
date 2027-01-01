package config

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
)

// BackendCapabilitiesPath 是当前提交中可选的启动能力声明。
const BackendCapabilitiesPath = "res/runtime-capabilities.json"

// BackendCapabilitiesFile 返回所选源码仓库的 Runtime 能力清单路径。
func BackendCapabilitiesFile(repoDir string) string {
	return filepath.Join(repoDir, BackendCapabilitiesPath)
}

// RepositoryFile 返回 Git tree 中普通跟踪文件的受管路径，禁止访问 Git 元数据和根外路径。
func (l *Layout) RepositoryFile(name string) (string, error) {
	path := filepath.FromSlash(name)
	if l == nil || name == "" || !filepath.IsLocal(path) || strings.Contains(name, `\`) {
		return "", errors.New("repository file path is invalid")
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return "", errors.New("repository file component is invalid")
		}
	}
	return filepath.Join(l.RepoDir(), path), nil
}

type layoutPaths struct {
	repoDir              string
	backendEntryFile     string
	repoVersionFile      string
	pythonVersionFile    string
	pyProjectFile        string
	uvLockFile           string
	stateDir             string
	operationsDir        string
	backendStateFile     string
	mutationStateFile    string
	updateStateFile      string
	environmentStateFile string
	runtimeDir           string
	candidatesDir        string
	uvToolsDir           string
	pythonDir            string
	pythonExecutable     string
	venvDir              string
	venvPythonExecutable string
	venvConfigFile       string
	runtimeCacheDir      string
	uvCacheDir           string
	downloadCacheDir     string
	relayStagingDir      string
	buildCacheDir        string
	logsDir              string
	runtimeLogDir        string
	configDir            string
	dataDir              string
	historyDir           string
	scriptDir            string
	debugDir             string
	pluginsDir           string
}

func newLayoutPaths(root string) layoutPaths {
	stateDir := filepath.Join(root, "runtime-state")
	runtimeDir := filepath.Join(root, "runtime")
	environmentDir := filepath.Join(runtimeDir, "environment")
	cacheDir := filepath.Join(runtimeDir, "cache")
	logsDir := filepath.Join(root, "logs")
	pythonDir := filepath.Join(environmentDir, "python")

	return layoutPaths{
		repoDir:              filepath.Join(root, "repo"),
		backendEntryFile:     filepath.Join(root, "repo", "main.py"),
		repoVersionFile:      filepath.Join(root, "repo", "res", "version.json"),
		pythonVersionFile:    filepath.Join(root, "repo", ".python-version"),
		pyProjectFile:        filepath.Join(root, "repo", "pyproject.toml"),
		uvLockFile:           filepath.Join(root, "repo", "uv.lock"),
		stateDir:             stateDir,
		operationsDir:        filepath.Join(stateDir, "operations"),
		backendStateFile:     filepath.Join(stateDir, "backend.json"),
		mutationStateFile:    filepath.Join(stateDir, "mutation.json"),
		updateStateFile:      filepath.Join(stateDir, "update.json"),
		environmentStateFile: filepath.Join(stateDir, "environment.json"),
		runtimeDir:           runtimeDir,
		candidatesDir:        filepath.Join(runtimeDir, "candidates"),
		uvToolsDir:           filepath.Join(runtimeDir, "tools", "uv"),
		pythonDir:            pythonDir,
		pythonExecutable:     managedPythonExecutable(pythonDir),
		venvDir:              filepath.Join(environmentDir, "venv"),
		venvPythonExecutable: PythonExecutableInVenv(filepath.Join(environmentDir, "venv")),
		venvConfigFile:       filepath.Join(environmentDir, "venv", "pyvenv.cfg"),
		runtimeCacheDir:      cacheDir,
		uvCacheDir:           filepath.Join(cacheDir, "uv"),
		downloadCacheDir:     filepath.Join(cacheDir, "downloads"),
		relayStagingDir:      filepath.Join(cacheDir, "downloads", "relay"),
		buildCacheDir:        filepath.Join(cacheDir, "build"),
		logsDir:              logsDir,
		runtimeLogDir:        filepath.Join(root, "debug", "runtime"),
		configDir:            filepath.Join(root, "config"),
		dataDir:              filepath.Join(root, "data"),
		historyDir:           filepath.Join(root, "history"),
		scriptDir:            filepath.Join(root, "script"),
		debugDir:             filepath.Join(root, "debug"),
		pluginsDir:           filepath.Join(root, "plugins"),
	}
}

// RepoDir 返回受管后端仓库目录。
func (l *Layout) RepoDir() string { return l.paths.repoDir }

// BackendEntryFile 返回受管后端入口文件路径。
func (l *Layout) BackendEntryFile() string { return l.paths.backendEntryFile }

// RepoVersionFile 返回受管仓库版本文件路径。
func (l *Layout) RepoVersionFile() string { return l.paths.repoVersionFile }

// PythonVersionFile 返回受管仓库的精确 Python 版本文件路径。
func (l *Layout) PythonVersionFile() string { return l.paths.pythonVersionFile }

// PyProjectFile 返回受管仓库的项目元数据路径。
func (l *Layout) PyProjectFile() string { return l.paths.pyProjectFile }

// UVLockFile 返回受管仓库的锁文件路径。
func (l *Layout) UVLockFile() string { return l.paths.uvLockFile }

// PyPISourceFile 返回 Runtime 实例共享的包索引健康记录路径。
func (l *Layout) PyPISourceFile() string { return filepath.Join(l.StateDir(), "pypi-source.json") }

// MirrorHealthFile 返回跨进程共享的统一镜像健康表路径（含网络指纹分桶、EWMA 与熔断器状态）。
func (l *Layout) MirrorHealthFile() string { return filepath.Join(l.StateDir(), "mirror-health.json") }

// StateDir 返回 Runtime 状态文件目录。
func (l *Layout) StateDir() string { return l.paths.stateDir }

// OperationsDir 返回跨进程操作记录与产物根目录（增补 3 C24）。
func (l *Layout) OperationsDir() string { return l.paths.operationsDir }

// CandidatesDir 返回独立候选空间根目录（增补 3 C24）。
func (l *Layout) CandidatesDir() string { return l.paths.candidatesDir }

// BackendStateFile 返回后端状态文件路径。
func (l *Layout) BackendStateFile() string { return l.paths.backendStateFile }

// MutationStateFile 返回变更事务状态文件路径。
func (l *Layout) MutationStateFile() string { return l.paths.mutationStateFile }

// UpdateStateFile 返回更新状态文件路径。
func (l *Layout) UpdateStateFile() string { return l.paths.updateStateFile }

// EnvironmentStateFile 返回环境状态文件路径。
func (l *Layout) EnvironmentStateFile() string { return l.paths.environmentStateFile }

// SourceCheckFile 返回待完成的受管源码核对标记。
func (l *Layout) SourceCheckFile() string { return filepath.Join(l.StateDir(), "source-check.pending") }

// DependencyCheckFile 返回现役环境「已开始安装、尚未核对完」的标记。
func (l *Layout) DependencyCheckFile() string {
	return filepath.Join(l.StateDir(), "dependency-check.pending")
}

// RuntimeDir 返回 Runtime 受管运行目录。
func (l *Layout) RuntimeDir() string { return l.paths.runtimeDir }

// UVToolsDir 返回受管 uv 工具目录。
func (l *Layout) UVToolsDir() string { return l.paths.uvToolsDir }

// PythonDir 返回受管 Python 目录。
func (l *Layout) PythonDir() string { return l.paths.pythonDir }

// PythonExecutable 返回受管 Python 解释器路径。
// 消费方不得自行拼接 PythonDir() 与文件名：路径知识只能来自本包（AGENTS §4）。
func (l *Layout) PythonExecutable() string { return l.paths.pythonExecutable }

// VenvDir 返回受管 Python 虚拟环境目录。
func (l *Layout) VenvDir() string { return l.paths.venvDir }

// VenvPythonExecutable 返回受管项目虚拟环境的 Python 解释器路径。
func (l *Layout) VenvPythonExecutable() string { return l.paths.venvPythonExecutable }

// PythonExecutableInVenv 返回指定虚拟环境的本机解释器路径。
func PythonExecutableInVenv(venvDir string) string {
	if runtime.GOOS != "windows" {
		return filepath.Join(venvDir, "bin", "python")
	}
	return filepath.Join(venvDir, "Scripts", "python.exe")
}

// VenvConfigFile 返回受管项目虚拟环境的 pyvenv.cfg 路径。
// CPython 靠它算出 venv 的 home 与 base 解释器：文件缺失时 venv 内的 python.exe
// 仍在，但一启动就以 `No pyvenv.cfg file` 退出，因此它是判断 venv 是否完整的必检项。
func (l *Layout) VenvConfigFile() string { return l.paths.venvConfigFile }

// RuntimeCacheDir 返回 Runtime 缓存根目录。
func (l *Layout) RuntimeCacheDir() string { return l.paths.runtimeCacheDir }

// UVCacheDir 返回 uv 缓存目录。
func (l *Layout) UVCacheDir() string { return l.paths.uvCacheDir }

// DownloadCacheDir 返回下载缓存目录。
func (l *Layout) DownloadCacheDir() string { return l.paths.downloadCacheDir }

// RelayStagingDir 返回回环中继的暂存目录。
//
// 它位于下载缓存之下，属于可丢弃缓存：中继在操作期间独占、Close 时清空，
// cleanup 随 DownloadCacheDir 一并删除，不需要单独分类。
func (l *Layout) RelayStagingDir() string { return l.paths.relayStagingDir }

// BuildCacheDir 返回构建缓存目录。
func (l *Layout) BuildCacheDir() string { return l.paths.buildCacheDir }

// LogsDir 返回日志根目录。
func (l *Layout) LogsDir() string { return l.paths.logsDir }

// RuntimeLogDir 返回 Runtime 日志目录。
func (l *Layout) RuntimeLogDir() string { return l.paths.runtimeLogDir }

// ConfigDir 返回用户配置目录。
func (l *Layout) ConfigDir() string { return l.paths.configDir }

// DataDir 返回用户数据目录。
func (l *Layout) DataDir() string { return l.paths.dataDir }

// HistoryDir 返回历史记录目录。
func (l *Layout) HistoryDir() string { return l.paths.historyDir }

// ScriptDir 返回外部脚本目录。
func (l *Layout) ScriptDir() string { return l.paths.scriptDir }

// DebugDir 返回诊断数据目录。
func (l *Layout) DebugDir() string { return l.paths.debugDir }

// PluginsDir 返回插件目录。
func (l *Layout) PluginsDir() string { return l.paths.pluginsDir }

func managedPythonExecutable(directory string) string {
	if runtime.GOOS != "windows" {
		return filepath.Join(directory, "bin", "python3")
	}
	return filepath.Join(directory, "python.exe")
}

// UVExecutableName 返回平台原生的 uv 可执行文件名。
func UVExecutableName() string {
	if runtime.GOOS == "windows" {
		return "uv.exe"
	}
	return "uv"
}

// DevelopmentPythonExecutable 返回外部源码仓库虚拟环境的本机解释器路径。
func DevelopmentPythonExecutable(repo string) string {
	return PythonExecutableInVenv(filepath.Join(repo, ".venv"))
}
