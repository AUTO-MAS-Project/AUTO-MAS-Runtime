package uv_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

// TestPlanLock_HandoffNativeLockFixture 验证精简的真实 uv 0.12.3 原生锁可被 Runtime uv.PlanLock 正确规划，
// 且精确命中真实已发布插件 auto-mas-maa-adapter==0.1.4 的 wheel 大小与 SHA-256。
func TestPlanLock_HandoffNativeLockFixture(t *testing.T) {
	t.Parallel()

	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	lockPath := filepath.Join(filepath.Dir(source), "..", "..", "testdata", "handoff", "native.uv.lock")
	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read %s: %v", lockPath, err)
	}

	plan, err := uv.PlanLock(string(data), uv.PythonVersion{Major: 3, Minor: 12, Patch: 13})
	if err != nil {
		t.Fatalf("PlanLock(testdata/handoff/native.uv.lock) got err %v, want nil", err)
	}
	if got, want := len(plan.Items), 1; got != want {
		t.Fatalf("len(plan.Items) got %d, want %d", got, want)
	}
	item := plan.Items[0]
	const wantSHA = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
	if item.Package != "auto-mas-maa-adapter" || item.Size != 348043 || item.SHA256 != wantSHA {
		t.Fatalf("plan.Items[0] got %+v, want auto-mas-maa-adapter size=348043 sha256=%s", item, wantSHA)
	}
}
