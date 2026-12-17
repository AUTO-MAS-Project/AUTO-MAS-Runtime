package protocol_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

var (
	validKinds           = []string{"first_run", "existing_install_repair", "full_upgrade", "same_sdk_hot_update", "online_plugin_batch"}
	validStages          = []string{"preparing", "draining_and_preparing", "backing_up", "handoff_pending", "swapping", "verifying_boot", "rolling_back", "completed"}
	validStatuses        = []string{"in_progress", "waiting_handoff", "ready", "needs_repair", "rolled_back", "cancelled"}
	validExitReasons     = []string{"normal", "restart", "update_restart"}
	validBackupExecutors = []string{"python_online", "runtime_startup", "none"}
	validVerifiedAtStop  = []string{"pending", "reused", "rebacked_up", "created_quiescent", "not_needed"}
	validOutcomes        = []string{"none", "unsolvable", "query_incomplete", "prepare_failed", "swap_failed", "startup_failed", "cancelled"}
	validRecoveryResults = []string{"not_needed", "restored_previous", "retained_new_sdk_restored_data", "retained_current", "repair_required"}
	commitHexRE          = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type handoffManifest struct {
	SchemaVersion   int `json:"schemaVersion"`
	HandoffProtocol int `json:"handoffProtocol"`
	FixtureCount    int `json:"fixtureCount"`
	Files           []struct {
		File      string `json:"file"`
		SizeBytes int    `json:"sizeBytes"`
		SHA256    string `json:"sha256"`
	} `json:"files"`
}

type handoffRecord struct {
	SchemaVersion   int    `json:"schemaVersion"`
	HandoffProtocol int    `json:"handoffProtocol"`
	OperationID     string `json:"operationId"`
	Kind            string `json:"kind"`
	Stage           string `json:"stage"`
	Status          string `json:"status"`
	Target          *struct {
		TargetSourceCommit string `json:"targetSourceCommit"`
	} `json:"target"`
	Baseline *struct {
		SourceCommit string `json:"sourceCommit"`
	} `json:"baseline"`
	Lock *struct {
		SHA256            string `json:"sha256"`
		SizeBytes         int    `json:"sizeBytes"`
		UVVersion         string `json:"uvVersion"`
		PreservedVerbatim bool   `json:"preservedVerbatim"`
	} `json:"lock"`
	PreservedPrevious *struct {
		VenvDir   string  `json:"venvDir"`
		SourceDir *string `json:"sourceDir"`
	} `json:"preservedPrevious"`
	UserDecisions *struct {
		ConfirmedUninstalls []string `json:"confirmedUninstalls"`
	} `json:"userDecisions"`
	Backup *struct {
		Executor       string  `json:"executor"`
		CompletedAt    *string `json:"completedAt"`
		VerifiedAtStop string  `json:"verifiedAtStop"`
	} `json:"backup"`
	ProcessHandoff *struct {
		Owner *struct {
			StartedAt string `json:"startedAt"`
		} `json:"owner"`
		OldBackend *struct {
			ExitReason string `json:"exitReason"`
			ExitedAt   string `json:"exitedAt"`
		} `json:"oldBackend"`
	} `json:"processHandoff"`
	FailureEvidence *struct {
		Outcome                    string              `json:"outcome"`
		Retryable                  bool                `json:"retryable"`
		PersistAsActiveNeedsRepair *bool               `json:"persistAsActiveNeedsRepair"`
		EvidencePath               *string             `json:"evidencePath"`
		T02YanksStatus             *string             `json:"t02YanksStatus"`
		RecoveryResult             string              `json:"recoveryResult"`
		ExcludedVersions           map[string][]string `json:"excludedVersions"`
		SourceAttempts             []struct {
			Tool            string  `json:"tool"`
			ExitCode        int     `json:"exitCode"`
			T02JSONStatus   *string `json:"t02JsonStatus"`
			QueryIncomplete bool    `json:"queryIncomplete"`
			Status          string  `json:"status"`
		} `json:"sourceAttempts"`
	} `json:"failureEvidence"`
	RestoreReadOrder []string          `json:"restoreReadOrder"`
	WalkthroughSteps []json.RawMessage `json:"walkthroughSteps"`
}

type interruptedSuite struct {
	Cases map[string]struct {
		Record            handoffRecord `json:"record"`
		ObservedAtRestart *struct {
			InstallerActive       *bool `json:"installerActive"`
			TargetInstallComplete *bool `json:"targetInstallComplete"`
		} `json:"observedAtRestart"`
		ExpectedDecision struct {
			Action                           string  `json:"action"`
			CheckedBeforeActiveProtocolGuard *bool   `json:"checkedBeforeActiveProtocolGuard"`
			MutateOrDeleteRecord             *bool   `json:"mutateOrDeleteRecord"`
			ForbidUnsolvableClassification   *bool   `json:"forbidUnsolvableClassification"`
			AllowBackupOrSwap                *bool   `json:"allowBackupOrSwap"`
			AllowStartBackend                *bool   `json:"allowStartBackend"`
			RetryStage                       *string `json:"retryStage"`
			ExpectedPostRecoveryStatus       string  `json:"expectedPostRecoveryStatus"`
			ExpectedPostRecoveryResult       string  `json:"expectedPostRecoveryResult"`
			RecordSkippedCommit              string  `json:"recordSkippedCommit"`
		} `json:"expectedDecision"`
	} `json:"cases"`
}

func TestValidOperationID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value string
		want  bool
	}{
		{"01ARZ3NDEKTSV4RRFFQ69G5FAV", true},
		{"00000000000000000000000000", true},
		{"7ZZZZZZZZZZZZZZZZZZZZZZZZZ", true},
		{"", false},
		{"01ARZ3NDEKTSV4RRFFQ69G5FA", false},
		{"81ARZ3NDEKTSV4RRFFQ69G5FAV", false},
		{"01ARZ3NDEKTSV4RRFFQ69G5FAI", false},
		{"01ARZ3NDEKTSV4RRFFQ69G5FAL", false},
		{"01ARZ3NDEKTSV4RRFFQ69G5FAO", false},
		{"01ARZ3NDEKTSV4RRFFQ69G5FAU", false},
		{"01arz3ndektsv4rrffq69g5fav", false},
	}
	for _, tc := range tests {
		if got := protocol.ValidOperationID(tc.value); got != tc.want {
			t.Errorf("ValidOperationID(%q) got %v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestHandoffFixtures_ManifestULIDAndContractInvariants(t *testing.T) {
	t.Parallel()

	var manifest handoffManifest
	mustUnmarshalFixture(t, "manifest.json", &manifest)
	if manifest.SchemaVersion != 1 || manifest.HandoffProtocol != 1 || manifest.FixtureCount != 6 || len(manifest.Files) != 6 {
		t.Fatalf("manifest header got %+v, want schema=1 protocol=1 count=6", manifest)
	}
	for _, entry := range manifest.Files {
		raw := readHandoffFixture(t, entry.File)
		sum := sha256.Sum256(raw)
		if got := len(raw); got != entry.SizeBytes {
			t.Errorf("%s size got %d, want %d", entry.File, got, entry.SizeBytes)
		}
		if got := hex.EncodeToString(sum[:]); got != entry.SHA256 {
			t.Errorf("%s sha256 got %q, want %q", entry.File, got, entry.SHA256)
		}
	}

	lockBytes := readHandoffFixture(t, "native.uv.lock")
	lockSum := sha256.Sum256(lockBytes)
	lockSHA := hex.EncodeToString(lockSum[:])

	records := map[string]handoffRecord{}
	for _, name := range []string{"online-batch-success.json", "startup-handoff-success.json", "unsolvable.json", "query-incomplete.json"} {
		var rec handoffRecord
		mustUnmarshalFixture(t, name, &rec)
		records[name] = rec
	}
	var suite interruptedSuite
	mustUnmarshalFixture(t, "interrupted-handoff.json", &suite)
	for k, c := range suite.Cases {
		records["interrupted/"+k] = c.Record
	}
	if got, want := len(records), 12; got != want {
		t.Fatalf("total fixture records got %d, want %d", got, want)
	}

	seenIDs := map[string]string{}
	for label, rec := range records {
		if !protocol.ValidOperationID(rec.OperationID) {
			t.Errorf("%s operationId %q invalid ULID", label, rec.OperationID)
		}
		if prev, dup := seenIDs[rec.OperationID]; dup {
			t.Errorf("duplicate operationId %q in %s and %s", rec.OperationID, prev, label)
		}
		seenIDs[rec.OperationID] = label

		if !slices.Contains(validKinds, rec.Kind) || !slices.Contains(validStages, rec.Stage) || !slices.Contains(validStatuses, rec.Status) {
			t.Errorf("%s invalid enums: kind=%q stage=%q status=%q", label, rec.Kind, rec.Stage, rec.Status)
		}
		if rec.Target != nil && !commitHexRE.MatchString(rec.Target.TargetSourceCommit) {
			t.Errorf("%s targetSourceCommit %q invalid", label, rec.Target.TargetSourceCommit)
		}
		if rec.Baseline != nil && !commitHexRE.MatchString(rec.Baseline.SourceCommit) {
			t.Errorf("%s baseline.sourceCommit %q invalid", label, rec.Baseline.SourceCommit)
		}
		if rec.Lock != nil {
			if !rec.Lock.PreservedVerbatim || rec.Lock.UVVersion != "0.12.3" || rec.Lock.SizeBytes != len(lockBytes) || rec.Lock.SHA256 != lockSHA {
				t.Errorf("%s lock mismatch: got %+v, want size=%d sha=%s", label, rec.Lock, len(lockBytes), lockSHA)
			}
		}
		if rec.Backup != nil && (!slices.Contains(validBackupExecutors, rec.Backup.Executor) || !slices.Contains(validVerifiedAtStop, rec.Backup.VerifiedAtStop)) {
			t.Errorf("%s backup enums invalid: %+v", label, rec.Backup)
		}
		if rec.ProcessHandoff != nil && rec.ProcessHandoff.OldBackend != nil && !slices.Contains(validExitReasons, rec.ProcessHandoff.OldBackend.ExitReason) {
			t.Errorf("%s exitReason got %q, want one of %v", label, rec.ProcessHandoff.OldBackend.ExitReason, validExitReasons)
		}
		if ev := rec.FailureEvidence; ev != nil {
			if !slices.Contains(validOutcomes, ev.Outcome) || !slices.Contains(validRecoveryResults, ev.RecoveryResult) {
				t.Errorf("%s failureEvidence enums invalid: outcome=%q recovery=%q", label, ev.Outcome, ev.RecoveryResult)
			}
			for i, a := range ev.SourceAttempts {
				switch a.Tool {
				case "t02_cli":
					if a.T02JSONStatus == nil {
						t.Errorf("%s sourceAttempts[%d] missing t02JsonStatus", label, i)
						continue
					}
					wantCode := 1
					if *a.T02JSONStatus == "ok" {
						wantCode = 0
					}
					if a.ExitCode != wantCode {
						t.Errorf("%s sourceAttempts[%d] (t02_cli %q) exitCode got %d, want %d", label, i, *a.T02JSONStatus, a.ExitCode, wantCode)
					}
				case "uv":
					if a.Status == "unsolvable" && (a.ExitCode != 1 || a.QueryIncomplete) {
						t.Errorf("%s sourceAttempts[%d] (uv unsolvable) got exit=%d incomplete=%v, want 1/false", label, i, a.ExitCode, a.QueryIncomplete)
					}
				default:
					t.Errorf("%s sourceAttempts[%d].tool got %q, want t02_cli or uv", label, i, a.Tool)
				}
			}
		}
	}
}

func TestHandoffFixtures_WalkthroughsAndInterruptedCases(t *testing.T) {
	t.Parallel()

	var online, startup, unsolvable, qi handoffRecord
	mustUnmarshalFixture(t, "online-batch-success.json", &online)
	mustUnmarshalFixture(t, "startup-handoff-success.json", &startup)
	mustUnmarshalFixture(t, "unsolvable.json", &unsolvable)
	mustUnmarshalFixture(t, "query-incomplete.json", &qi)

	if online.Backup.Executor != "python_online" || online.Backup.VerifiedAtStop != "reused" ||
		!parseUTC(t, *online.Backup.CompletedAt).Before(parseUTC(t, online.ProcessHandoff.OldBackend.ExitedAt)) ||
		online.PreservedPrevious == nil || len(online.RestoreReadOrder) == 0 || len(online.WalkthroughSteps) == 0 {
		t.Errorf("online-batch-success walkthrough invariants failed")
	}

	if startup.Backup.Executor != "runtime_startup" || startup.Backup.VerifiedAtStop != "created_quiescent" ||
		!parseUTC(t, startup.ProcessHandoff.OldBackend.ExitedAt).Before(parseUTC(t, startup.ProcessHandoff.Owner.StartedAt)) ||
		!parseUTC(t, startup.ProcessHandoff.Owner.StartedAt).Before(parseUTC(t, *startup.Backup.CompletedAt)) ||
		startup.PreservedPrevious == nil || startup.PreservedPrevious.SourceDir == nil || len(startup.RestoreReadOrder) == 0 {
		t.Errorf("startup-handoff-success walkthrough invariants failed")
	}

	if unsolvable.FailureEvidence.Outcome != "unsolvable" || unsolvable.FailureEvidence.Retryable ||
		unsolvable.FailureEvidence.PersistAsActiveNeedsRepair == nil || *unsolvable.FailureEvidence.PersistAsActiveNeedsRepair ||
		len(unsolvable.UserDecisions.ConfirmedUninstalls) != 0 {
		t.Errorf("unsolvable invariants failed")
	}

	if qi.FailureEvidence.Outcome != "query_incomplete" || qi.FailureEvidence.EvidencePath != nil ||
		qi.FailureEvidence.PersistAsActiveNeedsRepair == nil || !*qi.FailureEvidence.PersistAsActiveNeedsRepair ||
		len(qi.FailureEvidence.ExcludedVersions) != 2 {
		t.Errorf("query-incomplete invariants failed")
	}

	var suite interruptedSuite
	mustUnmarshalFixture(t, "interrupted-handoff.json", &suite)
	wantCases := []string{
		"downgradeBlocked", "unknownProtocol", "baselineDrifted",
		"interruptedHandoffResume", "fullUpgradeInstalledTakeover",
		"installerIncompleteBlocksTakeover", "failedSwapRollback",
		"uvExitOneArtifactReadFailed",
	}
	if len(suite.Cases) != len(wantCases) {
		t.Fatalf("len(cases) got %d, want %d", len(suite.Cases), len(wantCases))
	}
	for _, k := range wantCases {
		if _, ok := suite.Cases[k]; !ok {
			t.Fatalf("missing interrupted case %q", k)
		}
	}
	if d := suite.Cases["downgradeBlocked"].ExpectedDecision; d.CheckedBeforeActiveProtocolGuard == nil || !*d.CheckedBeforeActiveProtocolGuard {
		t.Error("downgradeBlocked must be checked before active.json protocol guard")
	}
	if d := suite.Cases["unknownProtocol"].ExpectedDecision; d.MutateOrDeleteRecord == nil || *d.MutateOrDeleteRecord {
		t.Error("unknownProtocol must preserve record untouched")
	}
	if got := *suite.Cases["baselineDrifted"].ExpectedDecision.RetryStage; got != "preparing" {
		t.Errorf("baselineDrifted retryStage got %q, want preparing", got)
	}
	if c := suite.Cases["interruptedHandoffResume"]; c.Record.Backup == nil ||
		c.Record.Backup.Executor != "python_online" ||
		!parseUTC(t, *c.Record.Backup.CompletedAt).Before(parseUTC(t, c.Record.ProcessHandoff.OldBackend.ExitedAt)) ||
		c.ExpectedDecision.RetryStage == nil || *c.ExpectedDecision.RetryStage != "swapping" {
		t.Error("interruptedHandoffResume requires valid python_online backup (completedAt < exitedAt) -> swapping")
	}
	if c := suite.Cases["fullUpgradeInstalledTakeover"]; c.ObservedAtRestart == nil ||
		c.ObservedAtRestart.InstallerActive == nil || *c.ObservedAtRestart.InstallerActive ||
		c.ObservedAtRestart.TargetInstallComplete == nil || !*c.ObservedAtRestart.TargetInstallComplete ||
		c.ExpectedDecision.RetryStage == nil || *c.ExpectedDecision.RetryStage != "preparing" ||
		c.ExpectedDecision.Action != "resolve_and_verify_confirmation" {
		t.Error("fullUpgradeInstalledTakeover requires installerActive=false, targetInstallComplete=true -> preparing")
	}
	if c := suite.Cases["installerIncompleteBlocksTakeover"]; c.ObservedAtRestart == nil ||
		c.ObservedAtRestart.InstallerActive == nil || !*c.ObservedAtRestart.InstallerActive ||
		c.ObservedAtRestart.TargetInstallComplete == nil || *c.ObservedAtRestart.TargetInstallComplete ||
		c.ExpectedDecision.AllowBackupOrSwap == nil || *c.ExpectedDecision.AllowBackupOrSwap ||
		c.ExpectedDecision.AllowStartBackend == nil || *c.ExpectedDecision.AllowStartBackend ||
		c.ExpectedDecision.RetryStage != nil {
		t.Error("installerIncompleteBlocksTakeover must forbid backup/swap and backend start when install incomplete")
	}
	if c := suite.Cases["failedSwapRollback"]; c.Record.Status == "rolled_back" ||
		c.Record.FailureEvidence == nil || c.Record.FailureEvidence.RecoveryResult == "restored_previous" ||
		c.Record.Backup == nil ||
		c.Record.Backup.Executor != "runtime_startup" || c.Record.Backup.VerifiedAtStop != "created_quiescent" ||
		c.ExpectedDecision.RetryStage == nil || *c.ExpectedDecision.RetryStage != "rolling_back" ||
		c.ExpectedDecision.ExpectedPostRecoveryStatus != "rolled_back" ||
		c.ExpectedDecision.Action != "restore_at_stop_then_recheck_yanks" ||
		c.ExpectedDecision.ExpectedPostRecoveryResult != "restored_previous" ||
		c.ExpectedDecision.RecordSkippedCommit == "" {
		t.Errorf("failedSwapRollback invariants failed: status=%q backup=%+v decision=%+v", c.Record.Status, c.Record.Backup, c.ExpectedDecision)
	}
	if c := suite.Cases["uvExitOneArtifactReadFailed"]; c.Record.FailureEvidence.Outcome != "query_incomplete" ||
		c.ExpectedDecision.ForbidUnsolvableClassification == nil || !*c.ExpectedDecision.ForbidUnsolvableClassification {
		t.Error("uvExitOneArtifactReadFailed must classify as query_incomplete and forbid unsolvable")
	}
}

func readHandoffFixture(t *testing.T, name string) []byte {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(source), "..", "..", "testdata", "handoff", name))
	if err != nil {
		t.Fatalf("read testdata/handoff/%s: %v", name, err)
	}
	return data
}

func mustUnmarshalFixture(t *testing.T, name string, dst any) {
	t.Helper()
	if err := json.Unmarshal(readHandoffFixture(t, name), dst); err != nil {
		t.Fatalf("unmarshal testdata/handoff/%s: %v", name, err)
	}
}

func parseUTC(t *testing.T, raw string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("parse RFC3339 %q: %v", raw, err)
	}
	return ts
}
