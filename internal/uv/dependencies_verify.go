package uv

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// maxLoggedDamagedFiles 限制一条诊断里列出的损坏条目数，总数另记。
const maxLoggedDamagedFiles = 20

// syncLocked 安装锁定依赖，并按 RECORD 核对这次装进来的发行包（增补 2 C17 第 2 条）。
//
// uv 把缓存里的文件硬链接进环境，环境里的文件写坏（断电、原地改写）会连缓存一起写坏，
// 而 uv 复用缓存时不再校验内容，会把坏文件原样装回来，重试多少次都一样。
func (s *DependenciesService) syncLocked(ctx context.Context, request DependenciesRequest) (DependenciesResult, error) {
	if request.callerVerifies {
		return s.install(ctx, request)
	}
	before, err := installedDistributions(request)
	if err != nil {
		return DependenciesResult{}, unreadableEnvironmentError(err)
	}
	// 候选环境每次从零建、失败即删，只有现役环境会带着没核对完的安装活到下一次操作。
	live := sameManagedPath(request.ProjectEnvDir, s.layout.VenvDir())
	if live {
		pending, err := s.markUnverified(ctx, request.OperationID)
		if err != nil {
			return DependenciesResult{}, verificationMarkError(err)
		}
		if pending {
			before = nil
			if err := dropUnreadableRecords(request); err != nil {
				return DependenciesResult{}, unreadableEnvironmentError(err)
			}
		}
	}
	result, err := s.install(ctx, request)
	if err != nil {
		return DependenciesResult{}, err
	}
	packages, details, err := damagedDistributions(ctx, request, before)
	if err != nil {
		return DependenciesResult{}, unreadableEnvironmentError(err)
	}
	if len(packages) > 0 {
		logDamagedFiles(request, "installed packages differ from RECORD", details)
		if request.MirrorPolicy.Offline() {
			return DependenciesResult{}, newError(
				protocol.CodeNetworkUnavailable,
				protocol.StageDependenciesSync,
				"离线缓存已损坏，需要联网重新下载依赖",
				map[string]any{
					"failureKind":  "offline_cache_damaged",
					"sourceKind":   mirror.KindPackageIndex.String(),
					"attemptCount": 1,
					"damagedCount": len(details),
				},
				errors.New("installed packages differ from RECORD"),
			)
		}
		request.reinstall = packages
		if result, err = s.install(ctx, request); err != nil {
			return DependenciesResult{}, err
		}
		_, details, err = damagedDistributions(ctx, request, before)
		if err != nil {
			return DependenciesResult{}, unreadableEnvironmentError(err)
		}
		// 重新下载后仍对不上就与缓存无关（文件被别的程序改动，或包自带的 RECORD 不对），只留痕不判失败。
		if len(details) > 0 {
			logDamagedFiles(request, "reinstalled packages still differ from RECORD", details)
		}
	}
	if live {
		if err := s.clearUnverified(ctx); err != nil {
			return DependenciesResult{}, verificationMarkError(err)
		}
	}
	return result, nil
}

