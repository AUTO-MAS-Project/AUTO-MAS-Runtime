package uv_test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

var lockArtifactSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TestPlanLock_HandoffNativeLockFixture 使用真实 uv.PlanLock 解析跨进程交接共享样例
// native.uv.lock（由固定 uv 0.12.3 对真实提交宿主依赖 + auto-mas-core + auto-mas-maa-adapter==0.1.4
// 联合求解产出），确保其可被 Runtime 现有锁规划器无错消费并命中已发布插件 wheel。
func TestPlanLock_HandoffNativeLockFixture(t *testing.T) {
	t.Parallel()

	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) got ok=false, want true")
	}
	lockPath := filepath.Join(filepath.Dir(source), "..", "..", "testdata", "handoff", "native.uv.lock")
	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read testdata/handoff/native.uv.lock got err %v, want nil", err)
	}

	plan, err := uv.PlanLock(string(data), uv.PythonVersion{Major: 3, Minor: 12, Patch: 13})
	if err != nil {
		t.Fatalf("PlanLock(native.uv.lock) got err %v, want nil", err)
	}
	t.Logf("PlanLock result: items=%d totalBytes=%d largest=%s(%d)", len(plan.Items), plan.TotalBytes, plan.Largest.Package, plan.Largest.Size)

	if len(plan.Items) < 40 {
		t.Fatalf("len(plan.Items) got %d, want >= 40", len(plan.Items))
	}
	if plan.TotalBytes <= 0 {
		t.Errorf("plan.TotalBytes got %d, want > 0", plan.TotalBytes)
	}

	foundPlugin := false
	for _, item := range plan.Items {
		if !lockArtifactSHA256Pattern.MatchString(item.SHA256) {
			t.Errorf("plan item %q SHA256 got %q, want 64-char lowercase hex", item.Package, item.SHA256)
		}
		if item.Package == "auto-mas-maa-adapter" {
			foundPlugin = true
			if got, want := item.Size, int64(348043); got != want {
				t.Errorf("auto-mas-maa-adapter size got %d, want %d", got, want)
			}
			const wantPluginSHA = "d11bb61c50b9a120bcc67b90f6873a38125f37a18d7c19d7e4b93b3fc85e3500"
			if got := item.SHA256; got != wantPluginSHA {
				t.Errorf("auto-mas-maa-adapter SHA256 got %q, want %q", got, wantPluginSHA)
			}
		}
	}
	if !foundPlugin {
		t.Errorf("plan.Items contains auto-mas-maa-adapter got false, want true")
	}
}
