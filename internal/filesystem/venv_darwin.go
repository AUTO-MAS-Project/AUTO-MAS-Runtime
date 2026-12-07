package filesystem

import (
	"context"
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

func (o *Operator) authorizeDarwinVenvLink(ctx context.Context, directory *darwinDirectory, name, target string) error {
	// 重建只删本次 venv 的链接，同样允许清除已经确认归属的旧架构链接。
	_, err := o.darwinVenvLinkTarget(ctx, directory, name, target)
	return err
}

func (o *Operator) darwinVenvLinkTarget(ctx context.Context, directory *darwinDirectory, name, target string) (string, error) {
	path := filepath.Join(directory.path, name)
	bin, err := Canonicalize(filepath.Join(o.layout.VenvDir(), "bin"))
	if err != nil {
		return "", err
	}
	if directory.path != bin.path {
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
	relative, err := filepath.Rel(install.path, base.path)
	if err != nil || !install.Contains(base) {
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
