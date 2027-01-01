package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

func TestMirrorProbeAndReportCLI(t *testing.T) {
	payload := make([]byte, 300*1024)
	copy(payload, []byte("PK\x03\x04ZIPTEST"))

	var (
		mu             sync.Mutex
		observedRanges []string
	)
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		observedRanges = append(observedRanges, r.Header.Get("Range"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/zip")
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", 256*1024-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[:256*1024])
	}))
	defer goodSrv.Close()

	mcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"version_name":"v1.0.0"}}`))
	}))
	defer mcSrv.Close()

	poisonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!doctype html><html><body>blocked</body></html>"))
	}))
	defer poisonSrv.Close()

	root := t.TempDir()

	// 1. 只读 status-only 不应创建任何文件
	rStatus := runCLI(t, t.Context(), "--app-root", root, "--output", "ndjson", "mirror", "probe", "--status-only")
	if rStatus.exitCode != 0 {
		t.Fatalf("status-only failed: exit=%d stdout=%s stderr=%s", rStatus.exitCode, rStatus.stdout, rStatus.stderr)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("status-only should not create files, got %v err=%v", entries, err)
	}

	// 2. 拒绝带 cdk= 的 MirrorChyan URL
	rCDK := runCLI(t, t.Context(),
		"--app-root", root, "--output", "ndjson",
		"mirror", "probe", "--include-mirrorchyan", "--mirrorchyan-url", "https://mirrorchyan.com/latest?cdk=LEAK",
	)
	if rCDK.exitCode == 0 {
		t.Fatalf("expected cdk= mirrorchyan url to be rejected, stdout=%s", rCDK.stdout)
	}

	// 2.5 冷缓存下 --ensure-fresh 必须保留 --sample-throughput=false 与 --include-mirrorchyan
	coldRoot := t.TempDir()
	rColdFresh := runCLI(t, t.Context(),
		"--app-root", coldRoot, "--output", "ndjson",
		"mirror", "probe",
		"--candidate", "ghfast="+goodSrv.URL+"/pkg.zip",
		"--ensure-fresh",
		"--sample-throughput=false",
		"--include-mirrorchyan",
		"--mirrorchyan-url", mcSrv.URL+"/latest",
		"--mode", "range_zip",
	)
	if rColdFresh.exitCode != 0 {
		t.Fatalf("cold ensure-fresh failed: exit=%d stdout=%s stderr=%s", rColdFresh.exitCode, rColdFresh.stdout, rColdFresh.stderr)
	}
	coldEvents := parseNDJSON(t, rColdFresh.stdout)
	coldDetails, _ := coldEvents[len(coldEvents)-1].object["details"].(map[string]any)
	if coldDetails["probed"] != true || coldDetails["persisted"] != true {
		t.Fatalf("cold ensure-fresh want probed=true persisted=true, got details=%+v", coldDetails)
	}
	mu.Lock()
	coldRanges := append([]string(nil), observedRanges...)
	observedRanges = nil
	mu.Unlock()
	if len(coldRanges) != 1 || coldRanges[0] != "bytes=0-0" {
		t.Fatalf("cold ensure-fresh with --sample-throughput=false sent ranges=%v, want [bytes=0-0]", coldRanges)
	}
	coldOutcomes, _ := coldDetails["outcomes"].([]any)
	foundMirrorChyan := false
	for _, item := range coldOutcomes {
		if m, ok := item.(map[string]any); ok && m["mirror_id"] == "mirrorchyan" && m["ok"] == true {
			foundMirrorChyan = true
		}
	}
	if !foundMirrorChyan {
		t.Fatalf("cold ensure-fresh with --include-mirrorchyan missing mirrorchyan outcome: %+v", coldOutcomes)
	}

	// 3. 并发探测两个候选源并落盘 runtime-state/mirror-health.json
	rProbe := runCLI(t, t.Context(),
		"--app-root", root, "--output", "ndjson",
		"mirror", "probe",
		"--candidate", "ghfast="+goodSrv.URL+"/pkg.zip",
		"--candidate", "ghproxy_com="+poisonSrv.URL+"/pkg.zip",
		"--expect-binary",
		"--mode", "range_zip",
	)
	if rProbe.exitCode != 0 {
		t.Fatalf("mirror probe failed: exit=%d stdout=%s stderr=%s", rProbe.exitCode, rProbe.stdout, rProbe.stderr)
	}
	events := parseNDJSON(t, rProbe.stdout)
	last := events[len(events)-1]
	if eventType(last) != "result" || last.object["success"] != true {
		t.Fatalf("unexpected probe result: %s", rProbe.stdout)
	}
	details, _ := last.object["details"].(map[string]any)
	ranked, _ := details["ranked"].([]any)
	if len(ranked) != 1 {
		t.Fatalf("range_zip ranked len = %d, want 1 (only ghfast), details=%+v", len(ranked), details)
	}
	if _, err := os.Stat(filepath.Join(root, "runtime-state", "mirror-health.json")); err != nil {
		t.Fatalf("mirror-health.json not persisted: %v", err)
	}

	// 4. ensure-fresh 命中热缓存不重测
	rFresh := runCLI(t, t.Context(),
		"--app-root", root, "--output", "ndjson",
		"mirror", "probe",
		"--candidate", "ghfast="+goodSrv.URL+"/pkg.zip",
		"--ensure-fresh",
		"--mode", "range_zip",
	)
	if rFresh.exitCode != 0 {
		t.Fatalf("ensure-fresh failed: %s", rFresh.stdout)
	}
	freshEvents := parseNDJSON(t, rFresh.stdout)
	freshDetails, _ := freshEvents[len(freshEvents)-1].object["details"].(map[string]any)
	if freshDetails["probed"] != false {
		t.Fatalf("expected ensure-fresh cache hit probed=false, got %+v", freshDetails["probed"])
	}

	// 5. mirror report 回写实测速率
	rRep := runCLI(t, t.Context(),
		"--app-root", root, "--output", "ndjson",
		"mirror", "report",
		"--mirror-id", "official",
		"--ok=true",
		"--ttfb-ms", "45.5",
		"--bw-bps", "20971520",
		"--supports-range", "true",
		"--multi-conn-ok", "true",
	)
	if rRep.exitCode != 0 {
		t.Fatalf("mirror report failed: exit=%d stdout=%s stderr=%s", rRep.exitCode, rRep.stdout, rRep.stderr)
	}
	repEvents := parseNDJSON(t, rRep.stdout)
	repDetails, _ := repEvents[len(repEvents)-1].object["details"].(map[string]any)
	if repDetails["persisted"] != true {
		t.Fatalf("mirror report want persisted=true, got details=%+v", repDetails)
	}

	// 6. 锁被占用时 mirror report 仍成功退出，但如实报告 persisted=false
	lockPath := filepath.Join(root, "runtime-state", "mirror-health.json.lock")
	lockFile, err := filesystem.TryLockFile(lockPath)
	if err != nil {
		t.Fatalf("TryLockFile(%s) error = %v", lockPath, err)
	}
	defer func() { _ = lockFile.Close() }()

	rLockedRep := runCLI(t, t.Context(),
		"--app-root", root, "--output", "ndjson",
		"mirror", "report",
		"--mirror-id", "official",
		"--ok=false",
		"--reason", "TimeoutError",
	)
	if rLockedRep.exitCode != 0 {
		t.Fatalf("locked mirror report should not fail command: exit=%d stdout=%s stderr=%s", rLockedRep.exitCode, rLockedRep.stdout, rLockedRep.stderr)
	}
	lockedEvents := parseNDJSON(t, rLockedRep.stdout)
	lockedLast := lockedEvents[len(lockedEvents)-1].object
	lockedDetails, _ := lockedLast["details"].(map[string]any)
	if lockedDetails["persisted"] != false {
		t.Fatalf("locked mirror report want persisted=false, got details=%+v", lockedDetails)
	}
}
