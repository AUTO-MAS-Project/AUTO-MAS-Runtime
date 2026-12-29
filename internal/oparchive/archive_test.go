package oparchive

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

const operationID = "01K9T1B000A1B2C3D4E5F6G7H8"

type restoreAudit []filesystem.DeleteAuditRecord

func (a *restoreAudit) RecordDeletion(_ context.Context, record filesystem.DeleteAuditRecord) error {
	*a = append(*a, record)
	return nil
}

func restoreLayout(t *testing.T, root string) *config.Layout {
	t.Helper()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func testRestoreWorkspace(t *testing.T, root string, audit *restoreAudit) restoreWorkspace {
	t.Helper()
	op, err := filesystem.New(t.Context(), restoreLayout(t, t.TempDir()), audit)
	if err != nil {
		t.Fatal(err)
	}
	return restoreWorkspace{restoreLayout(t, root), op, operationID}
}

func writeFile(t *testing.T, root, name, value string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestQuiescentBackup_ChangesAfterOnlineSnapshot(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"data/data.db", "data/data.db-wal", "data/data.db-shm", "config/frontend_config.json", "history/photos/attachment"} {
		writeFile(t, root, file, "before")
	}
	if err := os.Mkdir(filepath.Join(root, "history/empty"), 0700); err != nil {
		t.Fatal(err)
	}
	online, err := Backup(t.Context(), root, operationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "history/photos/attachment", "keep")
	online.Executor = "python_online"
	online.VerifiedAtStop = "pending"
	reused, err := Backup(t.Context(), root, operationID, &online)
	if err != nil || reused.VerifiedAtStop != "reused" || reused.ArchiveSHA256 != online.ArchiveSHA256 {
		t.Fatalf("unchanged backup = %+v, %v", reused, err)
	}
	latest := map[string]string{"data/data.db-wal": "committed pages", "config/frontend_config.json": "last close", "data/history.db": "new index"}
	for name, content := range latest {
		writeFile(t, root, name, content)
	}
	if err := VerifyAtStop(t.Context(), root, operationID, reused); err == nil {
		t.Fatal("accepted stale batch")
	}
	refreshed, err := Backup(t.Context(), root, operationID, &online)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.VerifiedAtStop != "rebacked_up" || refreshed.CompletedAt != online.CompletedAt || refreshed.ArchiveSHA256 == online.ArchiveSHA256 {
		t.Fatalf("unexpected rebackup: %+v", refreshed)
	}
	if err := VerifyAtStop(t.Context(), root, operationID, refreshed); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "data/migrated", "discard")
	for name := range latest {
		writeFile(t, root, name, "partial migration")
	}
	var audit restoreAudit
	if err := Restore(t.Context(), restoreLayout(t, t.TempDir()), root, operationID, refreshed, &audit); err != nil {
		t.Fatal(err)
	}
	if len(audit) != 4 {
		t.Fatalf("restore audit = %+v, want two started/finished pairs", audit)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	for i, pattern := range []string{".operation-displaced-*", ".operation-restore-*"} {
		started, finished := audit[2*i], audit[2*i+1]
		parentInfo, statErr := os.Stat(filepath.Dir(started.Target))
		if ok, _ := filepath.Match(pattern, filepath.Base(started.Target)); !ok ||
			statErr != nil || !os.SameFile(rootInfo, parentInfo) || started.OperationID != operationID ||
			started.Kind != filesystem.DeleteOperationRestore || started.Phase != filesystem.DeleteAuditStarted ||
			finished.Target != started.Target || finished.Phase != filesystem.DeleteAuditFinished || !finished.Removed {
			t.Fatalf("unexpected restore audit: %+v / %+v", started, finished)
		}
	}
	for name, value := range latest {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(b) != value {
			t.Fatalf("restored %s = %q, %v", name, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "data/migrated")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("migration residue: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "history/photos/attachment")); err != nil || string(b) != "keep" {
		t.Fatalf("history changed: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(root, "history/empty")); err != nil {
		t.Fatal(err)
	}
}

func TestRestore_RejectsInvalidArchiveBeforeSwitch(t *testing.T) {
	for _, extra := range []string{"../escape", "data/../escape", "DATA/a", "config/a", "config/A", "data/link", "data/stream:name", "data/CON", "config/shadow/file", "zip-truncated", "sha-mismatch"} {
		t.Run(extra, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "config/a", "live")
			r, err := Backup(t.Context(), root, operationID, nil)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(root, r.ArchivePath)
			f, err := os.Create(file)
			if err != nil {
				t.Fatal(err)
			}
			z := zip.NewWriter(f)
			for _, name := range []string{"config/", "data/", "config/a", extra} {
				hdr := zip.FileHeader{Name: name}
				if name == "data/link" {
					hdr.SetMode(os.ModeSymlink | 0777)
				}
				w, err := z.CreateHeader(&hdr)
				if err != nil {
					t.Fatal(err)
				}
				if name == extra {
					if _, err := w.Write([]byte("bad")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := errors.Join(z.Close(), f.Close()); err != nil {
				t.Fatal(err)
			}
			if extra == "zip-truncated" {
				if err := os.Truncate(file, 30); err != nil {
					t.Fatal(err)
				}
			}
			f, err = os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			if extra != "sha-mismatch" {
				r.ArchiveSHA256, err = digest(f)
				if err != nil {
					t.Fatal(err)
				}
			}
			f.Close()
			if err := VerifyAtStop(t.Context(), root, operationID, r); err == nil || errors.Is(err, ErrSourceChanged) {
				t.Fatalf("accepted corrupt archive or treated it as dirty data: %v", err)
			}
			var audit restoreAudit
			if err := Restore(t.Context(), restoreLayout(t, t.TempDir()), root, operationID, r, &audit); err == nil {
				t.Fatal("accepted invalid archive")
			}
			b, err := os.ReadFile(filepath.Join(root, "config/a"))
			if err != nil || string(b) != "live" {
				t.Fatalf("modified original: %s %v", b, err)
			}
		})
	}
}
func TestInstall_SecondDirectoryFailureIsRetryable(t *testing.T) {
	root := t.TempDir()
	var audit restoreAudit
	workspace := testRestoreWorkspace(t, root, &audit)
	staged := t.TempDir()
	for _, d := range directories {
		writeFile(t, root, d+"/original", "before")
		writeFile(t, staged, d+"/restored", "after")
	}
	fault := errors.New("injected second directory sharing violation")
	err := workspace.install(t.Context(), staged, directories, func(a, b string) error {
		if a == filepath.Join(staged, "data") {
			return fault
		}
		return os.Rename(a, b)
	})
	if !errors.Is(err, fault) {
		t.Fatalf("got %v, want injected failure", err)
	}
	for _, d := range directories {
		if _, err := os.Stat(filepath.Join(root, d, "original")); err != nil {
			t.Fatal(err)
		}
	}
	if err := workspace.install(t.Context(), staged, directories, os.Rename); err != nil {
		t.Fatal(err)
	}
	for _, d := range directories {
		if _, err := os.Stat(filepath.Join(root, d, "restored")); err != nil {
			t.Fatal(err)
		}
	}
}

// 普通 Windows 账号可能没有创建符号链接的权限，此时用目录联接验证替换后的路径不会被清理。
func replaceWithDirectoryLink(t *testing.T, target, link string) {
	t.Helper()
	const privilegeNotHeld = syscall.Errno(1314) // Windows ERROR_PRIVILEGE_NOT_HELD
	if err := os.Symlink(target, link); err == nil {
		return
	} else if runtime.GOOS != "windows" || !errors.Is(err, privilegeNotHeld) {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "pwsh", "-NoProfile", "-NonInteractive", "-Command",
		`New-Item -ItemType Junction -Path $env:MAS_TEST_LINK -Target $env:MAS_TEST_TARGET -ErrorAction Stop | Out-Null`)
	cmd.Env = append(os.Environ(), "MAS_TEST_LINK="+link, "MAS_TEST_TARGET="+target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v: %s", err, out)
	}
}

func TestRestoreCleanup_RejectsReplacedDirectories(t *testing.T) {
	for _, prefix := range []string{".operation-restore-", ".operation-displaced-"} {
		for _, kind := range []string{"directory", "symlink"} {
			t.Run(prefix+kind, func(t *testing.T) {
				root := t.TempDir()
				var audit restoreAudit
				workspace := testRestoreWorkspace(t, root, &audit)
				dir, clean, err := workspace.temporaryDirectory(t.Context(), prefix+operationID+"-")
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, dir, "original", "preserve")
				if err := os.Rename(dir, dir+"-moved"); err != nil {
					t.Fatal(err)
				}
				if kind == "symlink" {
					replaceWithDirectoryLink(t, dir+"-moved", dir)
				} else {
					writeFile(t, dir, "replacement", "preserve")
				}
				if err := clean(); err == nil || (kind == "directory" && !errors.Is(err, filesystem.ErrIdentityChanged)) {
					t.Fatalf("cleanup error = %v, want identity or link rejection", err)
				}
				if _, err := os.Lstat(dir); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(dir+"-moved", "original")); err != nil {
					t.Fatal(err)
				}
				if len(audit) != 0 {
					t.Fatalf("replacement was authorized for deletion: %+v", audit)
				}
			})
		}
	}
}

func TestQuiescentBackup_RejectsOrphanedWAL(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "data/data.db-wal", "unpaired")
	if _, err := Backup(t.Context(), root, operationID, nil); err == nil {
		t.Fatal("published an orphaned WAL")
	}
	if _, err := os.Stat(filepath.Join(root, archiveName(operationID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published path: %v", err)
	}
}

func TestLifecycleBackupRetainsPreChangePoint(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "config/entry.yaml", "before")
	before, err := Backup(t.Context(), root, operationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	before.Executor = "python_online"
	before.VerifiedAtStop = "pending"
	before.Lifecycle = true
	writeFile(t, root, "config/entry.yaml", "after")
	if _, err = Backup(t.Context(), root, operationID, &before); err == nil {
		t.Fatal("accepted absent final evidence")
	}
	before.PostDigest, err = scan(t.Context(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	checked, err := Backup(t.Context(), root, operationID, &before)
	if err != nil || checked.ArchiveSHA256 != before.ArchiveSHA256 || checked.VerifiedAtStop != "reused" {
		t.Fatalf("overwritten backup: %+v %v", checked, err)
	}
	if err = VerifyAtStop(t.Context(), root, operationID, checked); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "config/entry.yaml", "unexpected")
	if err = VerifyAtStop(t.Context(), root, operationID, checked); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("late write: %v", err)
	}
	var audit restoreAudit
	if err = Restore(t.Context(), restoreLayout(t, t.TempDir()), root, operationID, checked, &audit); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "config", "entry.yaml"))
	if err != nil || string(got) != "before" {
		t.Fatalf("restored %q, %v", got, err)
	}
}

func TestOperationSpace(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "data/image.png", "full")
	r, err := Backup(t.Context(), root, operationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "data/image.png", "live")
	original := diskFree
	t.Cleanup(func() { diskFree = original })
	diskFree = func(context.Context, string) (uint64, error) { return 1, nil }
	_, err = Backup(t.Context(), root, operationID, nil)
	if !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("backup: %v", err)
	}
	if err := Verify(t.Context(), root, operationID, r); err != nil {
		t.Fatal(err)
	}
	layout := restoreLayout(t, root)
	if err := Restore(t.Context(), layout, root, operationID, r, &restoreAudit{}); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("restore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "data/image.png")); err != nil || string(b) != "live" {
		t.Fatalf("live data changed: %q %v", b, err)
	}
	if err := VerifyRecovery(t.Context(), root, operationID, r); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("pre-move recovery check: %v", err)
	}
	diskFree = original
	if err := Restore(t.Context(), layout, root, operationID, r, &restoreAudit{}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "data/image.png")); err != nil || string(b) != "full" {
		t.Fatalf("recovery after freeing space: %q %v", b, err)
	}
}

