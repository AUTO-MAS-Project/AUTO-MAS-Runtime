package uv

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// maxLoggedDamagedFiles 限制一条诊断里列出的损坏条目数，总数另记。
const maxLoggedDamagedFiles = 20

// syncLocked 安装锁定依赖，成功返回时环境与锁一致，这次装入的文件与 RECORD 相符（增补 2 C17 第 2 条）。
//
// uv 只按 dist-info 与 RECORD 认包和清理旧文件。安装中途停下后它们不再可信，照着继续会漏掉旧文件却退出 0，
// 因此动过一半的环境一律从头重建，不去猜哪些记录还能用。
// uv 又把缓存里的文件硬链接进环境，写坏的文件会连缓存一起坏、之后原样装回来，因此装完还要核对内容。
func (s *DependenciesService) syncLocked(ctx context.Context, request DependenciesRequest) (DependenciesResult, error) {
	if request.callerVerifies {
		return s.install(ctx, request)
	}
	before, verified, err := s.beginInstall(ctx, request)
	if err != nil {
		return DependenciesResult{}, err
	}
	request.before = before
	result, err := s.install(ctx, request)
	if err != nil {
		return DependenciesResult{}, err
	}
	if result.disturbed {
		// 失败的那次可能只卸载了一半，后来成功的那次看不出来。
		verified = nil
		if result, err = s.rebuildAndInstall(ctx, request, result); err != nil {
			return DependenciesResult{}, err
		}
	}
	damaged, details, err := damagedDistributions(ctx, request, verified)
	if err != nil {
		return DependenciesResult{}, unreadableEnvironmentError(err)
	}
	if len(damaged) > 0 {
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
		request.reinstall = distributionNames(damaged)
		reinstall := s.installAgain
		if slices.ContainsFunc(damaged, func(dir string) bool { return !request.removable(dir) }) {
			reinstall = s.rebuildAndInstall // uv 清理不了旧文件。
		}
		if result, err = reinstall(ctx, request, result); err != nil {
			return DependenciesResult{}, err
		}
		_, details, err = damagedDistributions(ctx, request, verified)
		if err != nil {
			return DependenciesResult{}, unreadableEnvironmentError(err)
		}
		// 重新下载后仍对不上就与缓存无关（文件被别的程序改动，或包自带的 RECORD 不对），只留痕不判失败。
		if len(details) > 0 {
			logDamagedFiles(request, "reinstalled packages still differ from RECORD", details)
		}
	}
	if err := s.clearInstallMark(ctx); err != nil {
		return DependenciesResult{}, installMarkError(err)
	}
	return result, nil
}

