// Package oparchive manages the three user-data directories while Runtime holds the mutation lock.
package oparchive

import (
	"archive/zip"
	"compress/flate"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"golang.org/x/text/cases"
)

var directories = []string{"config", "data", "history"}
var sha256Tag = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

type Record struct {
	Lifecycle                       bool     `json:"lifecycle,omitempty"`
	PostDigest                      string   `json:"postDigest,omitempty"`
	Executor                        string   `json:"executor"`
	BackupID                        string   `json:"backupId"`
	ArchivePath                     string   `json:"archivePath"`
	ArchiveSHA256                   string   `json:"archiveSha256"`
	Directories                     []string `json:"directories"`
	CompletedAt                     string   `json:"completedAt"`
	VerifiedAtStop                  string   `json:"verifiedAtStop"`
	RestoreRequiredBeforeConfigLoad bool     `json:"restoreRequiredBeforeConfigLoad"`
}

func archiveName(id string) string { return "backup/AUTO-MAS-op-" + id + ".zip" }

func checkNoLinkAncestors(target string) error {
	cur := filepath.Clean(target)
	if runtime.GOOS == "darwin" {
		canonical, err := filesystem.Canonicalize(cur)
		if err != nil {
			return err
		}
		cur = canonical.String()
	}
	for {
		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return errors.New("linked data root")
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func archiveDir(root, id string, create bool) (string, error) {
	if !protocol.ValidOperationID(id) || !filepath.IsAbs(root) {
		return "", errors.New("invalid operation ID or data root")
	}
	if err := checkNoLinkAncestors(root); err != nil {
		return "", err
	}
	dir := filepath.Join(root, "backup")
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("backup path is not a directory")
	}
	return dir, nil
}

func digest(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

func validName(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:<>\x22|?*") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if !filepath.IsLocal(part) || windowsDevice(part) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return slices.Contains(directories, parts[0])
}

// Archives can move between platforms; reject Win32 device aliases on every host.
func windowsDevice(part string) bool {
	name, _, _ := strings.Cut(strings.ToUpper(part), ".")
	name = strings.TrimRight(name, " ")
	switch name {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if strings.HasPrefix(name, "COM") || strings.HasPrefix(name, "LPT") {
		suffix := []rune(name[3:])
		return len(suffix) == 1 && strings.ContainsRune("123456789¹²³", suffix[0])
	}
	return false
}

// scan reads physical files, including SQLite sidecars, under the caller's exclusion of writers.
// Its sorted rows have the same encoding as the Python snapshot watermark.
func scan(ctx context.Context, root string, z *zip.Writer) (string, error) {
	rows := map[string]string{}
	for _, dir := range directories {
		err := filepath.WalkDir(filepath.Join(root, dir), func(filename string, entry fs.DirEntry, err error) error {
			if cancelErr := ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			rel, relErr := filepath.Rel(root, filename)
			if relErr != nil {
				return relErr
			}
			name := filepath.ToSlash(rel)
			missing := name == dir && errors.Is(err, fs.ErrNotExist)
			if err != nil && !missing {
				return err
			}
			if !validName(name) {
				return fmt.Errorf("unsafe source name %q", name)
			}
			if missing || entry.IsDir() {
				rows[name] = name + "/\n"
				if z != nil {
					_, err := z.Create(name + "/")
					return err
				}
				return nil
			}
			if !entry.Type().IsRegular() || name == dir {
				return fmt.Errorf("unexpected source type %q", name)
			}
			f, err := os.Open(filepath.Join(root, filepath.FromSlash(name)))
			if err != nil {
				return err
			}
			defer f.Close()
			h := sha256.New()
			var out io.Writer = h
			if z != nil {
				info, err := f.Stat()
				if err != nil {
					return err
				}
				header := &zip.FileHeader{Name: name, Method: zip.Deflate}
				header.SetMode(info.Mode().Perm())
				w, err := z.CreateHeader(header)
				if err != nil {
					return err
				}
				out = io.MultiWriter(h, w)
			}
			if _, err := io.Copy(out, f); err != nil {
				return err
			}
			rows[name] = fmt.Sprintf("%s\x00%x\n", name, h.Sum(nil))
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	names := make([]string, 0, len(rows))
	for name := range rows {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		io.WriteString(h, rows[name])
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

// validateEntries 在读取或解压内容之前校验整个归档命名空间。
func validateEntries(z *zip.Reader) error {
	seen := map[string]bool{}
	folded := map[string]bool{}
	for _, f := range z.File {
		n := strings.TrimSuffix(f.Name, "/")
		dir := strings.HasSuffix(f.Name, "/")
		key := cases.Fold().String(n)
		mode := f.Mode()
		validType := mode.Type() == 0 && !dir || mode.Type() == fs.ModeDir && dir && f.UncompressedSize64 == 0
		if !validName(n) || folded[key] || !validType {
			return fmt.Errorf("unsafe or duplicate archive entry %q", f.Name)
		}
		seen[n] = dir
		folded[key] = true
	}
	for _, root := range directories {
		if !seen[root] {
			return fmt.Errorf("missing archive root %s", root)
		}
	}
	for n := range seen {
		if p := path.Dir(n); p != "." && !seen[p] {
			return fmt.Errorf("missing archive parent %s", p)
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			base, ok := strings.CutSuffix(n, suffix)
			if !ok || !(strings.HasSuffix(base, ".db") || strings.HasSuffix(base, ".sqlite") || strings.HasSuffix(base, ".sqlite3")) {
				continue
			}
			if dir, found := seen[base]; !found || dir {
				return fmt.Errorf("orphaned database sidecar %q", n)
			}
		}
	}
	return nil
}

func visit(z *zip.Reader, dest string) error {
	if err := validateEntries(z); err != nil {
		return err
	}
	for _, f := range z.File {
		n := filepath.Join(dest, filepath.FromSlash(f.Name))
		if f.Mode().IsDir() {
			if dest != "" {
				if err := os.MkdirAll(n, 0700); err != nil {
					return err
				}
			}
			continue
		}
		if err := consume(f, n, dest != ""); err != nil {
			return err
		}
	}
	return nil
}

func consume(f *zip.File, name string, extract bool) error {
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	if extract {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		w, err := os.OpenFile(name, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600|f.Mode().Perm()&0111)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, r)
		if err == nil {
			err = w.Sync()
		}
		return errors.Join(err, w.Close())
	}
	_, err = io.Copy(io.Discard, r)
	return err
}

func inspect(filename, want, dest string) (sum, comment string, err error) {
	return checkArchive(filename, want, func(z *zip.Reader) error { return visit(z, dest) })
}

// 归档哈希和目录校验使用同一个打开的文件。历史备份筛选和实际还原还会逐项读出内容。
func checkArchive(filename, want string, check func(*zip.Reader) error) (sum, comment string, err error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", errors.New("archive is not a regular file")
	}
	f, err := os.Open(filename)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return "", "", err
	}
	sum, err = digest(f)
	if err != nil {
		return "", "", err
	}
	if want != "" && want != sum {
		return "", "", errors.New("archive SHA-256 mismatch")
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return "", "", err
	}
	return sum, z.Comment, check(z)
}

func checkRecord(id string, r Record) error {
	if r.BackupID != id || r.ArchivePath != archiveName(id) || !sha256Tag.MatchString(r.ArchiveSHA256) || !slices.Equal(r.Directories, directories) {
		return errors.New("backup does not identify the operation archive")
	}
	if r.Lifecycle && (r.Executor != "python_online" || r.VerifiedAtStop == "rebacked_up" || !r.RestoreRequiredBeforeConfigLoad || (r.VerifiedAtStop != "pending" && !sha256Tag.MatchString(r.PostDigest))) || !r.Lifecycle && r.PostDigest != "" {
		return errors.New("invalid lifecycle archive checkpoint")
	}
	switch r.Executor {
	case "python_online":
		if !slices.Contains([]string{"pending", "reused", "rebacked_up"}, r.VerifiedAtStop) {
			return errors.New("invalid online backup checkpoint")
		}
	case "runtime_startup":
		if r.VerifiedAtStop != "created_quiescent" {
			return errors.New("invalid startup backup checkpoint")
		}
	default:
		return errors.New("invalid backup executor")
	}
	if _, err := time.Parse(time.RFC3339Nano, r.CompletedAt); err != nil {
		return fmt.Errorf("invalid backup completion time: %w", err)
	}
	return nil
}

func Verify(root, id string, r Record) error {
	return verify(root, id, r, func(z *zip.Reader) error { return visit(z, "") })
}

// VerifyRecovery 在旧环境移动之前核验同批归档和解压所需空间。
func VerifyRecovery(ctx context.Context, root, id string, r Record) error {
	return verify(root, id, r, func(z *zip.Reader) error {
		if err := checkRestoreSpace(ctx, root, z); err != nil {
			return err
		}
		return visit(z, "")
	})
}

func verify(root, id string, r Record, check func(*zip.Reader) error) error {
	if _, err := archiveDir(root, id, false); err != nil {
		return err
	}
	if err := checkRecord(id, r); err != nil {
		return err
	}
	_, _, err := checkArchive(filepath.Join(root, r.ArchivePath), r.ArchiveSHA256, check)
	return err
}

var ErrSourceChanged = errors.New("source changed after backup verification")

// VerifyAtStop closes the interval between backup-quiescent and swap.
func VerifyAtStop(ctx context.Context, root, id string, r Record) error {
	if _, err := archiveDir(root, id, false); err != nil {
		return err
	}
	if err := checkRecord(id, r); err != nil {
		return err
	}
	if r.VerifiedAtStop == "pending" {
		return errors.New("backup has not been verified at stop")
	}
	// 停稳备份由本进程写出并记录 SHA-256，复用的在线备份已经逐项读过。
	// 复核相同字节、目录结构与三目录水位即可，无需再次解压到空设备。
	_, watermark, err := checkArchive(filepath.Join(root, r.ArchivePath), r.ArchiveSHA256, func(z *zip.Reader) error {
		if err := validateEntries(z); err != nil {
			return err
		}
		return checkRestoreSpace(ctx, root, z)
	})
	if err != nil {
		return err
	}
	current, err := scan(ctx, root, nil)
	if err != nil {
		return err
	}
	if r.Lifecycle {
		watermark = r.PostDigest
	}
	if current != watermark {
		return ErrSourceChanged
	}
	return nil
}

func Backup(ctx context.Context, root, id string, online *Record) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	dir, err := archiveDir(root, id, true)
	if err != nil {
		return Record{}, err
	}
	result := Record{Executor: "runtime_startup", BackupID: id, ArchivePath: archiveName(id), Directories: slices.Clone(directories), VerifiedAtStop: "created_quiescent", RestoreRequiredBeforeConfigLoad: true}
	dest := filepath.Join(root, result.ArchivePath)
	if online != nil {
		if err := checkRecord(id, *online); err != nil {
			return Record{}, err
		}
		if online.Executor != "python_online" {
			return Record{}, errors.New("invalid online executor")
		}
		result = *online
		// 执行后的变更只能与旧端最后刷盘的清单比较，禁止重备覆盖原归档。
		if result.Lifecycle {
			result.VerifiedAtStop = "reused"
			if err := VerifyAtStop(ctx, root, id, result); err != nil {
				return Record{}, err
			}
			return result, nil
		}
		_, watermark, err := inspect(dest, online.ArchiveSHA256, "")
		if err == nil && watermark != "" {
			current, err := scan(ctx, root, nil)
			if err != nil {
				return Record{}, err
			}
			if current == watermark {
				if result.VerifiedAtStop != "rebacked_up" {
					result.VerifiedAtStop = "reused"
				}
				return result, nil
			}
		}
		result.VerifiedAtStop = "rebacked_up"
	}
	if err := checkBackupSpace(ctx, root); err != nil {
		return Record{}, err
	}
	tmp, err := os.CreateTemp(dir, ".operation-*.zip")
	if err != nil {
		return Record{}, err
	}
	defer os.Remove(tmp.Name())
	archiveHash := sha256.New()
	z := zip.NewWriter(io.MultiWriter(tmp, archiveHash))
	z.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, flate.BestSpeed) })
	captured, err := scan(ctx, root, z)
	if err == nil {
		err = z.SetComment(captured)
	}
	err = errors.Join(err, z.Close(), tmp.Sync(), tmp.Close())
	if err != nil {
		return Record{}, err
	}
	current, err := scan(ctx, root, nil)
	if err != nil {
		return Record{}, err
	}
	if current != captured {
		return Record{}, errors.New("source changed during quiescent backup")
	}
	// 发布前仍检查目录、重名和数据库伴随文件。换入前 VerifyAtStop 复核原字节的 SHA-256。
	archive, err := zip.OpenReader(tmp.Name())
	if err != nil {
		return Record{}, err
	}
	if err = errors.Join(validateEntries(&archive.Reader), archive.Close()); err != nil {
		return Record{}, err
	}
	result.ArchiveSHA256 = fmt.Sprintf("sha256:%x", archiveHash.Sum(nil))
	// After publishing the replacement archive, report its checkpoint even if a cancel races the rename.
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	if err = os.Rename(tmp.Name(), dest); err != nil {
		return Record{}, err
	}
	if online == nil {
		result.CompletedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return result, nil
}
