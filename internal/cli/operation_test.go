package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOperationCommandProtocol(t *testing.T) {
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