// beginInstall 在安装前落下标记，返回环境里现有的发行包，以及其中不必再核对内容的那些。
//
// 标记还在说明上次没做完。环境与标记里记下的一样，说明那次还没动到它，沿用并核对全部内容；
// 否则删掉环境重建。标记里没有包时也重建：删到一半的环境可能只剩认不出归属的旧文件。
// 装完以后断电也会写坏 RECORD，这时可能没有标记，因此沿用之前总要确认要卸载的包都卸载得掉。
func (s *DependenciesService) beginInstall(ctx context.Context, request DependenciesRequest) (installed, verified map[string]string, err error) {
	current, err := inspectEnvironment(request)
	if err != nil {
		return nil, nil, unreadableEnvironmentError(err)
	}
	mark, pending, err := s.readInstallMark(ctx)
	if err != nil {
		return nil, nil, installMarkError(err)
	}
	blocked, err := s.uninstallBlocked(request, current.Installed)
	if err != nil {
		return nil, nil, err
	}
	reason := "previous dependency sync did not finish, rebuilding environment"
	switch {
	case blocked:
		reason = "installed package has no usable RECORD, rebuilding environment"
	case !pending:
		if err := s.writeInstallMark(ctx, current); err != nil {
			return nil, nil, installMarkError(err)
		}
		return current.Installed, current.Installed, nil
	case len(mark.Installed) > 0 && mark.SitePackages == current.SitePackages && maps.Equal(mark.Installed, current.Installed):
		return current.Installed, nil, nil
	}
	if _, err := os.Lstat(request.ProjectEnvDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	relayLogf(request.RelayLog, "warning", reason, nil)
	_, err = s.Rebuild(ctx, request)
	return nil, nil, err
}

// installAgain 再装一次，下载摘要与 previous 合并，仍代表整次同步。
func (s *DependenciesService) installAgain(ctx context.Context, request DependenciesRequest, previous DependenciesResult) (DependenciesResult, error) {
	result, err := s.install(ctx, request)
	if err != nil {
		return DependenciesResult{}, err
	}
	if previous.Relay != nil && result.Relay != nil {
		merged := previous.Relay.Merge(*result.Relay)
		result.Relay, result.Source = &merged, dominantSource(merged)
	}
	return result, nil
}

// rebuildAndInstall 删掉受管环境后再装一次；没有坏的包直接取自缓存。
func (s *DependenciesService) rebuildAndInstall(ctx context.Context, request DependenciesRequest, previous DependenciesResult) (DependenciesResult, error) {
	if _, err := s.Rebuild(ctx, request); err != nil {
		return DependenciesResult{}, err
	}
	return s.installAgain(ctx, request, previous)
}

// disturbed 在一次 uv 安装失败后报告它是否已经动过原有的发行包；看不清时按动过处理。
func (r DependenciesRequest) disturbed() bool {
	installed, err := installedDistributions(r)
	if err != nil {
		return true
	}
	for dir, state := range r.before {
		if installed[dir] != state {
			return true
		}
	}
	return false
}

// installedDistributions 返回环境里各发行包的 dist-info 目录名与它现在的样子；环境不存在时为空。
//
// 样子由目录和其中 RECORD 的修改时间、RECORD 的大小组成：uv 每次安装都新建它们，同版本重装也能认出。
// 逐个 Lstat 而不用列目录带回的信息：Windows 不会及时更新后者里的目录修改时间。
func installedDistributions(request DependenciesRequest) (map[string]string, error) {
	entries, err := os.ReadDir(request.sitePackages())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	installed := make(map[string]string)
	for _, entry := range entries {
		if !strings.HasSuffix(strings.ToLower(entry.Name()), ".dist-info") {
			continue
		}
		path := filepath.Join(request.sitePackages(), entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		state := strconv.FormatInt(info.ModTime().UnixNano(), 10)
		record, err := os.Lstat(filepath.Join(path, "RECORD"))
		if err == nil {
			state = fmt.Sprintf("%s %d %d", state, record.ModTime().UnixNano(), record.Size())
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		installed[entry.Name()] = state
	}
	return installed, nil
}

// damagedDistributions 核对发行包内容，返回对不上的 dist-info 目录名与逐条原因；verified 里没有变过的跳过。
func damagedDistributions(ctx context.Context, request DependenciesRequest, verified map[string]string) (damaged, details []string, err error) {
	installed, err := installedDistributions(request)
	if err != nil {
		return nil, nil, err
	}
	sitePackages := request.sitePackages()
	for _, dir := range slices.Sorted(maps.Keys(installed)) {
		if verified[dir] == installed[dir] {
			continue
		}
		var problems []string
		if rows, err := readDistRecord(dir, filepath.Join(sitePackages, dir, "RECORD")); err != nil {
			problems = []string{err.Error()}
		} else {
			var batches []recordBatch
			for start := 0; start < len(rows); start += 32 {
				batches = append(batches, recordBatch{dir, dir, start, rows[start:min(start+32, len(rows))]})
			}
			_, _, problems = verifyRecords(ctx, request.ProjectEnvDir, sitePackages, batches)
		}
		// 取消时核对结果不完整，不能当成没有损坏。
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(problems) > 0 {
			damaged = append(damaged, dir)
			details = append(details, problems...)
		}
	}
	return damaged, details, nil
}

func (r DependenciesRequest) sitePackages() string {
	return sitePackagesDir(r.ProjectEnvDir, parsePythonVersionLoose(r.PythonVersion))
}

// distributionNames 把 dist-info 目录名换成规范化包名，供 --reinstall-package 使用。
func distributionNames(dirs []string) []string {
	names := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		name, _, _ := strings.Cut(dir, "-")
		names = append(names, normalizePackageName(name))
	}
	return names
}

// uninstallBlocked 报告这次同步要卸载或替换的包里有没有 uv 卸载不了的。
// 锁里仍是同一版本的包 uv 不会去动，RECORD 坏了也不必为它重建环境：离线时可能装不回来。
func (s *DependenciesService) uninstallBlocked(request DependenciesRequest, installed map[string]string) (bool, error) {
	stuck := slices.DeleteFunc(slices.Collect(maps.Keys(installed)), request.removable)
	if len(stuck) == 0 {
		return false, nil
	}
	text, _, err := s.readSyncInputs(request)
	if err != nil {
		return false, err
	}
	var lock lockDocument
	if _, err := toml.Decode(text, &lock); err != nil {
		return false, newError(protocol.CodeLockfileInvalid, protocol.StageDependenciesSync, "项目锁文件格式损坏", map[string]any{"failureKind": "lockfile_syntax"}, err)
	}
	return slices.ContainsFunc(stuck, func(dir string) bool {
		_, version, _ := strings.Cut(dir[:len(dir)-len(".dist-info")], "-")
		name := distributionNames([]string{dir})[0]
		return !slices.ContainsFunc(lock.Packages, func(locked lockPackage) bool {
			return normalizePackageName(locked.Name) == name && locked.Version == version
		})
	}), nil
}

// removable 报告 uv 能否照 RECORD 卸载这个包：文件存在且非空，UTF-8、每行三列、大小为空或非负整数。
// 解析不了时 uv 直接失败；缺失或为空时 uv 退出 0，却把整个包留在环境里。
func (r DependenciesRequest) removable(dir string) bool {
	data, err := os.ReadFile(filepath.Join(r.sitePackages(), dir, "RECORD"))
	if err != nil {
		// 临时读不到不说明它坏了，不能据此删掉环境。
		return !errors.Is(err, os.ErrNotExist)
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = 3
	rows, err := reader.ReadAll()
	return err == nil && len(rows) > 0 && utf8.Valid(data) && !slices.ContainsFunc(rows, func(row []string) bool {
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

// installMark 是安装前落下、核对完才清除的标记，记下当时环境的样子。
type installMark struct {
	// SitePackages 是 site-packages 目录的修改时间：新装的包可能刚写入模块，还没有 dist-info。
	SitePackages int64 `json:"sitePackages"`
	// Installed 是当时已装的发行包，见 installedDistributions。
	Installed map[string]string `json:"installed"`
}

// inspectEnvironment 记下环境现在的样子；环境里没有发行包时为空。
func inspectEnvironment(request DependenciesRequest) (installMark, error) {
	installed, err := installedDistributions(request)
	if err != nil || len(installed) == 0 {
		return installMark{}, err
	}
	info, err := os.Stat(request.sitePackages())
	if err != nil {
		return installMark{}, err
	}
	return installMark{SitePackages: info.ModTime().UnixNano(), Installed: installed}, nil
}

// readInstallMark 读取标记；内容写坏时按不知道当时有哪些包处理，由调用方重建环境。
func (s *DependenciesService) readInstallMark(ctx context.Context) (mark installMark, pending bool, err error) {
	err = s.withStateFiles(ctx, func(files *filesystem.StateFiles) error {
		snapshot, err := files.Read(ctx, filesystem.StateDependencyCheck, filesystem.MaxStateFileBytes)
		if errors.Is(err, filesystem.ErrStateFileNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		pending = true
		if json.Unmarshal(snapshot.Bytes(), &mark) != nil {
			mark = installMark{}
		}
		return nil
	})
	return mark, pending, err
}

func (s *DependenciesService) writeInstallMark(ctx context.Context, mark installMark) error {
	payload, err := json.Marshal(mark)
	if err != nil {
		return err
	}
	return s.withStateFiles(ctx, func(files *filesystem.StateFiles) error {
		_, err := files.WriteAtomic(ctx, filesystem.StateDependencyCheck, payload)
		return err
	})
}

func (s *DependenciesService) clearInstallMark(ctx context.Context) error {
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

func installMarkError(cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return newError(protocol.CodeStateWriteFailed, protocol.StageDependenciesSync, "依赖核对标记读写失败",
		map[string]any{"failureKind": "dependency_check_mark"}, fmt.Errorf("access dependency check mark: %w", cause))
}
