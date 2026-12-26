package mirror

import (
	"os"
	"slices"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

func TestPackageIndexOrder(t *testing.T) {
	policy, err := NewPolicy(PolicySpec{})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(mustDefaultCatalog(t), policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceKeys(plan.Sources()); !slices.Equal(got, []string{"pypi", "aliyun", "tsinghua", "tencent", "ustc", "huawei"}) {
		t.Fatalf("package sources = %v", got)
	}

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	history := PackageHistory{Layout: layout, Policy: policy}
	history.Remember(t.Context(), "tencent", "https://mirrors.cloud.tencent.com/pypi/simple")
	next := history.Order(t.Context(), plan)
	if got := sourceKeys(next.Sources()); !validPlan(next) || !slices.Equal(got, []string{"tencent", "pypi", "aliyun", "tsinghua", "ustc", "huawei"}) {
		t.Fatalf("next = %v", got)
	}
	history.Remember(t.Context(), "aliyun", "https://private.example/simple")
	if got := history.Preferred(t.Context()); got != "tencent" {
		t.Fatalf("private index overwrote history: %q", got)
	}
	lock, err := filesystem.TryLockFile(layout.PyPISourceFile() + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	history.Remember(t.Context(), "pypi", "")
	if got := history.Preferred(t.Context()); got != "" {
		t.Errorf("read while locked: %q", got)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if got := history.Preferred(t.Context()); got != "tencent" {
		t.Errorf("wrote while locked: %q", got)
	}
	if err := os.WriteFile(layout.PyPISourceFile(), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if history.Order(t.Context(), plan).Sources()[0].Key() != "pypi" {
		t.Fatal("invalid history changed priority")
	}
}
