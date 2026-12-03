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
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol/contracttest"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/telemetry"
)

func TestExecute_PlatformBoundary(t *testing.T) {
	t.Setenv("AUTO_MAS_TELEMETRY", "enabled")
	for _, name := range platformCommands() {
		if runtime.GOARCH == "arm64" {
			switch name {
			case "environment check", "environment ensure", "environment repair", "doctor", "workspace check", "workspace stage", "workspace sync",
				"dependencies check", "dependencies sync", "dependencies rebuild", "bootstrap", "repair", "cleanup", "backend supervise":
				continue
			}
		}
		command := strings.Fields(name)
		switch name {
		case "workspace check":
			command = append(command, "--remote")
		case "workspace sync", "workspace stage":
			command = append(command, "--version", "v1.0.0")
		case "backend supervise":
			command = append(command, "--mode", "managed")
		}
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
			terminal := contracttest.TerminalFailure
			if command[0] == "version" {
				wantCode = 0
				terminal = contracttest.TerminalSuccess
			}
			if code != wantCode {
				t.Fatalf("got exit %d, want %d; stdout=%s stderr=%s", code, wantCode, stdout.String(), stderr.String())
			}
			contracttest.Assert(t, name, terminal, stdout.Bytes())
			if command[0] != "version" {
				lines := bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte{'\n'})
				if len(lines) != 3 {
					t.Fatalf("got %d events, want hello/error/result", len(lines))
				}
				for _, line := range lines[1:] {
					var event struct {
						Code protocol.Code `json:"code"`
					}
					if err := json.Unmarshal(line, &event); err != nil || event.Code != protocol.CodeUnsupportedMode {
						t.Fatalf("got event %s (%v), want UNSUPPORTED_MODE", line, err)
					}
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
