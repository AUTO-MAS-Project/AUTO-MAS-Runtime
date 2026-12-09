package cli

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

// TestProbeProgress_BytesPerSecondTriState 锁定增补 2 C18 第 2 条修订：吞吐三态——
// 正数为实测、0 为失败、只测首字节的成功探测不带该字段。
func TestProbeProgress_BytesPerSecondTriState(t *testing.T) {
	var stdout bytes.Buffer
	output, err := protocol.NewProcessOutput(nopFlusher{&stdout})
	if err != nil {
		t.Fatalf("NewProcessOutput() error = %v", err)
	}
	emitter, err := output.NewEmitter("v1.0.0", "bootstrap", nil)
	if err != nil {
		t.Fatalf("NewEmitter() error = %v", err)
	}
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog() error = %v", err)
	}
	github, _ := catalog.Source(mirror.KindGit, "github")
	report := probeProgress(emitter)
	cases := []struct {
		name   string
		result mirror.ProbeResult
		want   *int64
	}{
		{name: "ttfb only success", result: mirror.ProbeResult{Source: github, OK: true, TTFB: 180 * time.Millisecond}, want: nil},
		{name: "failure", result: mirror.ProbeResult{Source: github, OK: false}, want: int64Ptr(0)},
		{name: "measured", result: mirror.ProbeResult{Source: github, OK: true, Bytes: 262144, BytesPerSecond: 5_000_000}, want: int64Ptr(5_000_000)},
	}
	for index, test := range cases {
		if err := report(mirror.KindGit, test.result, index+1, len(cases)); err != nil {
			t.Fatalf("%s: report error = %v", test.name, err)
		}
	}
	events := parseNDJSON(t, stdout.String())
	probes := make([]parsedEvent, 0, 3)
	for _, event := range events {
		if eventType(event) == string(protocol.TypeProgress) && eventString(event, "stage") == string(protocol.StageNetworkProbe) {
			probes = append(probes, event)
		}
	}
	if len(probes) != len(cases) {
		t.Fatalf("probe events = %d, want %d", len(probes), len(cases))
	}
	for index, test := range cases {
		value, present := probes[index].object["bytesPerSecond"]
		if test.want == nil {
			if present {
				t.Errorf("%s: bytesPerSecond = %v, want omitted", test.name, value)
			}
			continue
		}
		rate, _ := value.(float64)
		if !present || int64(rate) != *test.want {
			t.Errorf("%s: bytesPerSecond = %v, want %d", test.name, value, *test.want)
		}
	}
}

