//go:build darwin

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/telemetry"
)

func TestExecute_PlatformBoundary(t *testing.T) {
	t.Setenv("AUTO_MAS_TELEMETRY", "enabled")
	for _, command := range [][]string{{"version"}, {"doctor"}, {"bootstrap"}, {"workspace", "check", "--remote"}, {"workspace", "sync", "--version", "v1.0.0"}, {"workspace", "stage", "--version", "v1.0.0"}, {"environment", "check"}, {"environment", "ensure"}, {"environment", "repair"}, {"dependencies", "sync"}, {"dependencies", "check"}, {"dependencies", "rebuild"}, {"backend", "supervise", "--mode", "managed"}, {"repair"}, {"cleanup"}} {
		t.Run(strings.Join(command, "_"), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "尚未创建")
			var stdout, stderr bytes.Buffer
			args := append([]string{"--output", "ndjson", "--app-root", root}, command...)
			code := Execute(t.Context(), args, IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr},
				WithWorkspaceFactory(func(*config.Layout) (workspaceService, error) {
					t.Fatal("workspace factory called before native validation")
					return nil, nil
				}),
				WithEnvironmentFactory(func(*config.Layout) (environmentService, error) {
					t.Fatal("environment factory called before native validation")
					return nil, nil
				}),
				WithTelemetryFactory(func(telemetry.Config) telemetry.Recorder {
					t.Fatal("telemetry factory called before native validation")
					return nil
				}),
			)
			wantCode := protocol.ExitCodeInvalidArgument
			wantFailure := string(protocol.CodeUnsupportedMode)
			if runtime.GOARCH == "arm64" && strings.Join(command, " ") == "environment ensure" {
				// 已开放的命令实际尝试写入显式 app-root，并报告缺失路径。
				wantCode = protocol.ExitCodeOperationConflict
				wantFailure = string(protocol.CodeStateWriteFailed)
			}
			if command[0] == "version" {
				wantCode = 0
			}
			if code != wantCode {
				t.Fatalf("got exit %d, want %d; stdout=%s stderr=%s", code, wantCode, stdout.String(), stderr.String())
			}
			lines := bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte{'\n'})
			var events []map[string]any
			for i, line := range lines {
				var event map[string]any
				if err := json.Unmarshal(line, &event); err != nil {
					t.Fatalf("line %d: %v", i, err)
				}
				if event["sequence"] != float64(i+1) {
					t.Fatalf("got sequence %v, want %d", event["sequence"], i+1)
				}
				events = append(events, event)
			}
			if events[0]["type"] != "hello" || events[len(events)-1]["type"] != "result" {
				t.Fatalf("got events %v, want hello through result", events)
			}
			if command[0] != "version" {
				if len(events) != 3 || events[1]["code"] != wantFailure || events[2]["code"] != wantFailure {
					t.Fatalf("got %v, want hello/error/result with %s", events, wantFailure)
				}
			}
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Fatalf("got root stat %v, want no directory created", err)
			}
		})
	}
}

func TestExecute_DarwinLocalWorkspaceCheck(t *testing.T) {
	t.Setenv("AUTO_MAS_TELEMETRY", "disabled")
	root := filepath.Join(t.TempDir(), "missing")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"--output", "ndjson", "--app-root", root, "workspace", "check"},
		IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr})
	if code != 0 {
		t.Fatalf("exit = %d, stdout = %s, stderr = %s", code, stdout.String(), stderr.String())
	}
	lines := bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte{'\n'})
	var result map[string]any
	if err := json.Unmarshal(lines[len(lines)-1], &result); err != nil {
		t.Fatal(err)
	}
	details, ok := result["details"].(map[string]any)
	if result["type"] != "result" || result["success"] != true || !ok || details["reason"] != "missing" {
		t.Fatalf("result = %v, want successful missing repository", result)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("root stat = %v, want missing", err)
	}
}
