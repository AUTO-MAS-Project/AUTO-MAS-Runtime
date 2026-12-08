package oparchive

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const operationID = "01K9T1B000A1B2C3D4E5F6G7H8"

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
	online, err := Backup(root, operationID, nil)
	if err != nil {
		t.Fatal(err)
	}
	online.Executor = "python_online"
	online.VerifiedAtStop = "pending"
	reused, err := Backup(root, operationID, &online)
	if err != nil || reused.VerifiedAtStop != "reused" || reused.ArchiveSHA256 != online.ArchiveSHA256 {
		t.Fatalf("unchanged backup = %+v, %v", reused, err)
	}
	latest := map[string]string{"data/data.db-wal": "committed pages", "config/frontend_config.json": "last close", "history/photos/new": "new attachment"}
	for name, content := range latest {
		writeFile(t, root, name, content)
	}
	if err := VerifyAtStop(root, operationID, reused); err == nil {
		t.Fatal("accepted stale batch")
	}
	refreshed, err := Backup(root, operationID, &online)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.VerifiedAtStop != "rebacked_up" || refreshed.CompletedAt != online.CompletedAt || refreshed.ArchiveSHA256 == online.ArchiveSHA256 {
		t.Fatalf("unexpected rebackup: %+v", refreshed)
	}
	if err := VerifyAtStop(root, operationID, refreshed); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "data/migrated", "discard")
	for name := range latest {
		writeFile(t, root, name, "partial migration")
	}
	if err := Restore(root, operationID, refreshed); err != nil {
		t.Fatal(err)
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
	if _, err := os.Stat(filepath.Join(root, "history/empty")); err != nil {
		t.Fatal(err)
	}
}

func TestRestore_RejectsInvalidArchiveBeforeSwitch(t *testing.T) {
	for _, extra := range []string{"../escape", "data/../escape", "DATA/a", "config/a", "config/A", "data/link", "data/stream:name", "data/CON", "config/shadow/file", "zip-truncated", "sha-mismatch"} {
		t.Run(extra, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "config/a", "live")
			r, err := Backup(root, operationID, nil)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(root, r.ArchivePath)
			f, err := os.Create(file)
			if err != nil {
				t.Fatal(err)
			}
			z := zip.NewWriter(f)
			for _, name := range []string{"config/", "data/", "history/", "config/a", extra} {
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
			if err := Restore(root, operationID, r); err == nil {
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
	staged := t.TempDir()
	for _, d := range directories {
		writeFile(t, root, d+"/original", "before")
		writeFile(t, staged, d+"/restored", "after")
	}
	fault := errors.New("injected second directory sharing violation")
	err := install(root, staged, func(a, b string) error {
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
	if err := install(root, staged, os.Rename); err != nil {
		t.Fatal(err)
	}
	for _, d := range directories {
		if _, err := os.Stat(filepath.Join(root, d, "restored")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQuiescentBackup_RejectsOrphanedWAL(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "data/data.db-wal", "unpaired")
	if _, err := Backup(root, operationID, nil); err == nil {
		t.Fatal("published an orphaned WAL")
	}
	if _, err := os.Stat(filepath.Join(root, archiveName(operationID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published path: %v", err)
	}
}