func TestSourceRecheck(t *testing.T) {
	for _, change := range []string{"same-tick", "add", "delete", "replace", "stable", "redirect"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "data/assets/file", "one")
			dir := filepath.Join(root, "data/assets")
			p := filepath.Join(dir, "file")
			stamp := time.Unix(1700000000, 0)
			if err := os.Chtimes(p, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			snapshot := make(sourceSnapshot)
			z := zip.NewWriter(io.Discard)
			got, err := scanSource(t.Context(), root, z, snapshot, directories)
			if err != nil {
				t.Fatal(err)
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			rows := fmt.Sprintf("config/\ndata/\ndata/assets/\ndata/assets/file\x00%x\n", sha256.Sum256([]byte("one")))
			if want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(rows))); got != want {
				t.Fatalf("watermark = %s, want %s", got, want)
			}
			cutoff := stamp.Add(time.Second)
			switch change {
			case "same-tick":
				cutoff = stamp
				writeFile(t, root, "data/assets/file", "two")
				if err := os.Chtimes(p, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			case "add":
				if err := os.Mkdir(filepath.Join(dir, "added"), 0700); err != nil {
					t.Fatal(err)
				}
			case "delete":
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			case "replace", "redirect":
				old := filepath.Join(root, "old")
				if err := os.Rename(dir, old); err != nil {
					t.Fatal(err)
				}
				if change == "replace" {
					writeFile(t, root, "data/assets/file", "one")
				} else {
					replaceWithDirectoryLink(t, old, dir)
				}
			case "stable":
				// 已验证的旧条目不会重新读取内容或比较行摘要。
				item := snapshot["data/assets/file"]
				item.row = ""
				snapshot["data/assets/file"] = item
			}
			err = snapshot.recheck(t.Context(), root, cutoff, directories)
			if (err == nil) != (change == "stable") {
				t.Fatalf("recheck %s = %v", change, err)
			}
		})
	}
}

