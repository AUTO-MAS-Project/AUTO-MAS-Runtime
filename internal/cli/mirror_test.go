package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol/contracttest"
)

func TestMirrorResolve(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		first         string
		offline, only bool
	}{
		{name: "default", first: "pypi"},
		{name: "pinned", args: []string{"--mirror", "package-index=ustc"}, first: "ustc"},
		{name: "mirror only", args: []string{"--mirror-only", "--mirror", "package-index=tencent"}, first: "tencent", only: true},
		{name: "offline", args: []string{"--offline"}, offline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			args := []string{"--app-root", root, "--output", "ndjson", "mirror", "resolve", "--kind", "package-index"}
			r := runCLI(t, t.Context(), append(args, tc.args...)...)
			if r.exitCode != 0 {
				t.Fatalf("exit=%d, stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			events := parseNDJSON(t, r.stdout)
			if len(events) != 2 || eventType(events[0]) != "hello" || eventString(events[0], "command") != "mirror resolve" || eventType(events[1]) != "result" || events[1].object["success"] != true {
				t.Fatalf("unexpected query lifecycle: %s", r.stdout)
			}
			details, _ := events[1].object["details"].(map[string]any)
			state, ok := details["sourceState"].(map[string]any)
			if details["kind"] != "package-index" || details["offline"] != tc.offline || details["mirrorOnly"] != tc.only || !ok || len(state) != 0 {
				t.Fatalf("unexpected query details: %+v", details)
			}
			count := 6
			if tc.only {
				count = 5
			}
			catalog, err := mirror.DefaultCatalog()
			if err != nil {
				t.Fatal(err)
			}
			sources, ok := details["sources"].([]any)
			if !ok || len(sources) != count {
				t.Fatalf("directory=%v", details["sources"])
			}
			seen := map[string]bool{}
			for _, entry := range sources {
				row, _ := entry.(map[string]any)
				key, _ := row["key"].(string)
				source, ok := catalog.Source(mirror.KindPackageIndex, key)
				rewrite, hasRewrite := source.PackageIndexRewrite()
				if !ok || !hasRewrite || seen[key] || row["simpleUrl"] != source.BaseURL() || row["packagesBase"] != rewrite.PackagesBase() || row["official"] != source.Official() || (tc.only && source.Official()) {
					t.Fatalf("invalid source: %+v", row)
				}
				seen[key] = true
			}
			if tc.offline {
				count = 0
			}
			for _, name := range []string{"metadataOrder", "artifactOrder"} {
				order, ok := details[name].([]any)
				if !ok || len(order) != count || (count > 0 && order[0] != tc.first) {
					t.Fatalf("%s = %v", name, details[name])
				}
				used := map[string]bool{}
				for _, value := range order {
					key, _ := value.(string)
					if !seen[key] || used[key] {
						t.Fatalf("%s contains %v", name, value)
					}
					used[key] = true
				}
			}
			if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
				t.Fatalf("read-only query created %v, err=%v", files, err)
			}
		})
	}
}

func TestMirrorResolve_HumanOrders(t *testing.T) {
	r := runCLI(t, t.Context(), "mirror", "resolve", "--kind", "package-index", "--mirror", "package-index=tencent")
	if r.exitCode != 0 || !strings.Contains(r.stdout, "元数据顺序 tencent") || !strings.Contains(r.stdout, "制品顺序 tencent") {
		t.Fatalf("human output does not show both orders: %s", r.stdout)
	}
	r = runCLI(t, t.Context(), "mirror", "resolve", "--kind", "package-index", "--offline")
	if r.exitCode != 0 || !strings.Contains(r.stdout, "离线") || strings.Contains(r.stdout, "pypi") {
		t.Fatalf("offline human output: %s", r.stdout)
	}
}

