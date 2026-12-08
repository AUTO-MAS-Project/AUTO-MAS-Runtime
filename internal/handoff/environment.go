package handoff

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/go-git/go-git/v5"
)

// EnvironmentDigest includes directory boundaries, names and file bytes in WalkDir lexical order.
func EnvironmentDigest(root string) (string, error) {
	sum := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			target, err := validateVenvSymlink(root, path, rel)
			if err != nil {
				return err
			}
			fmt.Fprintf(sum, "L%d:%s->%d:%s", len(name), name, len(target), target)
			return nil
		}
		if d.IsDir() {
			fmt.Fprintf(sum, "D%d:%s", len(name), name)
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unsupported environment entry %s", name)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, readErr := io.Copy(hash, f)
		if err = errors.Join(readErr, f.Close()); err != nil {
			return err
		}
		fmt.Fprintf(sum, "F%d:%s%x", len(name), name, hash.Sum(nil))
		return nil
	})
	return "sha256:" + hex.EncodeToString(sum.Sum(nil)), err
}

var interpreterLink = regexp.MustCompile(`^python(?:[0-9]+(?:\.[0-9]+)*)?t?$`)

func validateVenvSymlink(root, path, rel string) (string, error) {
	if runtime.GOOS == "windows" || filepath.Dir(rel) != "bin" ||
		!interpreterLink.MatchString(filepath.Base(rel)) || filepath.Join(root, rel) != filepath.Clean(path) {
		return "", fmt.Errorf("unsupported environment symlink or reparse point %s", rel)
	}
	target, err := os.Readlink(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("environment symlink %s does not resolve to a regular file", rel)
	}
	return target, nil
}

var packageSeparator = regexp.MustCompile("[-_.]+")

// T02 serializes packaging.version.Version values. Accept that normalized spelling
// at this boundary; equivalent release segments compare with zero padding and
// a public != constraint also excludes local builds of that public version.
var normalizedVersion = regexp.MustCompile(`^(?:([1-9][0-9]*)!)?((?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*))*)((?:(?:a|b|rc)(?:0|[1-9][0-9]*))?(?:\.post(?:0|[1-9][0-9]*))?(?:\.dev(?:0|[1-9][0-9]*))?)(?:\+([a-z0-9]+(?:\.[a-z0-9]+)*))?$`)

func matchesExcluded(version, excluded string) (bool, error) {
	installed, banned := normalizedVersion.FindStringSubmatch(version), normalizedVersion.FindStringSubmatch(excluded)
	if installed == nil || banned == nil {
		return false, errors.New("cannot verify noncanonical distribution version")
	}
	release := func(s string) string {
		for strings.HasSuffix(s, ".0") {
			s = strings.TrimSuffix(s, ".0")
		}
		return s
	}
	for _, local := range []string{installed[4], banned[4]} {
		for _, part := range strings.Split(local, ".") {
			if len(part) > 1 && part[0] == '0' && strings.Trim(part, "0123456789") == "" {
				return false, errors.New("noncanonical local distribution version")
			}
		}
	}
	return installed[1] == banned[1] && release(installed[2]) == release(banned[2]) && installed[3] == banned[3] && (banned[4] == "" || banned[4] == installed[4]), nil
}