func TestOnlineUnsupportedMethod(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "data/file", "hello")
	r, err := Backup(t.Context(), root, operationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Executor = "python_online"
	r.VerifiedAtStop = "pending"
	watermark, err := scan(t.Context(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(root, r.ArchivePath))
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	z := zip.NewWriter(io.MultiWriter(file, hash))
	if err := z.SetComment(watermark); err != nil {
		t.Fatal(err)
	}
	for _, dir := range directories {
		if _, err := z.Create(dir + "/"); err != nil {
			t.Fatal(err)
		}
	}
	// ZIP 方法 12 为 BZIP2，标准库 archive/zip 未注册其解码器。
	if _, err := z.CreateRaw(&zip.FileHeader{Name: "data/file", Method: 12}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(z.Close(), file.Close()); err != nil {
		t.Fatal(err)
	}
	r.ArchiveSHA256 = fmt.Sprintf("sha256:%x", hash.Sum(nil))
	lifecycle := r
	lifecycle.Lifecycle = true
	lifecycle.PostDigest = watermark
	if _, err := Backup(t.Context(), root, operationID, &lifecycle); !errors.Is(err, zip.ErrAlgorithm) {
		t.Errorf("lifecycle: got %v, want unsupported compression", err)
	}
	fresh, err := Backup(t.Context(), root, operationID, &r)
	if err != nil || fresh.VerifiedAtStop != "rebacked_up" {
		t.Fatalf("legacy: got %s, %v, want rebacked_up", fresh.VerifiedAtStop, err)
	}
	if err := Verify(t.Context(), root, operationID, fresh); err != nil {
		t.Fatal(err)
	}
}

func TestRestore_LegacyDirectories(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "history/photo", "original")
	r, err := Backup(t.Context(), root, operationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(root, r.ArchivePath))
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	z := zip.NewWriter(io.MultiWriter(file, hash))
	_, err = scanSource(t.Context(), root, z, make(sourceSnapshot), legacyDirectories)
	if err := errors.Join(err, z.Close(), file.Close()); err != nil {
		t.Fatal(err)
	}
	r.ArchiveSHA256 = fmt.Sprintf("sha256:%x", hash.Sum(nil))
	if err := Verify(t.Context(), root, operationID, r); err == nil {
		t.Fatal("accepted undeclared history")
	}
	r.Directories = legacyDirectories
	writeFile(t, root, "history/photo", "changed")
	var audit restoreAudit
	if err := Restore(t.Context(), restoreLayout(t, t.TempDir()), root, operationID, r, &audit); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "history/photo")); err != nil || string(b) != "original" {
		t.Fatalf("legacy history: %q, %v", b, err)
	}
}

