//go:build linux

package lock_test

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
)

func TestPOSIXLock_Conflict(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	a, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	b, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	}()
	result, err := a.AcquireBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.AcquireMutation(t.Context()); err == nil {
		t.Fatal("got mutation alongside backend, want conflict")
	}
	staged, err := b.AcquireStaging(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = staged.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	if err = result.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	result, err = b.AcquireMutation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = result.Lease().Close(); err != nil {
		t.Fatal(err)
	}
}
func TestPOSIXLock_RejectReplacement(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	a, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	held, err := a.AcquireBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// 同名文件替换无法替换根 inode 上的租约协调锚点。
	path := filepath.Join(root, "backend.lock")
	if err = os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	b, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err = b.AcquireBackend(t.Context()); err == nil {
		t.Fatal("got second backend lease after replacement, want conflict")
	}
	if err = held.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	result, err := b.AcquireBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = result.Lease().Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPOSIXLock_RejectSecondLeaseOnSameSet(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	set, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	held, err := set.AcquireBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = set.AcquireStaging(t.Context()); err == nil {
		t.Fatal("got second lease on same set, want conflict")
	}
	if err = set.Close(); err != nil {
		t.Fatal(err)
	}
	if err = held.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	other, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	result, err := other.AcquireBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = result.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	if err = other.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPOSIXLock_ExitHelper(t *testing.T) {
	if os.Getenv("M11_LOCK_HELPER_ROOT") == "" {
		return
	}
	root := os.Getenv("M11_LOCK_HELPER_ROOT")
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	set, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = set.AcquireBackend(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 故意不 Close，进程退出后由下一实例基于内核身份恢复残留元数据。
	fmt.Println("ready")
}
func TestPOSIXLock_ProcessDeathRecoversLease(t *testing.T) {
	root := t.TempDir()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPOSIXLock_ExitHelper$")
	command.Env = append(os.Environ(), "M11_LOCK_HELPER_ROOT="+root)
	if output, err := command.CombinedOutput(); err != nil || !strings.Contains(string(output), "ready") {
		t.Fatalf("helper %v %s", err, output)
	}
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	set, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	result, err := set.AcquireBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !result.Recovered() {
		t.Fatal("got fresh lease, want dead owner recovery")
	}
	if err = result.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	if err = set.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxLock_RejectsUnsupportedFilesystem(t *testing.T) {
	layout, err := config.NewLayout("/proc", "/")
	if err != nil {
		t.Fatal(err)
	}
	set, err := lock.NewSet(t.Context(), layout)
	if err == nil {
		_ = set.Close()
		t.Fatal("got accepted procfs, want unsupported filesystem rejection")
	}
}

func TestLinuxLock_ZombieOwnerRecoversLease(t *testing.T) {
	root := t.TempDir()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPOSIXLock_ExitHelper$")
	command.Env = append(os.Environ(), "M11_LOCK_HELPER_ROOT="+root)
	out, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			// 失败路径由 CommandContext 取消，仍需 Wait 回收已启动的子进程。
			_ = command.Wait()
		}
	})
	output, err := io.ReadAll(out)
	if err != nil || !strings.Contains(string(output), "ready") {
		t.Fatalf("got %q, %v, want helper ready", output, err)
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(command.Process.Pid) + "/stat")
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		if len(fields) > 0 && fields[0] == "Z" {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("helper did not become a zombie")
		}
	}
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	set, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := set.Close(); err != nil {
			t.Error(err)
		}
	})
	result, err := set.AcquireBackend(t.Context())
	if err != nil || !result.Recovered() {
		t.Fatalf("got recovered=%v, %v, want dead zombie owner recovered", result.Recovered(), err)
	}
	if err := result.Lease().Close(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	waited = true
}
