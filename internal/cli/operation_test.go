package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func requireOperationTestPlatform(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("operation handoff commands require Windows or Linux")
	}
}

func TestOperationCommandProtocol(t *testing.T) {
	requireOperationTestPlatform(t)
	root := t.TempDir()
	data := t.TempDir()
	dir := filepath.Join(root, "runtime-state", "operations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	id := "01K9T1B000A1B2C3D4E5F6G7H8"
	record := `{"schemaVersion":1,"handoffProtocol":1,"writer":"electron","operationId":"` + id + `","kind":"first_run","stage":"backing_up","status":"in_progress","failureEvidence":{"excludedVersions":{}}}`
	if err := os.WriteFile(filepath.Join(dir, "active.json"), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	for _, act := range []string{"verify-takeover", "backup-quiescent", "swap", "recover", "settle"} {
		r := runCLI(t, t.Context(), "--output", "ndjson", "--app-root", root, "operation", act, "--operation-id", id, "--data-root", data)
		events := parseNDJSON(t, r.stdout)
		hello := events[0].object
		last := events[len(events)-1].object
		if hello["type"] != "hello" || hello["operationId"] != id || !slices.Contains(hello["capabilities"].([]any), any("operation.handoff.v1")) || last["type"] != "result" || last["operationId"] != id {
			t.Fatal(events)
		}
		details := last["details"].(map[string]any)
		switch act {
		case "verify-takeover":
			if r.exitCode != 0 || details["oldBackendExited"] != true {
				t.Fatal(events)
			}
		case "backup-quiescent":
			if r.exitCode != 0 || details["backup"].(map[string]any)["verifiedAtStop"] != "not_needed" {
				t.Fatal(events)
			}
		default:
			if r.exitCode == 0 || details["failedStage"] != act || details["code"] == nil {
				t.Fatal(events)
			}
		}
	}
	got, err := os.ReadFile(filepath.Join(dir, "active.json"))
	if err != nil || string(got) != record {
		t.Fatalf("manifest changed: %s %v", got, err)
	}
}

func TestOperationCommand_MutationLockConflict(t *testing.T) {
	requireOperationTestPlatform(t)
	root := t.TempDir()
	data := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	heldSet, err := lock.NewSet(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := heldSet.Close(); err != nil {
			t.Errorf("heldSet.Close() error = %v", err)
		}
	}()
	acquisition, err := heldSet.AcquireMutation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := acquisition.Lease().Close(); err != nil {
			t.Errorf("lease.Close() error = %v", err)
		}
	}()

	id := "01K9T1B000A1B2C3D4E5F6G7H8"
	for _, act := range []string{"swap", "settle"} {
		r := runCLI(t, t.Context(), "--output", "ndjson", "--app-root", root, "operation", act, "--operation-id", id, "--data-root", data)
		if r.exitCode != protocol.ExitCodeOperationConflict {
			t.Fatalf("%s exitCode = %d, want %d (stdout=%s)", act, r.exitCode, protocol.ExitCodeOperationConflict, r.stdout)
		}
		events := parseNDJSON(t, r.stdout)
		var errorEvent, resultEvent parsedEvent
		for _, event := range events {
			switch eventType(event) {
			case string(protocol.TypeError):
				errorEvent = event
			case string(protocol.TypeResult):
				resultEvent = event
			}
		}
		for label, event := range map[string]parsedEvent{"error": errorEvent, "result": resultEvent} {
			if got := eventString(event, "code"); got != string(protocol.CodeMutationInProgress) {
				t.Errorf("%s %s code = %q, want %q", act, label, got, protocol.CodeMutationInProgress)
			}
			if retryable, ok := event.object["retryable"].(bool); !ok || !retryable {
				t.Errorf("%s %s retryable = %v, want true", act, label, event.object["retryable"])
			}
			remediation, _ := event.object["remediation"].([]any)
			if len(remediation) != 1 || remediation[0] != string(protocol.RemediationRetry) {
				t.Errorf("%s %s remediation = %v, want [%s]", act, label, remediation, protocol.RemediationRetry)
			}
		}
		details, _ := resultEvent.object["details"].(map[string]any)
		if details["code"] != string(protocol.CodeMutationInProgress) || details["retryable"] != true || details["failedStage"] != act {
			t.Errorf("%s result details = %v, want code=%s retryable=true failedStage=%s", act, details, protocol.CodeMutationInProgress, act)
		}
		if _, hasRepair := details["recoveryResult"]; hasRepair {
			t.Errorf("%s lock conflict unexpectedly set recoveryResult=%v", act, details["recoveryResult"])
		}
	}
}

func TestOperationLeaseCancellation(t *testing.T) {
	in, out := io.Pipe()
	defer out.Close()
	defer in.Close()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- waitForOperationOwner(ctx, in) }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lease blocked on stdin")
	}
}