func TestMirrorResolve_RejectsArguments(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--kind", "git"}, {"--kind", "package-index", "--offline", "--probe"},
		{"--kind", "package-index", "--mirror", "package-index=unknown"},
		{"--kind", "package-index", "--mirror-only", "--mirror", "package-index=pypi"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			r := runCLI(t, t.Context(), append([]string{"--output", "ndjson", "mirror", "resolve"}, args...)...)
			events := parseNDJSON(t, r.stdout)
			if r.exitCode != protocol.ExitCodeInvalidArgument || len(events) != 3 || eventType(events[1]) != "error" || eventString(events[2], "code") != string(protocol.CodeInvalidArgument) {
				t.Fatalf("exit=%d, stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

func TestMirrorResolve_LeavesActiveOperationAlone(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	locks, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer locks.Close()
	held, err := locks.AcquireMutation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Lease().Close()
	if err := os.MkdirAll(layout.OperationsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	const active = `{"sentinel":"keep"}`
	if err := os.WriteFile(layout.ActiveOperationFile(), []byte(active), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.StateDir(), 0700); err != nil {
		t.Fatal(err)
	}
	const legacy = `{"lastSuccessfulSource":"aliyun","url":"https://private.invalid/token"}`
	if err := os.WriteFile(layout.PyPISourceFile(), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, t.Context(), "--app-root", root, "--output", "ndjson", "mirror", "resolve", "--kind", "package-index")
	if r.exitCode != 0 || strings.Contains(r.stdout, "private.invalid") {
		t.Fatalf("exit=%d, stdout=%s", r.exitCode, r.stdout)
	}
	events := parseNDJSON(t, r.stdout)
	details, _ := events[len(events)-1].object["details"].(map[string]any)
	if details["metadataOrder"].([]any)[0] != "pypi" || details["artifactOrder"].([]any)[0] != "aliyun" {
		t.Fatalf("v1 views: %v", details)
	}
	for path, want := range map[string]string{layout.ActiveOperationFile(): active, layout.PyPISourceFile(): legacy} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("changed file %q: %q, %v", path, got, err)
		}
	}
}

func TestMirrorResolve_Probe(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	prober := mirror.WithRankerProbeFunc(func(ctx context.Context, plan mirror.Plan, target mirror.ProbeTarget, report func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
		calls++
		if target != mirror.PackageProbeTarget("") || target.WindowBytes != 256<<10 {
			t.Fatalf("probe=%+v", target)
		}
		// 网络调用期间缓存锁必须可用。
		file, err := filesystem.TryLockFile(layout.PyPISourceLockFile())
		if err != nil {
			t.Fatalf("cache lock held during probe: %v", err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		var probes []mirror.ProbeResult
		for _, source := range plan.Sources() {
			result := mirror.ProbeResult{Source: source, OK: true, TTFB: 75 * time.Millisecond, BytesPerSecond: 1 << 20, AcceptRanges: true}
			switch source.Key() {
			case "tencent":
				result.BytesPerSecond = 8 << 20
			case "aliyun":
				result.TTFB = time.Millisecond
			case "ustc":
				result = mirror.ProbeResult{Source: source, Err: errors.New("https://private.invalid/secret")}
			}
			probes = append(probes, result)
			report(result)
		}
		return probes, nil
	})
	if err := os.MkdirAll(layout.StateDir(), 0700); err != nil {
		t.Fatal(err)
	}
	for _, probe := range []bool{true, false} {
		args := []string{"--app-root", root, "--output", "ndjson", "mirror", "resolve", "--kind", "package-index"}
		if probe {
			args = append(args, "--probe")
		}
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), args, IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}, func(opts *options) error { opts.rankerOptions = []mirror.RankerOption{prober}; return nil })
		if code != 0 || calls != 1 || strings.Contains(stdout.String(), "private.invalid") {
			t.Fatalf("exit=%d probe calls=%d, stderr=%s", code, calls, stderr.String())
		}
		events := parseNDJSON(t, stdout.String())
		if (probe && len(events) != 9) || (!probe && len(events) != 2) || eventType(events[0]) != "hello" || eventType(events[len(events)-1]) != "result" {
			t.Fatalf("probe=%t events=%s", probe, stdout.String())
		}
		for _, event := range events[1 : len(events)-1] {
			if eventType(event) != "progress" || eventString(event, "stage") != string(protocol.StageNetworkProbe) {
				t.Fatalf("unexpected event %s", event.raw)
			}
		}
		details, _ := events[len(events)-1].object["details"].(map[string]any)
		metadata, _ := details["metadataOrder"].([]any)
		artifacts, _ := details["artifactOrder"].([]any)
		state, _ := details["sourceState"].(map[string]any)
		fast, _ := state["tencent"].(map[string]any)
		if len(metadata) != 6 || metadata[0] != "pypi" || metadata[1] != "aliyun" || len(artifacts) != 6 || artifacts[0] != "tencent" || artifacts[5] != "ustc" || fast["bytesPerSecond"] != float64(8<<20) || fast["ttfbMs"] != float64(75) || fast["probedAt"] == nil {
			t.Fatalf("probe=%t details=%+v", probe, details)
		}
	}
	if data, err := os.ReadFile(layout.PyPISourceFile()); err != nil || bytes.Contains(data, []byte("https://")) || !bytes.Contains(data, []byte(`"schemaVersion":2`)) {
		t.Fatalf("history=%s err=%v", data, err)
	}
	if _, err := os.Stat(layout.ActiveOperationFile()); !os.IsNotExist(err) {
		t.Fatalf("active file: %v", err)
	}
}

func TestContract_RegisterMirrorResolve(t *testing.T) {
	contracttest.Register(t, "mirror resolve", mirrorResolveRunner)
}

func mirrorResolveRunner(t *testing.T, terminal contracttest.Terminal) contracttest.Transcript {
	t.Helper()
	ctx := t.Context()
	kind := "package-index"
	want := protocol.ExitCodeSuccess
	switch terminal {
	case contracttest.TerminalFailure:
		kind = "invalid"
		want = protocol.ExitCodeInvalidArgument
	case contracttest.TerminalCancelled:
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		ctx = cancelled
		want = 130
	}
	r := runCLI(t, ctx, "--output", "ndjson", "mirror", "resolve", "--kind", kind)
	if r.exitCode != want {
		t.Errorf("exit code = %d, want %d: %s", r.exitCode, want, r.stderr)
	}
	return contracttest.Transcript{Stdout: []byte(r.stdout)}
}
