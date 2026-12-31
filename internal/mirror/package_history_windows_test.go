package mirror

import (
	"os"
	"testing"
)

// 持有写句柄时即使选源锁可用，也不能把正在替换的内容当成稳定的健康摘要。
func TestPackageHistory_ConcurrentWriter(t *testing.T) {
	h := testPackageHistory(t)
	writePackageHistory(t, h, `{"lastSuccessfulSource":"ustc"}`)
	writer, err := os.OpenFile(h.Layout.PyPISourceFile(), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.Snapshot(t.Context()).LastSuccessfulSource; got != "" {
		t.Errorf("preferred source with active file writer = %q, want default", got)
	}
	h.Remember(t.Context(), "aliyun", "")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := h.Snapshot(t.Context()).LastSuccessfulSource; got != "ustc" {
		t.Fatalf("changed concurrently written record: got %q, want ustc", got)
	}
}
