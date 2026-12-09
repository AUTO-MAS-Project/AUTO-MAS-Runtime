package filesystem

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

// ValidateManagedVenvPython 检查受管解释器的 Darwin 链接边界与可执行架构。
func ValidateManagedVenvPython(ctx context.Context, layout *config.Layout, executable string) (resultErr error) {
	if layout == nil || executable != layout.VenvPythonExecutable() {
		return ErrInvalidArgument
	}
	operator := Operator{layout: layout}
	parent, err := operator.openDarwinDirectory(ctx, filepath.Dir(executable))
	if err != nil {
		return err
	}
	defer func() { resultErr = joinOperationCleanup(resultErr, parent.file.Close()) }()
	name := filepath.Base(executable)
	var stat unix.Stat_t
	if err := unix.Fstatat(int(parent.file.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFLNK || stat.Nlink != 1 {
		if err := validateDarwinOrdinaryFile(stat); err != nil {
			return err
		}
		return ValidateDarwinExecutable(ctx, executable)
	}
	target, err := readDarwinLink(parent, name)
	if err != nil {
		return err
	}
	interpreter, err := operator.darwinVenvLinkTarget(ctx, parent, name, target)
	if err != nil {
		return err
	}
	return ValidateDarwinExecutable(ctx, interpreter)
}

// authorizeDarwinVenvLink 在删除受管 venv 时仅放行目标词法落在 VenvDir 或 PythonDir 内的链接
// （含悬空旧解释器链接与第三方 dylib/framework 相对链接），仍拒绝指向受管根外部的越界链接。
func (o *Operator) authorizeDarwinVenvLink(_ context.Context, directory *darwinDirectory, name, target string) error {
	path := filepath.Join(directory.path, name)
	if target == "" || strings.ContainsRune(target, '\x00') {
		return unsafeDarwinLink(path)
	}
	raw := target
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(directory.path, raw)
	}
	resolved, err := Canonicalize(raw)
	if err != nil {
		return unsafeDarwinLink(path)
	}
	for _, rootPath := range []string{o.layout.VenvDir(), o.layout.PythonDir()} {
		root, err := Canonicalize(rootPath)
		if err != nil {
			return err
		}
		if darwinSameDirectoryPath(root.path, resolved.path) {
			return nil
		}
		if _, ok := darwinRelativeUnder(root, resolved); ok {
			return nil
		}
	}
	return unsafeDarwinLink(path)
}

func (o *Operator) darwinVenvLinkTarget(ctx context.Context, directory *darwinDirectory, name, target string) (string, error) {
	path := filepath.Join(directory.path, name)
	bin, err := Canonicalize(filepath.Join(o.layout.VenvDir(), "bin"))
	if err != nil {
		return "", err
	}
	if !darwinSameDirectoryPath(directory.path, bin.path) {
		return "", unsafeDarwinLink(path)
	}
	primary := target
	if name != "python" {
		if target != "python" {
			return "", unsafeDarwinLink(path)
		}
		var stat unix.Stat_t
		if err := unix.Fstatat(int(directory.file.Fd()), "python", &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
			stat.Mode&unix.S_IFMT != unix.S_IFLNK || stat.Nlink != 1 {
			return "", unsafeDarwinLink(path)
		}
		primary, err = readDarwinLink(directory, "python")
		if err != nil {
			return "", err
		}
	}
	base, err := Canonicalize(primary)
	if err != nil {
		return "", unsafeDarwinLink(path)
	}
	install, err := Canonicalize(o.layout.PythonDir())
	if err != nil {
		return "", err
	}
	relative, ok := darwinRelativeUnder(install, base)
	if !ok {
		return "", unsafeDarwinLink(path)
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "cpython-") || !strings.Contains(parts[0], "-macos-") ||
		parts[1] != "bin" || !strings.HasPrefix(parts[2], "python3.") ||
		(name != "python" && name != "python3" && name != parts[2]) {
		return "", unsafeDarwinLink(path)
	}
	parent, err := o.openDarwinDirectory(ctx, filepath.Dir(base.path))
	if err != nil {
		if isDarwinStableMissing(err) {
			return "", unsafeDarwinLink(path)
		}
		return "", err
	}
	var stat unix.Stat_t
	probeErr := unix.Fstatat(int(parent.file.Fd()), parts[2], &stat, unix.AT_SYMLINK_NOFOLLOW)
	if probeErr != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		uint64(uint32(stat.Dev)) != directory.identity.volumeSerial {
		probeErr = unsafeDarwinLink(path)
	}
	return base.path, joinOperationCleanup(probeErr, parent.file.Close())
}

// darwinSameDirectoryPath 在默认大小写不敏感 APFS 上用 os.SameFile 对齐目录大小写差异。
func darwinSameDirectoryPath(left, right string) bool {
	if left == right {
		return true
	}
	if !strings.EqualFold(left, right) {
		return false
	}
	leftInfo, err := os.Lstat(left)
	if err != nil {
		return false
	}
	rightInfo, err := os.Lstat(right)
	if err != nil {
		return false
	}
	return os.SameFile(leftInfo, rightInfo)
}

// darwinRelativeUnder 返回 target 相对于 base 的子路径；在大小写不敏感 APFS 上允许前缀大小写对齐。
func darwinRelativeUnder(base, target CanonicalPath) (string, bool) {
	if base.Contains(target) {
		rel, err := filepath.Rel(base.path, target.path)
		return rel, err == nil
	}
	prefix := strings.TrimSuffix(base.path, "/")
	if len(target.path) <= len(prefix)+1 || target.path[len(prefix)] != '/' {
		return "", false
	}
	candidatePrefix := target.path[:len(prefix)]
	if !darwinSameDirectoryPath(prefix, candidatePrefix) {
		return "", false
	}
	rel, err := filepath.Rel(candidatePrefix, target.path)
	return rel, err == nil
}