func checkVersions(root string, excluded map[string][]string) error {
	if len(excluded) == 0 {
		return nil
	}
	normalized := map[string][]string{}
	for name, versions := range excluded {
		key := packageSeparator.ReplaceAllString(strings.ToLower(name), "-")
		normalized[key] = append(normalized[key], versions...)
	}
	found := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			_, err = validateVenvSymlink(root, path, rel)
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return fmt.Errorf("unsupported environment entry %s", path)
		}
		if !d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".dist-info") {
			return nil
		}
		metadata := filepath.Join(path, "METADATA")
		info, err := os.Lstat(metadata)
		if err != nil {
			return err
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			rel, err := filepath.Rel(root, metadata)
			if err != nil {
				return err
			}
			_, err = validateVenvSymlink(root, metadata, rel)
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("distribution metadata %s is not a regular file", metadata)
		}
		f, err := os.Open(metadata)
		if err != nil {
			return err
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		var name, version string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				break
			}
			if k, v, ok := strings.Cut(line, ":"); ok {
				switch strings.ToLower(k) {
				case "name":
					name = strings.TrimSpace(v)
				case "version":
					version = strings.TrimSpace(v)
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		if name == "" || version == "" {
			return errors.New("invalid distribution metadata")
		}
		found = true
		for _, revoked := range normalized[packageSeparator.ReplaceAllString(strings.ToLower(name), "-")] {
			match, err := matchesExcluded(version, revoked)
			if err != nil {
				return err
			}
			if match {
				return fail("VERSION_REVOKED", false, fmt.Errorf("%s==%s", name, version))
			}
		}
		return nil
	})
	if err == nil && !found {
		return errors.New("cannot verify installed packages")
	}
	return err
}

type component struct {
	active, candidate, previous, oldID, newID string
	repo                                      bool
}
type move struct {
	src, dst string
	identity *filesystem.DirectoryIdentity
}

func (c component) check(path, want string, excluded map[string][]string) error {
	if want == "" {
		return errors.New("missing component identity")
	}
	if c.repo {
		r, err := git.PlainOpen(path)
		if err != nil {
			return err
		}
		head, err := r.Head()
		if err != nil {
			return err
		}
		if head.Hash().String() != want {
			return errors.New("source commit mismatch")
		}
		work, err := r.Worktree()
		if err != nil {
			return err
		}
		st, err := work.Status()
		if err != nil {
			return err
		}
		if !st.IsClean() {
			return errors.New("source checkout modified")
		}
		return nil
	}
	got, err := EnvironmentDigest(path)
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("environment digest mismatch")
	}
	return checkVersions(path, excluded)
}

// Plan every component before moving either member of a hot-update pair.
func (c component) plan(ctx context.Context, l *config.Layout, first, rollback bool, excluded map[string][]string, checkCandidate func(string) error) ([]move, error) {
	var moves []move
	active, err := filesystem.InspectManagedDirectory(ctx, l, c.active)
	if err != nil {
		return nil, err
	}
	cand, err := filesystem.InspectManagedDirectory(ctx, l, c.candidate)
	if err != nil {
		return nil, err
	}
	prev, err := filesystem.InspectManagedDirectory(ctx, l, c.previous)
	if err != nil {
		return nil, err
	}
	if rollback {
		if !prev.Exists {
			if !active.Exists || !cand.Exists {
				return nil, errors.New("rollback baseline missing")
			}
			return nil, c.check(c.active, c.oldID, excluded)
		}
		if err := c.check(c.previous, c.oldID, excluded); err != nil {
			return nil, err
		}
		if active.Exists {
			if cand.Exists {
				return nil, errors.New("ambiguous rollback target")
			}
			moves = append(moves, move{c.active, c.candidate, active.Identity})
		}
		return append(moves, move{c.previous, c.active, prev.Identity}), nil
	}
	if !cand.Exists {
		if !active.Exists || prev.Exists == first {
			return nil, errors.New("incomplete swap")
		}
		if prev.Exists {
			if err := c.check(c.previous, c.oldID, nil); err != nil {
				return nil, err
			}
		}
		return nil, checkCandidate(c.active)
	}
	if err := checkCandidate(c.candidate); err != nil {
		return nil, err
	}
	if active.Exists {
		if prev.Exists || first {
			return nil, errors.New("unexpected active or previous environment")
		}
		if err := c.check(c.active, c.oldID, nil); err != nil {
			return nil, err
		}
		moves = append(moves, move{c.active, c.previous, active.Identity})
	} else if prev.Exists {
		if first {
			return nil, errors.New("first run has a previous environment")
		}
		if err := c.check(c.previous, c.oldID, nil); err != nil {
			return nil, err
		}
	} else if !first {
		return nil, errors.New("baseline missing")
	}
	return append(moves, move{c.candidate, c.active, cand.Identity}), nil
}
