//go:build darwin

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol/contracttest"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/telemetry"
)

func TestExecute_PlatformBoundary(t *testing.T) {
	t.Setenv("AUTO_MAS_TELEMETRY", "enabled")
	root := filepath.Join(t.TempDir(), "尚未创建")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"--output", "ndjson", "--app-root", root, "version"},
		IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr},
		WithTelemetryFactory(func(telemetry.Config) telemetry.Recorder {
			t.Fatal("Darwin initialized telemetry")
			return nil
		}),
	)
	if code != 0 {
		t.Fatalf("got exit %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	contracttest.Assert(t, "version", contracttest.TerminalSuccess, stdout.Bytes())
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("got root stat %v, want no directory created", err)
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
