package handoff

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/oparchive"
)

// 仅允许读取属性。若 swap 再次读取内容，Windows 会返回共享冲突。
func TestStopProof(t *testing.T) {
	if root := os.Getenv("TEST_STOP_PROOF_APP_ROOT"); root != "" {
		l, err := config.NewLayout(root, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Run(t.Context(), l, os.Getenv("TEST_STOP_PROOF_DATA_ROOT"), opID, "backup-quiescent", audit{}, nil, false); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, change := range []string{"reuse", "startup", "restart", "source", "archive", "missing", "record", "retry", "recent", "same-size"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t)
			for _, dir := range []string{"config", "history", "data"} {
				stamp := time.Unix(1600000000, 0)
				if err := os.Chtimes(filepath.Join(f.data, dir, "file"), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			release := HoldStopProof(f.l)
			defer func() { release() }()
			f.m.Stage = "backing_up"
			f.m.Backup.Executor = "python_online"
			f.m.Backup.VerifiedAtStop = "pending"
			if change == "recent" {
				stamp := time.Unix(2000000000, 0)
				if err := os.Chtimes(filepath.Join(f.data, "config/file"), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			if change == "startup" {
				f.m.Backup = oparchive.Record{}
			}
			if change == "reuse" {
				// 独立子进程完成停稳核验，退出后只有租约进程保留证据。
				b, err := json.Marshal(f.m)
				if err != nil {
					t.Fatal(err)
				}
				put(t, manifestPath(f.l), string(b))
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStopProof$")
				cmd.Env = append(os.Environ(), "TEST_STOP_PROOF_APP_ROOT="+f.l.AppRoot(), "TEST_STOP_PROOF_DATA_ROOT="+f.data)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("backup: %v %s", err, out)
				}
				f.m.Backup.VerifiedAtStop = "reused"
			} else {
				r := f.success(t, "backup-quiescent")
				f.m.Backup = r["backup"].(oparchive.Record)
			}
			f.m.Stage = "swapping"
			archive := filepath.Join(f.data, f.m.Backup.ArchivePath)
			source := filepath.Join(f.data, "config", "file")
			switch change {
			case "restart":
				release()
				release = HoldStopProof(f.l)
			case "source":
				put(t, source, "edited")
			case "same-size":
				put(t, source, "edited")
				stamp := time.Unix(1600000000, 0)
				if err := os.Chtimes(source, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			case "archive":
				put(t, archive, "bad")
			case "record":
				f.m.Backup.ArchiveSHA256 = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
			case "missing":
				release()
				release = func() {}
			case "retry":
				put(t, source, "edited")
				_, err := f.run(t, "swap")
				requireCode(t, err, "BACKUP_INVALID_BEFORE_SWAP")
				put(t, source, "config")
			}
			if change == "reuse" || change == "startup" || change == "recent" || change == "restart" || change == "missing" || change == "retry" {
				name, err := windows.UTF16PtrFromString(source)
				if err != nil {
					t.Fatal(err)
				}
				h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer windows.CloseHandle(h)
			}
			_, err := f.run(t, "swap")
			if change == "reuse" || change == "startup" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				requireCode(t, err, "BACKUP_INVALID_BEFORE_SWAP")
				checkText(t, filepath.Join(f.l.VenvDir(), "version"), "old")
			}
		})
	}
}
