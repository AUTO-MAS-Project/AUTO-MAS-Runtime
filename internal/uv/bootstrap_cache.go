package uv

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// openBundle 只读使用安装器已完整发布的可选缓存。不能证明目录身份时视为未命中，
// 仍由原有离线策略决定能否下载，不修复或清理安装器的文件。
func openBundle(ctx context.Context, layout *config.Layout, section string) *filesystem.DirectoryLease {
	root := layout.BootstrapCacheDir()
	if !regularFile(filepath.Join(root, ".ready")) {
		return nil
	}
	dir, err := filesystem.OpenManagedDirectory(ctx, layout, filepath.Join(root, section))
	if err != nil {
		return nil
	}
	ready, err := filesystem.InspectManagedFile(ctx, layout, filepath.Join(root, ".ready"))
	if err != nil || !ready.Exists {
		dir.Close()
		return nil
	}
	return dir
}

// bundleURL 用文件 URL 交给受管 uv，保留中文、空格、加号和井号等路径字符。
func bundleURL(path string) string {
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}
	return u.String()
}

// installBundledPython 由固定 uv 按版本、平台和内置摘要检查 Python 归档。
// 缓存不可用时沿用原有中继和网络策略；取消必须直接返回。
func (s *PythonService) installBundledPython(ctx context.Context, spec PythonSpec, args []string, options RunOptions) (bool, error) {
	dir := openBundle(ctx, s.layout, "python")
	if dir == nil {
		return false, ctx.Err()
	}
	defer dir.Close()
	rel, err := pythonDownloadPath(ctx, s.runner, options, spec.Version)
	if err != nil {
		return false, ctx.Err()
	}
	rel, err = url.PathUnescape(rel)
	if err != nil || !filepath.IsLocal(rel) {
		return false, nil
	}
	archive := filepath.Join(dir.Path(), rel)
	parent, err := filesystem.OpenManagedDirectory(ctx, s.layout, filepath.Dir(archive))
	if err != nil {
		return false, ctx.Err()
	}
	defer parent.Close()
	if !regularFile(archive) {
		return false, nil
	}
	local := withOfflineUV(options)
	local.Environment[uvPythonInstallMirrorEnv] = bundleURL(dir.Path())
	result, err := s.runner.Run(ctx, args, local)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	return err == nil && result.ExitCode == 0, ctx.Err()
}

// useBundledWheels 只在安装副本中替换当前平台已经锁定且摘要吻合的 wheel URL。
// 未匹配项继续走原索引，原生锁、证据及 uv 的二次哈希验证保持不变。
func useBundledWheels(ctx context.Context, dir string, plan validatedCandidatePlan) []byte {
	var pairs []string
	for _, wheel := range plan.lockedWheels {
		if wheel.ArtifactKind != "wheel" || !filepath.IsLocal(wheel.Filename) || filepath.Base(wheel.Filename) != wheel.Filename || !strings.HasSuffix(wheel.Filename, ".whl") {
			continue
		}
		path := filepath.Join(dir, wheel.Filename)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || (wheel.Size > 0 && info.Size() != wheel.Size) {
			continue
		}
		if verifySHA256(ctx, path, wheel.SHA256) != nil {
			continue
		}
		pairs = append(pairs, "\""+wheel.URL+"\"", "\""+bundleURL(path)+"\"")
	}
	if len(pairs) == 0 {
		return plan.lockBytes
	}
	return []byte(strings.NewReplacer(pairs...).Replace(string(plan.lockBytes)))
}

// openBundledArchive 在核对摘要前固定目录和文件，持有至解压完成。失效的可选缓存不阻止常规下载。
func (b *Bootstrapper) openBundledArchive(ctx context.Context, spec Artifact, observation *ArchiveObservation) (*filesystem.DirectoryLease, *os.File, error) {
	dir := openBundle(ctx, b.layout, "uv")
	if dir == nil {
		return nil, nil, ctx.Err()
	}
	path := filepath.Join(dir.Path(), spec.Name)
	file, err := filesystem.PinReadOnlyFile(path)
	if err != nil {
		return nil, nil, errors.Join(ctx.Err(), dir.Close())
	}
	info, err := file.Stat()
	if err == nil && info.Size() <= maxUVDownloadBytes {
		if err := observation.measure("verify", func() error { return verifySHA256(ctx, path, spec.SHA256) }); err == nil {
			return dir, file, nil
		}
	}
	return nil, nil, errors.Join(ctx.Err(), file.Close(), dir.Close())
}