func TestOperationLeaseInstallGuard(t *testing.T) {
	requireOperationTestPlatform(t)
	for _, name := range []string{".auto-mas-installing", ".auto-mas-install.lock"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, []byte("pending"), 0600); err != nil {
				t.Fatal(err)
			}
			unblock := func() error { return os.Remove(path) }
			if name == ".auto-mas-install.lock" {
				held, err := filesystem.TryLockFile(path)
				if err != nil {
					t.Fatal(err)
				}
				unblock = held.Close
			}
			run := func() (int, string) {
				r := runCLI(t, t.Context(), "--output", "ndjson", "--app-root", root, "operation", "lease")
				return r.exitCode, r.stdout
			}
			code, stdout := run()
			entries, readErr := os.ReadDir(root)
			if err := unblock(); err != nil {
				t.Fatal(err)
			}
			if code != protocol.ExitCodeOperationConflict || readErr != nil || len(entries) != 1 || entries[0].Name() != name {
				t.Fatalf("guard returned %d, root=%v (%v), output=%s", code, entries, readErr, stdout)
			}
			code, stdout = run()
			events := parseNDJSON(t, stdout)
			if code != 0 || len(events) < 3 || !slices.Contains(events[0].object["capabilities"].([]any), any("operation.installGuard.v1")) {
				t.Fatalf("retry returned %d, output=%s", code, stdout)
			}
			details := events[1].object["details"].(map[string]any)
			if details["locked"] != true || details["writerPid"] != float64(os.Getppid()) || details["writerStartedAt"] == nil {
				t.Fatalf("missing owner identity: %v", details)
			}
		})
	}
}

func TestOperationLeaseInstallGuardNestedCommands(t *testing.T) {
	requireOperationTestPlatform(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".auto-mas-installing"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"candidate", "verify", "--operation-id", "01K9T1B000A1B2C3D4E5F6G7H8"},
		{"operation", "verify-takeover", "--operation-id", "01K9T1B000A1B2C3D4E5F6G7H8"},
		{"operation", "discard-candidate", "--operation-id", "01K9T1B000A1B2C3D4E5F6G7H8"},
		{"dependencies", "check"},
		{"workspace", "check"},
		{"environment", "check"},
		{"doctor"},
		{"cleanup"},
	} {
		r := runCLI(t, t.Context(), append([]string{"--offline", "--output", "ndjson", "--app-root", root}, args...)...)
		entries, err := os.ReadDir(root)
		if r.exitCode != protocol.ExitCodeOperationConflict || err != nil || len(entries) != 1 {
			t.Fatalf("%v: expected installer conflict and no writes, got %d, %v, %v, %s", args, r.exitCode, entries, err, r.stdout)
		}
	}
}

func TestOperationLeaseInstallGuardAllowsProcessProbes(t *testing.T) {
	requireOperationTestPlatform(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".auto-mas-installing"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) int {
		r := runCLI(t, t.Context(), append([]string{"--offline", "--output", "ndjson", "--app-root", root}, args...)...)
		return r.exitCode
	}
	if code := run("version"); code != 0 {
		t.Fatalf("version exit = %d", code)
	}
	if code := run("operation", "identity", "--pid", "2147483647"); code == 0 || code == protocol.ExitCodeOperationConflict {
		t.Fatalf("process check exit = %d", code)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected process probe writes: %v, %v", entries, err)
	}
}