// installedDistributions 返回环境里各发行包的 dist-info 目录名与修改时间；环境不存在时为空。
func installedDistributions(request DependenciesRequest) (map[string]time.Time, error) {
	entries, err := os.ReadDir(sitePackagesDir(request.ProjectEnvDir, parsePythonVersionLoose(request.PythonVersion)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	installed := make(map[string]time.Time)
	for _, entry := range entries {
		if !strings.HasSuffix(strings.ToLower(entry.Name()), ".dist-info") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		installed[entry.Name()] = info.ModTime()
	}
	return installed, nil
}

// damagedDistributions 核对 before 之后新装或替换的发行包，返回对不上的包名与逐条原因。
// before 为空时核对整个环境。uv 每次安装都新建 dist-info 目录，同版本重装也能由修改时间认出。
func damagedDistributions(ctx context.Context, request DependenciesRequest, before map[string]time.Time) (packages, details []string, err error) {
	installed, err := installedDistributions(request)
	if err != nil {
		return nil, nil, err
	}
	sitePackages := sitePackagesDir(request.ProjectEnvDir, parsePythonVersionLoose(request.PythonVersion))
	for _, dir := range slices.Sorted(maps.Keys(installed)) {
		if modified, ok := before[dir]; ok && modified.Equal(installed[dir]) {
			continue
		}
		name, _, _ := strings.Cut(dir, "-")
		name = normalizePackageName(name)
		var problems []string
		if rows, err := readDistRecord(dir, filepath.Join(sitePackages, dir, "RECORD")); err != nil {
			problems = []string{err.Error()}
		} else {
			var batches []recordBatch
			for start := 0; start < len(rows); start += 32 {
				batches = append(batches, recordBatch{name, dir, start, rows[start:min(start+32, len(rows))]})
			}
			_, _, problems = verifyRecords(ctx, request.ProjectEnvDir, sitePackages, batches)
		}
		// 取消时核对结果不完整，不能当成没有损坏。
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(problems) > 0 {
			packages = append(packages, name)
			details = append(details, problems...)
		}
	}
	return packages, details, nil
}

// dropUnreadableRecords 删掉环境里解析不了的 RECORD。
//
// uv 重装或卸载一个包之前要按它清理旧文件，读不懂就直接失败，环境会一直卡在这里；
// 没有 RECORD 时 uv 只给警告并照常装回。读不到的文件跳过，随后的核对会指出它。
func dropUnreadableRecords(request DependenciesRequest) error {
	installed, err := installedDistributions(request)
	if err != nil || len(installed) == 0 {
		return err
	}
	root, err := os.OpenRoot(sitePackagesDir(request.ProjectEnvDir, parsePythonVersionLoose(request.PythonVersion)))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for dir := range installed {
		path := filepath.Join(dir, "RECORD")
		data, err := root.ReadFile(path)
		if err != nil || recordReadable(data) {
			continue
		}
		if err := root.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// recordReadable 按 uv 的要求判断 RECORD 能否解析：UTF-8、每行三列、大小为空或非负整数。
func recordReadable(data []byte) bool {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = 3
	rows, err := reader.ReadAll()
	return err == nil && utf8.Valid(data) && !slices.ContainsFunc(rows, func(row []string) bool {
		_, err := strconv.ParseUint(row[2], 10, 64)
		return row[2] != "" && err != nil
	})
}

// logDamagedFiles 写一条列出损坏条目的警告诊断。
func logDamagedFiles(request DependenciesRequest, message string, damaged []string) {
	relayLogf(request.RelayLog, "warning", message, map[string]any{
		"damagedCount": len(damaged), "damagedFiles": damaged[:min(len(damaged), maxLoggedDamagedFiles)],
	})
}

// markUnverified 在安装前落下「尚未核对完」的标记，返回上次的标记是否还在。
//
// 安装落盘后、核对完成前被中断，环境看起来与正常环境没有区别，只能靠这个标记认出来。
func (s *DependenciesService) markUnverified(ctx context.Context, operationID string) (pending bool, err error) {
	err = s.withStateFiles(ctx, func(files *filesystem.StateFiles) error {
		_, err := files.Read(ctx, filesystem.StateDependencyCheck, filesystem.MaxStateFileBytes)
		if errors.Is(err, filesystem.ErrStateFileNotFound) {
			_, err = files.WriteAtomic(ctx, filesystem.StateDependencyCheck, []byte(operationID))
			return err
		}
		pending = err == nil
		return err
	})
	return pending, err
}

func (s *DependenciesService) clearUnverified(ctx context.Context) error {
	return s.withStateFiles(ctx, func(files *filesystem.StateFiles) error {
		mark, err := files.Read(ctx, filesystem.StateDependencyCheck, filesystem.MaxStateFileBytes)
		if err != nil {
			return err
		}
		_, err = files.RemoveTransactionIfUnchanged(ctx, mark)
		return err
	})
}

func (s *DependenciesService) withStateFiles(ctx context.Context, use func(*filesystem.StateFiles) error) (returnErr error) {
	files, err := filesystem.NewStateFiles(ctx, s.layout)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, files.Close()) }()
	return use(files)
}

// unverified 报告现役环境是否还有没核对完的安装；只看标记是否存在，不创建状态目录。
func (s *DependenciesService) unverified(request DependenciesRequest) (bool, error) {
	if !sameManagedPath(request.ProjectEnvDir, s.layout.VenvDir()) {
		return false, nil
	}
	_, err := os.Lstat(s.layout.DependencyCheckFile())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func unreadableEnvironmentError(cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return newError(protocol.CodeDependencySyncFailed, protocol.StageDependenciesSync, "无法核对运行环境中的依赖文件",
		map[string]any{"failureKind": "environment_unreadable"}, fmt.Errorf("read installed distributions: %w", cause))
}

func verificationMarkError(cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return newError(protocol.CodeStateWriteFailed, protocol.StageDependenciesSync, "依赖核对标记读写失败",
		map[string]any{"failureKind": "dependency_check_mark"}, fmt.Errorf("access dependency check mark: %w", cause))
}
