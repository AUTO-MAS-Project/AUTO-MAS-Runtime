package uv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

const ManagedPluginsMarker = "auto-mas-managed-plugins.marker"

var ErrVersionRevoked = errors.New("installed package version revoked")

// CheckExcludedVersion applies the same PEP 440 matching as an exact exclusion.
func CheckExcludedVersion(name, version string, excluded map[string][]string) error {
	for pkg, versions := range excluded {
		if normalizePackageName(pkg) != normalizePackageName(name) {
			continue
		}
		installed, err := parsePEP440(version)
		if err != nil {
			return err
		}
		for _, raw := range versions {
			banned, err := parsePEP440(raw)
			if err != nil {
				return err
			}
			if installed.matchesExact(banned) {
				return fmt.Errorf("%w: %s==%s", ErrVersionRevoked, name, version)
			}
		}
	}
	return nil
}

// HasManagedPluginsMarker reports whether a venv carries the T07 plugin layout.
func HasManagedPluginsMarker(dir string) (bool, error) {
	info, err := os.Lstat(filepath.Join(dir, ManagedPluginsMarker))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return false, errors.New("invalid managed plugins marker")
	}
	return true, nil
}

// EnvironmentDigest verifies a managed venv's interpreter and installed RECORDs without running it.
func EnvironmentDigest(ctx context.Context, layout *config.Layout, dir string, excluded map[string][]string) (result string, err error) {
	return environmentDigestWithRecords(ctx, layout, dir, excluded, "")
}

func environmentDigestWithRecords(ctx context.Context, layout *config.Layout, dir string, excluded map[string][]string, digest string) (result string, err error) {
	root, err := resolveManagedPath(layout, dir)
	if err != nil {
		return "", err
	}
	lease, err := filesystem.PinManagedDirectory(ctx, layout, root)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()
	if runtime.GOOS == "linux" {
		alias := filepath.Join(root, "lib64")
		info, err := os.Lstat(alias)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			target, resolveErr := filepath.EvalSymlinks(alias)
			canonical, rootErr := filepath.EvalSymlinks(root)
			if resolveErr != nil || rootErr != nil || target != filepath.Join(canonical, "lib") {
				return "", errors.New("lib64 link must target the managed venv's lib")
			}
		}
	}
	python, err := managedVenvInterpreter(layout, root)
	if err != nil {
		return "", err
	}
	cfg, err := readManagedRegularFile(filepath.Join(root, "pyvenv.cfg"), 4096)
	if err != nil {
		return "", err
	}
	var version PythonVersion
	for _, line := range strings.Split(string(cfg), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok && (strings.TrimSpace(key) == "version_info" || strings.TrimSpace(key) == "version") {
			version = parsePythonVersionLoose(strings.TrimSpace(value))
		}
	}
	if version.Major == 0 {
		return "", errors.New("missing Python version in pyvenv.cfg")
	}
	if digest == "" {
		var mismatches []string
		digest, _, mismatches, err = verifyInstalledEnvironment(ctx, root, SolverInput{ExcludedVersions: excluded}, resolvedTarget{pyVer: version}, markerEnvironment{}, nil, true, nil)
		if err != nil {
			return "", err
		}
		if len(mismatches) != 0 {
			return "", errors.New(strings.Join(mismatches, "; "))
		}
	}
	resolved, err := filepath.EvalSymlinks(python)
	if err != nil {
		return "", err
	}
	exeHash, _, err := hashFileBase64URL(resolved)
	if err != nil {
		return "", err
	}
	marked, err := HasManagedPluginsMarker(root)
	if err != nil {
		return "", err
	}
	return "sha256:" + sha256Hex([]byte(fmt.Sprintf("%s\n%s\n%s\n%t", digest, sha256Hex(cfg), exeHash, marked))), nil
}