func TestLegacyScopeSurvivesCreationReuseAndRebackup(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "history/photo", "old")
	r, err := Backup(t.Context(), root, operationID, &Record{Executor: "runtime_startup", Directories: legacyDirectories})
	if err != nil || len(r.Directories) != 3 {
		t.Fatalf("created: %+v, %v", r, err)
	}
	r.Executor = "python_online"
	r.VerifiedAtStop = "pending"
	reused, err := Backup(t.Context(), root, operationID, &r)
	if err != nil || reused.VerifiedAtStop != "reused" || len(reused.Directories) != 3 {
		t.Fatalf("reuse: %+v, %v", reused, err)
	}
	writeFile(t, root, "history/photo", "new")
	fresh, err := Backup(t.Context(), root, operationID, &r)
	if err != nil || fresh.VerifiedAtStop != "rebacked_up" || len(fresh.Directories) != 3 {
		t.Fatalf("rebackup: %+v, %v", fresh, err)
	}
	if err := VerifyAtStop(t.Context(), root, operationID, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(t.Context(), root, operationID, &Record{Directories: []string{"config", "other"}}); err == nil {
		t.Fatal("accepted arbitrary root")
	}
}

func scan(ctx context.Context, root string, z *zip.Writer) (string, error) {
	return scanSource(ctx, root, z, make(sourceSnapshot), directories)
}
