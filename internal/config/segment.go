package config

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	invalidSegmentCharacters    = `<>:"/\|?*`
	maxDynamicSegmentUTF16Units = 128
	maxWindowsSegmentUTF16Units = 255
)

func validateSegment(value string) error {
	if value == "" {
		return ErrInvalidSegment
	}
	for _, character := range value {
		if character <= '\x1f' {
			return ErrInvalidSegment
		}
	}
	if value == "." || value == ".." || filepath.VolumeName(value) != "" {
		return ErrInvalidSegment
	}
	if strings.ContainsAny(value, invalidSegmentCharacters) {
		return ErrInvalidSegment
	}
	if strings.HasSuffix(value, ".") || strings.HasSuffix(value, " ") {
		return ErrInvalidSegment
	}
	if isReservedDeviceName(value) {
		return ErrInvalidSegment
	}
	if utf16CodeUnits(value) > maxDynamicSegmentUTF16Units {
		return ErrInvalidSegment
	}
	return nil
}

func isReservedDeviceName(value string) bool {
	device := strings.ToUpper(strings.SplitN(value, ".", 2)[0])
	switch device {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(device) != 4 || device[3] < '1' || device[3] > '9' {
		return false
	}
	return device[:3] == "COM" || device[:3] == "LPT"
}

func utf16CodeUnits(value string) int {
	return len(utf16.Encode([]rune(value)))
}

func appendPartSuffix(name string) (string, error) {
	derived := name + ".part"
	if utf16CodeUnits(derived) > maxWindowsSegmentUTF16Units {
		return "", ErrInvalidSegment
	}
	return derived, nil
}

// RepoUpdateDir 返回本次仓库更新操作的暂存目录。
func (l *Layout) RepoUpdateDir(operationID string) (string, error) {
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate repository update operation id: %w", err)
	}
	return filepath.Join(l.appRoot, "repo.update-"+operationID), nil
}

// RepoPreviousDir 返回本次仓库替换前的保留目录。
func (l *Layout) RepoPreviousDir(operationID string) (string, error) {
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate repository previous operation id: %w", err)
	}
	return filepath.Join(l.appRoot, "repo.previous-"+operationID), nil
}

// UVVersionDir 返回指定 uv 版本的工具目录。
func (l *Layout) UVVersionDir(version string) (string, error) {
	if err := validateSegment(version); err != nil {
		return "", fmt.Errorf("validate uv version: %w", err)
	}
	return filepath.Join(l.paths.uvToolsDir, version), nil
}

// UVExecutable 返回指定 uv 版本的可执行文件路径。
func (l *Layout) UVExecutable(version string) (string, error) {
	directory, err := l.UVVersionDir(version)
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, UVExecutableName()), nil
}

// DownloadFile 返回下载缓存中指定文件的路径。
func (l *Layout) DownloadFile(name string) (string, error) {
	if err := validateSegment(name); err != nil {
		return "", fmt.Errorf("validate download file name: %w", err)
	}
	return filepath.Join(l.paths.downloadCacheDir, name), nil
}

// DownloadPartFile 返回下载缓存中指定文件的分段下载路径。
func (l *Layout) DownloadPartFile(name string) (string, error) {
	if err := validateSegment(name); err != nil {
		return "", fmt.Errorf("validate download part file name: %w", err)
	}
	partName, err := appendPartSuffix(name)
	if err != nil {
		return "", fmt.Errorf("derive download part file name: %w", err)
	}
	return filepath.Join(l.paths.downloadCacheDir, partName), nil
}

// UVStagingDir 返回指定 uv 版本与操作的构建暂存目录。
func (l *Layout) UVStagingDir(version, operationID string) (string, error) {
	if err := validateSegment(version); err != nil {
		return "", fmt.Errorf("validate uv staging version: %w", err)
	}
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate uv staging operation id: %w", err)
	}
	return filepath.Join(l.paths.buildCacheDir, "uv", version, operationID), nil
}

// DependencySyncDir 返回一次依赖同步中改写锁副本使用的临时项目目录。
//
// 该目录位于构建缓存下，属于可丢弃缓存：由 Runtime 在每次镜像尝试前创建、
// 尝试结束后立即删除，绝不落在 repo 或任何用户数据目录里。
func (l *Layout) DependencySyncDir(operationID string) (string, error) {
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate dependency sync operation id: %w", err)
	}
	return filepath.Join(l.paths.buildCacheDir, "dependencies", operationID), nil
}

