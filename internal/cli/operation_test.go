package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func TestOperationLeaseProtocol(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("operation coordinator requires Windows")
	}
	root := t.TempDir()
	args := []string{"--output", "ndjson", "--app-root", root, "operation", "lease"}
	lease := runCLI(t, t.Context(), args...)
	events := parseNDJSON(t, lease.stdout)
	if lease.exitCode != 0 || len(events) != 3 {
		t.Fatalf("exit=%d events=%v stderr=%s", lease.exitCode, events, lease.stderr)
	}
	hello, acquired, result := events[0].object, events[1].object, events[2].object
	if !slices.Contains(hello["capabilities"].([]any), any(string(protocol.CapabilityOperationCoordinator))) ||
		acquired["type"] != "state" || acquired["status"] != "running" ||
		acquired["stage"] != "workspace.verify" || acquired["operationId"] != hello["operationId"] ||
		acquired["details"].(map[string]any)["leaseAcquired"] != true || result["success"] != true {
		t.Fatal(events)
	}

	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	next, err := filesystem.OpenOperationCoordinator(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Close() })
	contended := runCLI(t, t.Context(), args...)
	if contended.exitCode != protocol.ExitCodeOperationConflict {
		t.Fatalf("same root did not contend: %d %s %s", contended.exitCode, contended.stdout, contended.stderr)
	}
	for _, event := range parseNDJSON(t, contended.stdout) {
		if eventType(event) == string(protocol.TypeState) {
			t.Fatalf("unexpected lease acceptance: %s", event.raw)
		}
	}
}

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