// TestUVDownloadProgress_CarriesItemSourceAndRate 锁定 uv.download 的 running 带制品名、来源与按时钟差算出的吞吐。
func TestUVDownloadProgress_CarriesItemSourceAndRate(t *testing.T) {
	var stdout bytes.Buffer
	output, err := protocol.NewProcessOutput(nopFlusher{&stdout})
	if err != nil {
		t.Fatalf("NewProcessOutput() error = %v", err)
	}
	emitter, err := output.NewEmitter("v1.0.0", "bootstrap", nil)
	if err != nil {
		t.Fatalf("NewEmitter() error = %v", err)
	}
	now := time.Date(2026, 9, 11, 20, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	progress := uvDownloadProgressWithClock(emitter, clock)
	artifact, err := uv.CurrentArtifact()
	if err != nil {
		t.Fatal(err)
	}
	steps := []mirror.DownloadProgress{
		{Received: 0, Total: 19013455, Percent: 0, Source: "edgeone-gh-proxy", FileName: artifact.Name},
		{Received: 4_000_000, Total: 19013455, Percent: 21.04, Source: "edgeone-gh-proxy", FileName: artifact.Name},
		{Received: 19013455, Total: 19013455, Percent: 100, Source: "edgeone-gh-proxy", FileName: artifact.Name},
	}
	for index, step := range steps {
		if index > 0 {
			now = now.Add(200 * time.Millisecond)
		}
		if err := progress(step); err != nil {
			t.Fatalf("progress(%d) error = %v", index, err)
		}
	}
	events := parseNDJSON(t, stdout.String())
	downloads := make([]parsedEvent, 0, 3)
	for _, event := range events {
		if eventType(event) == string(protocol.TypeProgress) && eventString(event, "stage") == string(protocol.StageUVDownload) {
			downloads = append(downloads, event)
		}
	}
	if len(downloads) != 3 {
		t.Fatalf("uv.download events = %d, want 3", len(downloads))
	}
	for _, event := range downloads {
		if eventString(event, "item") != artifact.Name || eventString(event, "source") != "edgeone-gh-proxy" {
			t.Fatalf("event item/source = %q/%q", eventString(event, "item"), eventString(event, "source"))
		}
	}
	if _, present := downloads[0].object["bytesPerSecond"]; present {
		t.Fatalf("first event carries bytesPerSecond %v, want omitted before a delta exists", downloads[0].object["bytesPerSecond"])
	}
	rate, _ := downloads[1].object["bytesPerSecond"].(float64)
	if int64(rate) != 20_000_000 {
		t.Fatalf("second event bytesPerSecond = %v, want 20000000 (4 MB in 200 ms)", downloads[1].object["bytesPerSecond"])
	}
}

func int64Ptr(value int64) *int64 { return &value }

func TestUVBootstrap_ColdDownloadUsesPlatformArtifact(t *testing.T) {
	var filename string
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		filename = "uv-x86_64-unknown-linux-gnu.tar.gz"
	case "linux/arm64":
		filename = "uv-aarch64-unknown-linux-gnu.tar.gz"
	case "darwin/amd64":
		filename = "uv-x86_64-apple-darwin.tar.gz"
	case "darwin/arm64":
		filename = "uv-aarch64-apple-darwin.tar.gz"
	case "windows/amd64":
		filename = "uv-x86_64-pc-windows-msvc.zip"
	default:
		t.Skip("uv bootstrap unsupported on this platform")
	}
	wantPath := uv.FixedVersion + "/" + filename

	var stdout bytes.Buffer
	output, err := protocol.NewProcessOutput(nopFlusher{&stdout})
	if err != nil {
		t.Fatal(err)
	}
	emitter, err := output.NewEmitter("dev", "environment ensure", nil)
	if err != nil {
		t.Fatal(err)
	}
	var probePath string
	ranker, err := newNetworkRanker(emitter, nil, mirror.WithRankerProbeFunc(
		func(_ context.Context, plan mirror.Plan, target mirror.ProbeTarget, report func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
			probePath = target.Path
			source := plan.Sources()[0]
			result := mirror.ProbeResult{Source: source, OK: true, Bytes: 1024, BytesPerSecond: 1024}
			report(result)
			return []mirror.ProbeResult{result}, nil
		},
	))
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("fixture stops after download progress")
	var downloadPath string
	downloader := uvDownloadFunc(func(_ context.Context, request mirror.DownloadRequest) (mirror.DownloadResult, error) {
		parsed, err := url.Parse(request.URL)
		if err != nil {
			t.Fatal(err)
		}
		downloadPath = parsed.Path
		if err := request.Progress(mirror.DownloadProgress{Received: 512, Total: 1024, Percent: 50}); err != nil {
			t.Fatal(err)
		}
		return mirror.DownloadResult{}, &mirror.DownloadFailure{Kind: mirror.FailureProgress, Err: stop}
	})
	root := t.TempDir()
	bootstrapper, err := uv.NewBootstrapper(t59Layout(t, root, root),
		uv.WithDownloader(downloader),
		uv.WithBootstrapPlanner(ranker.PlanFunc()),
	)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bootstrapper.EnsureWithProgress(t.Context(), "01J00000000000000000000005", policy, nil, uvDownloadProgress(emitter))
	if !errors.Is(err, stop) {
		t.Fatalf("EnsureWithProgress() error = %v, want %v", err, stop)
	}
	if probePath != wantPath {
		t.Errorf("probe path = %q, want %q", probePath, wantPath)
	}
	if !strings.HasSuffix(downloadPath, "/"+wantPath) {
		t.Errorf("download path = %q, want suffix %q", downloadPath, "/"+wantPath)
	}
	var items []string
	for _, event := range parseNDJSON(t, stdout.String()) {
		if eventString(event, "stage") == string(protocol.StageUVDownload) {
			items = append(items, eventString(event, "item"))
		}
	}
	if len(items) != 1 || items[0] != filename {
		t.Errorf("uv.download items = %q, want [%q]", items, filename)
	}
}

type uvDownloadFunc func(context.Context, mirror.DownloadRequest) (mirror.DownloadResult, error)

func (f uvDownloadFunc) Download(ctx context.Context, request mirror.DownloadRequest) (mirror.DownloadResult, error) {
	return f(ctx, request)
}
