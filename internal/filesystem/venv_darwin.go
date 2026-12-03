package filesystem

import (
	"context"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

// ValidateManagedVenvPython 检查即将执行的受管解释器及其 Darwin 链接边界。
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
		return validateDarwinOrdinaryFile(stat)
	}
	target, err := readDarwinLink(parent, name)
	if err != nil {
		return err
	}
	return operator.authorizeDarwinVenvLink(ctx, parent, name, target)
}

func (o *Operator) authorizeDarwinVenvLink(ctx context.Context, directory *darwinDirectory, name, target string) error {
	path := filepath.Join(directory.path, name)
	bin, err := Canonicalize(filepath.Join(o.layout.VenvDir(), "bin"))
	if err != nil {
		return err
	}
	if directory.path != bin.path {
		return unsafeDarwinLink(path)
	}
	primary := target
	if name != "python" {
		if target != "python" {
			return unsafeDarwinLink(path)
		}
		var stat unix.Stat_t
		if err := unix.Fstatat(int(directory.file.Fd()), "python", &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
			stat.Mode&unix.S_IFMT != unix.S_IFLNK || stat.Nlink != 1 {
			return unsafeDarwinLink(path)
		}
		primary, err = readDarwinLink(directory, "python")
		if err != nil {
			return err
		}
	}
	base, err := Canonicalize(primary)
	if err != nil {
		return unsafeDarwinLink(path)
	}
	install, err := Canonicalize(o.layout.PythonDir())
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(install.path, base.path)
	if err != nil || !install.Contains(base) {
		return unsafeDarwinLink(path)
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "cpython-") || !strings.Contains(parts[0], "-macos-") ||
		parts[1] != "bin" || !strings.HasPrefix(parts[2], "python3.") ||
		(name != "python" && name != "python3" && name != parts[2]) {
		return unsafeDarwinLink(path)
	}
	parent, err := o.openDarwinDirectory(ctx, filepath.Dir(base.path))
	if err != nil {
		if isDarwinStableMissing(err) {
			return unsafeDarwinLink(path)
		}
		return err
	}
	var stat unix.Stat_t
	probeErr := unix.Fstatat(int(parent.file.Fd()), parts[2], &stat, unix.AT_SYMLINK_NOFOLLOW)
	if probeErr != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		uint64(uint32(stat.Dev)) != directory.identity.volumeSerial {
		probeErr = unsafeDarwinLink(path)
	}
	return joinOperationCleanup(probeErr, parent.file.Close())
}