// OperationDir 返回指定操作编号的跨进程产物目录（runtime-state/operations/<id>）。
func (l *Layout) OperationDir(operationID string) (string, error) {
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate operation dir id: %w", err)
	}
	return filepath.Join(l.paths.operationsDir, operationID), nil
}

// OperationSolverInputFile 返回指定操作编号的联合求解输入快照路径。
func (l *Layout) OperationSolverInputFile(operationID string) (string, error) {
	dir, err := l.OperationDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "solver-input.json"), nil
}

// OperationNativeLockFile 返回指定操作编号的原生 uv 锁文件路径。
func (l *Layout) OperationNativeLockFile(operationID string) (string, error) {
	dir, err := l.OperationDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "native.uv.lock"), nil
}

// OperationEvidenceFile 返回指定操作编号的 uv 原始尝试证据路径。
func (l *Layout) OperationEvidenceFile(operationID string) (string, error) {
	dir, err := l.OperationDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "evidence.json"), nil
}

// CandidateDir 返回指定操作编号的独立候选根目录（runtime/candidates/<id>）。
func (l *Layout) CandidateDir(operationID string) (string, error) {
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate candidate operation id: %w", err)
	}
	return filepath.Join(l.paths.candidatesDir, operationID), nil
}

// CandidateVenvDir 返回指定操作编号的独立候选虚拟环境目录（runtime/candidates/<id>/venv）。
func (l *Layout) CandidateVenvDir(operationID string) (string, error) {
	dir, err := l.CandidateDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "venv"), nil
}

// CandidateRepoDir 返回指定操作编号的热更暂存源码目录（runtime/candidates/<id>/repo）。
func (l *Layout) CandidateRepoDir(operationID string) (string, error) {
	dir, err := l.CandidateDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "repo"), nil
}

// SolveStagingDir 返回联合求解按源隔离暂存根目录（runtime/cache/build/solve/<id>）。
func (l *Layout) SolveStagingDir(operationID string) (string, error) {
	if err := validateSegment(operationID); err != nil {
		return "", fmt.Errorf("validate solve staging operation id: %w", err)
	}
	return filepath.Join(l.paths.buildCacheDir, "solve", operationID), nil
}

// RuntimeLogFile 返回指定命令在本地日期的运行日志文件路径。
func (l *Layout) RuntimeLogFile(command string, localDate time.Time) (string, error) {
	if err := validateSegment(command); err != nil {
		return "", fmt.Errorf("validate log command: %w", err)
	}
	if localDate.IsZero() {
		return "", ErrInvalidLogDate
	}
	name := command + "-" + localDate.Format("20060102") + ".log"
	return filepath.Join(l.paths.runtimeLogDir, name), nil
}

// RuntimeLogSegmentFile 返回日志分卷路径；零序号兼容既有首卷文件名。
func (l *Layout) RuntimeLogSegmentFile(command string, localDate time.Time, sequence uint64) (string, error) {
	path, err := l.RuntimeLogFile(command, localDate)
	if err != nil || sequence == 0 {
		return path, err
	}
	return strings.TrimSuffix(path, ".log") + fmt.Sprintf(".%03d.log", sequence), nil
}

// SolveCacheDir 用索引地址摘要隔离不同源，同一源可以复用 uv 的元数据缓存。
func (l *Layout) SolveCacheDir(source string) string {
	return filepath.Join(l.RuntimeCacheDir(), "uv-solve", fmt.Sprintf("%x", sha256.Sum256([]byte(source))))
}

func (l *Layout) OperationLockFile() string {
	return filepath.Join(l.OperationsDir(), "operation.lock")
}
func (l *Layout) ActiveOperationFile() string { return filepath.Join(l.OperationsDir(), "active.json") }

// InstallLockFile 返回与安装器、卸载器共享的目录互斥文件。
func (l *Layout) InstallLockFile() string {
	return filepath.Join(l.AppRoot(), ".auto-mas-install.lock")
}

// InstallingMarker 返回安装器发布的未完成标记。标记存在时即使锁已释放也不能接管。
func (l *Layout) InstallingMarker() string { return filepath.Join(l.AppRoot(), ".auto-mas-installing") }

// PreviousDir 返回换入前保存的同编号旧环境根目录。
func (l *Layout) PreviousDir(id string) (string, error) {
	if err := validateSegment(id); err != nil {
		return "", fmt.Errorf("validate previous operation id: %w", err)
	}
	return filepath.Join(l.RuntimeDir(), "previous", id), nil
}

// BootstrapCacheDir 返回安装器在安装事务外发布的只读缓存目录。
func (l *Layout) BootstrapCacheDir() string { return filepath.Join(l.RuntimeDir(), "bootstrap-cache") }
