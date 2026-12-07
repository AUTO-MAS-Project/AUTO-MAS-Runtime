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
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

var (
	commitHexPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	appVersionRegex  = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-(?:alpha|beta|rc)\.[0-9]+)?$`)
	pep440SDKRegex   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:(?:a|b|rc)[0-9]+)?(?:\.dev[0-9]+)?$`)

	validHandoffKinds = []string{
		"first_run",
		"existing_install_repair",
		"full_upgrade",
		"same_sdk_hot_update",
		"online_plugin_batch",
	}

	validHandoffStages = []string{
		"initialized",
		"metadata_checking",
		"solving",
		"preview_ready",
		"awaiting_confirmation",
		"draining_and_preparing",
		"backing_up",
		"stopping_backend",
		"installer_handoff",
		"waiting_restart_handoff",
		"verifying_handoff",
		"swapping",
		"starting_backend",
		"migrating_and_loading",
		"settling",
		"rolling_back",
		"completed",
	}

	validHandoffStatuses = []string{
		"in_progress",
		"waiting_confirmation",
		"waiting_handoff",
		"waiting_restart",
		"ready",
		"rolled_back",
		"needs_repair",
		"cancelled",
		"aborted",
	}

	validBackupExecutors = []string{
		"none",
		"python_online",
		"runtime_startup",
	}

	validBackupVerifiedAtStop = []string{
		"pending",
		"reused",
		"rebacked_up",
		"created_quiescent",
		"invalid",
	}

	validBackendExitReasons = []string{
		"normal",
		"restart",
		"update_restart",
	}

	validFailureOutcomes = []string{
		"none",
		"unsolvable",
		"query_incomplete",
		"verification_failed",
		"swap_failed",
		"startup_failed",
		"restore_failed",
	}

	validHealthFailureStages = []string{
		"pre_config_restore",
		"plugin_load",
		"config_migration",
		"business_start",
	}

	validRecoveryResults = []string{
		"not_needed",
		"restored_previous",
		"kept_new_sdk_restored_data",
		"needs_manual_repair",
	}

	appVersionToSDK = map[string]string{
		"v5.9.0":         "5.9.0",
		"v5.10.0-beta.1": "5.10.0b1",
		"v5.10.0-beta.2": "5.10.0b2",
	}
)

type handoffManifestFixture struct {
	SchemaVersion   int                        `json:"schemaVersion"`
	HandoffProtocol int                        `json:"handoffProtocol"`
	FixtureCount    int                        `json:"fixtureCount"`
	Files           []handoffManifestFileEntry `json:"files"`
}

type handoffManifestFileEntry struct {
	File      string `json:"file"`
	SizeBytes int    `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

type handoffPendingIntentFixture struct {
	AttemptSeq             int     `json:"attemptSeq"`
	Step                   string  `json:"step"`
	TargetStage            string  `json:"targetStage"`
	IssuedAt               string  `json:"issuedAt"`
	ExpectedArtifactDigest *string `json:"expectedArtifactDigest"`
}

type handoffRuntimeReceiptFixture struct {
	SchemaVersion  int    `json:"schemaVersion"`
	OperationID    string `json:"operationId"`
	AttemptSeq     int    `json:"attemptSeq"`
	Step           string `json:"step"`
	Status         string `json:"status"`
	Outcome        string `json:"outcome"`
	ArtifactDigest string `json:"artifactDigest"`
	WrittenAt      string `json:"writtenAt"`
}

type handoffRecordFixture struct {
	SchemaVersion    int                          `json:"schemaVersion"`
	HandoffProtocol  int                          `json:"handoffProtocol"`
	Scenario         string                       `json:"scenario"`
	OperationID      string                       `json:"operationId"`
	AttemptSeq       int                          `json:"attemptSeq"`
	PendingIntent    *handoffPendingIntentFixture `json:"pendingIntent"`
	Kind             string                       `json:"kind"`
	Stage            string                       `json:"stage"`
	Status           string                       `json:"status"`
	Writer           string                       `json:"writer"`
	Target           *handoffTargetFixture        `json:"target"`
	Baseline         *handoffBaselineFixture      `json:"baseline"`
	Lock             *handoffLockFixture          `json:"lock"`
	Candidate        *handoffCandidateFixture     `json:"candidate"`
	UserDecisions    *handoffDecisionsFixture     `json:"userDecisions"`
	Backup           *handoffBackupFixture        `json:"backup"`
	ProcessHandoff   *handoffProcessFixture       `json:"processHandoff"`
	FailureEvidence  *handoffFailureFixture       `json:"failureEvidence"`
	RestoreReadOrder []string                     `json:"restoreReadOrder"`
	WalkthroughSteps []handoffWalkthroughStep     `json:"walkthroughSteps"`
}

type handoffTargetFixture struct {
	AppVersion               string `json:"appVersion"`
	OriginAppVersion         string `json:"originAppVersion"`
	LastSuccessfulAppVersion string `json:"lastSuccessfulAppVersion"`
	SDKVersion               string `json:"sdkVersion"`
	TargetSourceCommit       string `json:"targetSourceCommit"`
}

type handoffBaselineFixture struct {
	AppVersion               string `json:"appVersion"`
	SDKVersion               string `json:"sdkVersion"`
	SourceCommit             string `json:"sourceCommit"`
	EnvironmentDigest        string `json:"environmentDigest"`
	InstalledPluginsDigest   string `json:"installedPluginsDigest"`
	RevocationSnapshotDigest string `json:"revocationSnapshotDigest"`
}

type handoffPreSwapEnvFixture struct {
	SDKVersion               string `json:"sdkVersion"`
	SourceCommit             string `json:"sourceCommit"`
	EnvironmentDigest        string `json:"environmentDigest"`
	InstalledPluginsDigest   string `json:"installedPluginsDigest"`
	RevocationSnapshotDigest string `json:"revocationSnapshotDigest"`
}

type handoffPostSwapIdentityFixture struct {
	AppVersion      string `json:"appVersion"`
	SDKVersion      string `json:"sdkVersion"`
	SourceCommit    string `json:"sourceCommit"`
	CandidateDigest string `json:"candidateDigest"`
}

type handoffLockFixture struct {
	Path              string `json:"path"`
	FixtureFile       string `json:"fixtureFile"`
	SHA256            string `json:"sha256"`
	SizeBytes         int    `json:"sizeBytes"`
	UVVersion         string `json:"uvVersion"`
	PreservedVerbatim bool   `json:"preservedVerbatim"`
}

type handoffCandidateFixture struct {
	VenvDir         string  `json:"venvDir"`
	StagedSourceDir *string `json:"stagedSourceDir"`
	InstallerPath   *string `json:"installerPath"`
	InstallerSHA256 *string `json:"installerSha256"`
	CandidateDigest string  `json:"candidateDigest"`
	VerifiedAt      string  `json:"verifiedAt"`
}

type handoffDecisionsFixture struct {
	InFlightTaskPolicy  *string  `json:"inFlightTaskPolicy"`
	ConfirmedUninstalls []string `json:"confirmedUninstalls"`
}

type handoffBackupFixture struct {
	Executor                        string   `json:"executor"`
	BackupID                        *string  `json:"backupId"`
	Directories                     []string `json:"directories"`
	SQLiteSnapshotSelfContained     bool     `json:"sqliteSnapshotSelfContained"`
	SQLiteSnapshotMethod            *string  `json:"sqliteSnapshotMethod"`
	PreBackupWatermark              *string  `json:"preBackupWatermark"`
	PostBackupWatermark             *string  `json:"postBackupWatermark"`
	WriteWatermark                  *string  `json:"writeWatermark"`
	WatermarkIntervalProven         bool     `json:"watermarkIntervalProven"`
	CompletedAt                     *string  `json:"completedAt"`
	VerifiedAtStop                  string   `json:"verifiedAtStop"`
	RestoreRequiredBeforeConfigLoad bool     `json:"restoreRequiredBeforeConfigLoad"`
}

type handoffProcessFixture struct {
	ChangeGateOwnerID *string                   `json:"changeGateOwnerId"`
	Owner             *handoffOwnerFixture      `json:"owner"`
	PreviousOwner     *handoffOwnerFixture      `json:"previousOwner"`
	OldBackend        *handoffOldBackendFixture `json:"oldBackend"`
	Installer         *handoffInstallerFixture  `json:"installer"`
}

type handoffOwnerFixture struct {
	PID        int    `json:"pid"`
	StartedAt  string `json:"startedAt"`
	Executable string `json:"executable"`
}

type handoffOldBackendFixture struct {
	PID                 int     `json:"pid"`
	StartedAt           string  `json:"startedAt"`
	ExitReason          string  `json:"exitReason"`
	TimedResumeFrom     string  `json:"timedResumeFrom"`
	ExitedAt            string  `json:"exitedAt"`
	QuiescentVerifiedAt *string `json:"quiescentVerifiedAt"`
}

type handoffInstallerFixture struct {
	PID                int    `json:"pid"`
	StartedAt          string `json:"startedAt"`
	Executable         string `json:"executable"`
	HandoffPath        string `json:"handoffPath"`
	LockPath           string `json:"lockPath"`
	GraceWindowSeconds int    `json:"graceWindowSeconds"`
	LaunchedAt         string `json:"launchedAt"`
	CompletedAt        string `json:"completedAt"`
	ExitedAt           string `json:"exitedAt"`
	ReceiptPath        string `json:"receiptPath"`
}

type handoffFailureFixture struct {
	Outcome          string                  `json:"outcome"`
	FailedStage      *string                 `json:"failedStage"`
	Code             string                  `json:"code"`
	Retryable        bool                    `json:"retryable"`
	T02CatalogStatus *string                 `json:"t02CatalogStatus"`
	T02YanksStatus   *string                 `json:"t02YanksStatus"`
	T02QueryCommand  *string                 `json:"t02QueryCommand"`
	T02QueryStatus   *string                 `json:"t02QueryStatus"`
	SourceAttempts   []handoffSourceAttempt  `json:"sourceAttempts"`
	MissingPackages  []json.RawMessage       `json:"missingPackages"`
	Conflicts        []json.RawMessage       `json:"conflicts"`
	RevokedPackages  []handoffRevokedPackage `json:"revokedPackages"`
	ExcludedVersions map[string][]string     `json:"excludedVersions"`
	RecoveryResult   string                  `json:"recoveryResult"`
}

type handoffSourceAttempt struct {
	Tool            string  `json:"tool"`
	Source          string  `json:"source"`
	ExitCode        int     `json:"exitCode"`
	T02JSONStatus   *string `json:"t02JsonStatus"`
	QueryIncomplete bool    `json:"queryIncomplete"`
	Status          string  `json:"status"`
}

type handoffRevokedPackage struct {
	PackageName               string `json:"packageName"`
	Version                   string `json:"version"`
	Source                    string `json:"source"`
	RetainedFromPriorSnapshot bool   `json:"retainedFromPriorSnapshot"`
}

type handoffWalkthroughStep struct {
	Step  int    `json:"step"`
	Stage string `json:"stage"`
	Actor string `json:"actor"`
}

type interruptedHandoffSuiteFixture struct {
	SchemaVersion   int                                      `json:"schemaVersion"`
	HandoffProtocol int                                      `json:"handoffProtocol"`
	Scenario        string                                   `json:"scenario"`
	Cases           map[string]interruptedHandoffCaseFixture `json:"cases"`
}

type interruptedHandoffCaseFixture struct {
	Description       string                    `json:"description"`
	Record            handoffRecordFixture      `json:"record"`
	ObservedAtRestart *handoffObservedAtRestart `json:"observedAtRestart"`
	ExpectedDecision  handoffExpectedDecision   `json:"expectedDecision"`
}

type handoffObservedAtRestart struct {
	OperationLockAcquired                   bool                            `json:"operationLockAcquired"`
	InstallerHandoffState                   string                          `json:"installerHandoffState"`
	InstallerIdentityRecorded               *bool                           `json:"installerIdentityRecorded"`
	WithinGraceWindow                       *bool                           `json:"withinGraceWindow"`
	InstallerLockHeld                       *bool                           `json:"installerLockHeld"`
	InstallerProcessAlive                   *bool                           `json:"installerProcessAlive"`
	InstallerReceiptPresent                 *bool                           `json:"installerReceiptPresent"`
	InstallerReceiptStatus                  string                          `json:"installerReceiptStatus"`
	InstalledFilesIntegrityVerified         *bool                           `json:"installedFilesIntegrityVerified"`
	OwnerPIDAlive                           bool                            `json:"ownerPidAlive"`
	OwnerPIDActualStartedAt                 string                          `json:"ownerPidActualStartedAt"`
	CurrentAppVersion                       string                          `json:"currentAppVersion"`
	AuthoritativeElectronInitializedVersion string                          `json:"authoritativeElectronInitializedVersion"`
	CurrentBaseline                         *handoffBaselineFixture         `json:"currentBaseline"`
	CurrentPreSwapEnvironment               *handoffPreSwapEnvFixture       `json:"currentPreSwapEnvironment"`
	CurrentPostSwapIdentity                 *handoffPostSwapIdentityFixture `json:"currentPostSwapIdentity"`
	RuntimeReceiptOnDisk                    *handoffRuntimeReceiptFixture   `json:"runtimeReceiptOnDisk"`
	DiskSwapState                           string                          `json:"diskSwapState"`
	ActiveCandidateDigest                   string                          `json:"activeCandidateDigest"`
	CurrentQuiescentWatermark               string                          `json:"currentQuiescentWatermark"`
	NonWriteProven                          *bool                           `json:"nonWriteProven"`
	QuiescentDiskWatermark                  string                          `json:"quiescentDiskWatermark"`
}

type handoffExpectedDecision struct {
	Classification                        string   `json:"classification"`
	OwnerIdentityStatus                   string   `json:"ownerIdentityStatus"`
	StageFamily                           string   `json:"stageFamily"`
	BaselineMatched                       bool     `json:"baselineMatched"`
	ExpectedAppVersionSwitched            bool     `json:"expectedAppVersionSwitched"`
	PreSwapEnvironmentMatched             bool     `json:"preSwapEnvironmentMatched"`
	InstallerTakeoverSynthesized          *bool    `json:"installerTakeoverSynthesized"`
	TakeoverRecordTarget                  string   `json:"takeoverRecordTarget"`
	ForbidElectronWritingInstallerReceipt *bool    `json:"forbidElectronWritingInstallerReceipt"`
	AllowConcurrentRetryOrCancel          *bool    `json:"allowConcurrentRetryOrCancel"`
	AllowStartBackend                     *bool    `json:"allowStartBackend"`
	PostSwapIdentityMatched               bool     `json:"postSwapIdentityMatched"`
	DriftedFields                         []string `json:"driftedFields"`
	RejectedStaleAttemptSeq               int      `json:"rejectedStaleAttemptSeq"`
	ConsumedAttemptSeq                    int      `json:"consumedAttemptSeq"`
	ReconciledStage                       string   `json:"reconciledStage"`
	ReexecuteSwap                         *bool    `json:"reexecuteSwap"`
	AllowDirectRestart                    *bool    `json:"allowDirectRestart"`
	AllowReuseOnlineBackup                *bool    `json:"allowReuseOnlineBackup"`
	RequiredVerifiedAtStop                string   `json:"requiredVerifiedAtStop"`
	MigrationReentrancyProven             *bool    `json:"migrationReentrancyProven"`
	Action                                string   `json:"action"`
	RetryStage                            *string  `json:"retryStage"`
	PreserveExistingEnvironmentOnCancel   bool     `json:"preserveExistingEnvironmentOnCancel"`
	PreserveExistingEnvironment           *bool    `json:"preserveExistingEnvironment"`
	MutateOrDeleteRecord                  *bool    `json:"mutateOrDeleteRecord"`
	MutateOrDeleteCandidate               *bool    `json:"mutateOrDeleteCandidate"`
	RequiresFreshUserConfirmation         bool     `json:"requiresFreshUserConfirmation"`
	MappedOutcome                         string   `json:"mappedOutcome"`
	ForbidUnsolvableClassification        *bool    `json:"forbidUnsolvableClassification"`
	ForbidQueryIncompleteClassification   *bool    `json:"forbidQueryIncompleteClassification"`
	RestoreReadOrder                      []string `json:"restoreReadOrder"`
}

// TestValidOperationID 校验 ValidOperationID 对规范 ULID 与各类非法输入的边界判定。
func TestValidOperationID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "valid-standard", value: "01ARZ3NDEKTSV4RRFFQ69G5FAV", want: true},
		{name: "valid-fixture-ulid", value: "01K9T1B000A1B2C3D4E5F6G7H8", want: true},
		{name: "valid-min-boundary", value: "00000000000000000000000000", want: true},
		{name: "valid-max-first-char-7", value: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", want: true},
		{name: "invalid-empty", value: "", want: false},
		{name: "invalid-length-25", value: "01ARZ3NDEKTSV4RRFFQ69G5FA", want: false},
		{name: "invalid-length-27", value: "01ARZ3NDEKTSV4RRFFQ69G5FAVV", want: false},
		{name: "invalid-first-char-8", value: "81ARZ3NDEKTSV4RRFFQ69G5FAV", want: false},
		{name: "invalid-first-char-Z", value: "Z1ARZ3NDEKTSV4RRFFQ69G5FAV", want: false},
		{name: "invalid-crockford-I", value: "01ARZ3NDEKTSV4RRFFQ69G5FAI", want: false},
		{name: "invalid-crockford-L", value: "01ARZ3NDEKTSV4RRFFQ69G5FAL", want: false},
		{name: "invalid-crockford-O", value: "01ARZ3NDEKTSV4RRFFQ69G5FAO", want: false},
		{name: "invalid-crockford-U", value: "01ARZ3NDEKTSV4RRFFQ69G5FAU", want: false},
		{name: "invalid-lowercase", value: "01arz3ndektsv4rrffq69g5fav", want: false},
		{name: "invalid-hyphen-uuid", value: "550e8400-e29b-41d4-a716-446655440000", want: false},
		{name: "invalid-non-ascii", value: "01ARZ3NDEKTSV4RRFFQ69G5FA中", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := protocol.ValidOperationID(tc.value); got != tc.want {
				t.Errorf("ValidOperationID(%q) got %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

// TestHandoffFixtures_Manifest 校验 manifest.json 索引的全部 6 个共享样例文件名、字节长度与 SHA-256 均与磁盘文件一致。
func TestHandoffFixtures_Manifest(t *testing.T) {
	t.Parallel()

	var manifest handoffManifestFixture
	if err := json.Unmarshal(readHandoffFixture(t, "manifest.json"), &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json got err %v, want nil", err)
	}
	if manifest.SchemaVersion != 1 || manifest.HandoffProtocol != 1 {
		t.Errorf("manifest versions got (schema:%d, protocol:%d), want (1, 1)", manifest.SchemaVersion, manifest.HandoffProtocol)
	}
	if manifest.FixtureCount != 6 {
		t.Errorf("manifest.fixtureCount got %d, want 6", manifest.FixtureCount)
	}
	if len(manifest.Files) != manifest.FixtureCount {
		t.Fatalf("len(manifest.files) got %d, want %d", len(manifest.Files), manifest.FixtureCount)
	}

	wantFiles := []string{
		"interrupted-handoff.json",
		"native.uv.lock",
		"online-batch-success.json",
		"query-incomplete.json",
		"startup-handoff-success.json",
		"unsolvable.json",
	}
	gotFiles := make([]string, 0, len(manifest.Files))
	for _, entry := range manifest.Files {
		gotFiles = append(gotFiles, entry.File)
		raw := readHandoffFixture(t, entry.File)
		sum := sha256.Sum256(raw)
		gotSHA := hex.EncodeToString(sum[:])
		if gotSize := len(raw); gotSize != entry.SizeBytes {
			t.Errorf("manifest %s sizeBytes got %d on disk, want %d", entry.File, gotSize, entry.SizeBytes)
		}
		if gotSHA != entry.SHA256 {
			t.Errorf("manifest %s sha256 got %q on disk, want %q", entry.File, gotSHA, entry.SHA256)
		}
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Errorf("manifest.files order got %v, want %v", gotFiles, wantFiles)
	}
}

// TestHandoffFixtures_OperationIDAndNativeLock 校验全部 23 条记录（4 独立样例 + 19 中断/边界用例）的
// ULID 全局唯一性与合法性、冻结枚举、版本与 Commit 格式一致性、隔离候选路径以及固定 uv 0.12.3 原生锁逐字节校验。
func TestHandoffFixtures_OperationIDAndNativeLock(t *testing.T) {
	t.Parallel()

	lockBytes := readHandoffFixture(t, "native.uv.lock")
	sum := sha256.Sum256(lockBytes)
	wantSHA256 := hex.EncodeToString(sum[:])
	wantSize := len(lockBytes)
	if wantSize != 161900 {
		t.Fatalf("native.uv.lock byte size got %d, want 161900", wantSize)
	}
	const pinnedLockSHA = "1159e07a4b766779f9a9e12f857428aea72497216e7387e1e227af547e72e2a6"
	if wantSHA256 != pinnedLockSHA {
		t.Fatalf("native.uv.lock sha256 got %q, want %q", wantSHA256, pinnedLockSHA)
	}

	type recordExpectation struct {
		name              string
		record            handoffRecordFixture
		wantLock          bool
		wantCandidate     bool
		wantSchemaVersion int
		wantHandoffProto  int
		malformedRecord   bool
	}

	suite := parseInterruptedHandoffSuite(t, "interrupted-handoff.json")
	if got, want := len(suite.Cases), 19; got != want {
		t.Fatalf("len(interrupted-handoff.json cases) got %d, want %d", got, want)
	}

	expectations := []recordExpectation{
		{
			name:              "online-batch-success",
			record:            parseHandoffRecord(t, "online-batch-success.json"),
			wantLock:          true,
			wantCandidate:     true,
			wantSchemaVersion: 1,
			wantHandoffProto:  1,
		},
		{
			name:              "startup-handoff-success",
			record:            parseHandoffRecord(t, "startup-handoff-success.json"),
			wantLock:          true,
			wantCandidate:     true,
			wantSchemaVersion: 1,
			wantHandoffProto:  1,
		},
		{
			name:              "unsolvable",
			record:            parseHandoffRecord(t, "unsolvable.json"),
			wantLock:          false,
			wantCandidate:     false,
			wantSchemaVersion: 1,
			wantHandoffProto:  1,
		},
		{
			name:              "query-incomplete",
			record:            parseHandoffRecord(t, "query-incomplete.json"),
			wantLock:          false,
			wantCandidate:     false,
			wantSchemaVersion: 1,
			wantHandoffProto:  1,
		},
	}

	interruptedSpecs := []struct {
		key               string
		wantLock          bool
		wantCandidate     bool
		wantSchemaVersion int
		wantHandoffProto  int
		malformedRecord   bool
	}{
		{key: "interruptedAtVerifyingHandoff", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "unknownSchemaVersionOnly", wantLock: false, wantCandidate: false, wantSchemaVersion: 99, wantHandoffProto: 1},
		{key: "unknownHandoffProtocolOnly", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 0},
		{key: "malformedKnownVersionRecord", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 1, malformedRecord: true},
		{key: "downgradeBlockedRecord", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "baselineDriftedRecord", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "fullUpgradeInstalledBeforeSwap", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "installerOverwrittenWithoutReceipt", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "crashAfterInstallerSpawnBeforeIdentityWrite", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "fullUpgradeSwappedBeforeSettle", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "crashAfterSwapBeforeReceipt", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "staleRuntimeReceiptRejected", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "matchingRuntimeReceiptAdvancesActive", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "crashWhileStartingBackendAfterMigrationWrite", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "onlineBackupMutatedBeforeWatermark", wantLock: true, wantCandidate: true, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "failedSwapRollbackReadOrder", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "catalogReleaseManifestMissing", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "yankedCompleteUnsolvable", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 1},
		{key: "uvExitOneArtifactReadFailed", wantLock: false, wantCandidate: false, wantSchemaVersion: 1, wantHandoffProto: 1},
	}

	for _, spec := range interruptedSpecs {
		entry, ok := suite.Cases[spec.key]
		if !ok {
			t.Fatalf("interrupted-handoff.json case %q got absent, want present", spec.key)
		}
		expectations = append(expectations, recordExpectation{
			name:              "interrupted/" + spec.key,
			record:            entry.Record,
			wantLock:          spec.wantLock,
			wantCandidate:     spec.wantCandidate,
			wantSchemaVersion: spec.wantSchemaVersion,
			wantHandoffProto:  spec.wantHandoffProto,
			malformedRecord:   spec.malformedRecord,
		})
	}

	if got, want := len(expectations), 23; got != want {
		t.Fatalf("total validated records got %d, want %d", got, want)
	}

	seenOperationIDs := make(map[string]string, len(expectations))
	for _, tc := range expectations {
		if prev, duplicated := seenOperationIDs[tc.record.OperationID]; duplicated {
			t.Errorf("operationId %q got duplicated in %s and %s, want globally unique ULIDs", tc.record.OperationID, prev, tc.name)
		}
		seenOperationIDs[tc.record.OperationID] = tc.name

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			record := tc.record
			if got := protocol.ValidOperationID(record.OperationID); !got {
				t.Fatalf("%s operationId %q ValidOperationID got false, want true", tc.name, record.OperationID)
			}
			if record.SchemaVersion != tc.wantSchemaVersion || record.HandoffProtocol != tc.wantHandoffProto {
				t.Errorf("%s versions got (schema:%d, protocol:%d), want (%d, %d)", tc.name, record.SchemaVersion, record.HandoffProtocol, tc.wantSchemaVersion, tc.wantHandoffProto)
			}

			if !tc.malformedRecord {
				assertRecordFrozenEnums(t, tc.name, record)
			}
			assertVersionAndCommitFormats(t, tc.name, record)

			if tc.wantLock {
				assertNativeLockMatches(t, tc.name, record.OperationID, record.Lock, wantSHA256, wantSize)
			} else if record.Lock != nil {
				t.Errorf("%s lock got %+v, want nil", tc.name, record.Lock)
			}

			if tc.wantCandidate {
				assertCandidateIsolated(t, tc.name, record.OperationID, record.Candidate)
			} else if record.Candidate != nil {
				t.Errorf("%s candidate got %+v, want nil", tc.name, record.Candidate)
			}

			if record.Backup != nil && record.Backup.BackupID != nil {
				if got, want := *record.Backup.BackupID, record.OperationID; got != want {
					t.Errorf("%s backup.backupId got %q, want %q", tc.name, got, want)
				}
			}
		})
	}
}

// TestHandoffFixtures_SuccessPaths 校验在线批次与启动接管两条成功路径的连续写冻结屏障水印、
// 备份自包含标记、安装器锁空窗元数据与全链路时序、隔离候选路径、6 步还原顺序以及演练步骤全集。
func TestHandoffFixtures_SuccessPaths(t *testing.T) {
	t.Parallel()

	t.Run("online-batch-success", func(t *testing.T) {
		t.Parallel()

		record := parseHandoffRecord(t, "online-batch-success.json")
		if record.Backup == nil || record.ProcessHandoff == nil || record.ProcessHandoff.OldBackend == nil {
			t.Fatalf("online-batch-success.json backup/processHandoff got nil, want non-nil")
		}
		if got, want := record.Backup.Executor, "python_online"; got != want {
			t.Errorf("backup.executor got %q, want %q", got, want)
		}
		if got, want := record.Backup.VerifiedAtStop, "reused"; got != want {
			t.Errorf("backup.verifiedAtStop got %q, want %q", got, want)
		}
		if !record.Backup.SQLiteSnapshotSelfContained {
			t.Error("backup.sqliteSnapshotSelfContained got false, want true")
		}
		if record.Backup.SQLiteSnapshotMethod == nil || *record.Backup.SQLiteSnapshotMethod != "sqlite_online_backup" {
			t.Errorf("backup.sqliteSnapshotMethod got %v, want %q", record.Backup.SQLiteSnapshotMethod, "sqlite_online_backup")
		}
		assertBackupWatermarkIntervalValid(t, "online-batch-success", record.Backup)

		wantGateOwner := "operation:" + record.OperationID
		if record.ProcessHandoff.ChangeGateOwnerID == nil || *record.ProcessHandoff.ChangeGateOwnerID != wantGateOwner {
			t.Errorf("processHandoff.changeGateOwnerId got %v, want %q", record.ProcessHandoff.ChangeGateOwnerID, wantGateOwner)
		}
		if record.Backup.CompletedAt == nil {
			t.Fatal("backup.completedAt got nil, want RFC3339 timestamp")
		}
		backupCompletedAt := parseRFC3339(t, "online-batch-success backup.completedAt", *record.Backup.CompletedAt)
		oldBackendExitedAt := parseRFC3339(t, "online-batch-success oldBackend.exitedAt", record.ProcessHandoff.OldBackend.ExitedAt)
		if !backupCompletedAt.Before(oldBackendExitedAt) {
			t.Errorf("online-batch-success backup.completedAt got %s, want strictly before oldBackend.exitedAt %s", backupCompletedAt, oldBackendExitedAt)
		}

		assertPreConfigRestoreReadOrder(t, "online-batch-success.json", record.RestoreReadOrder)
		assertWalkthroughStages(t, "online-batch-success.json", record.WalkthroughSteps, []string{
			"solving",
			"draining_and_preparing",
			"backing_up",
			"stopping_backend",
			"verifying_handoff",
			"swapping",
			"migrating_and_loading",
			"completed",
		})
	})

	t.Run("startup-handoff-success", func(t *testing.T) {
		t.Parallel()

		record := parseHandoffRecord(t, "startup-handoff-success.json")
		if record.Target == nil || record.Candidate == nil || record.Backup == nil || record.ProcessHandoff == nil ||
			record.ProcessHandoff.Owner == nil || record.ProcessHandoff.PreviousOwner == nil ||
			record.ProcessHandoff.OldBackend == nil || record.ProcessHandoff.Installer == nil {
			t.Fatalf("startup-handoff-success.json required handoff sections got nil, want non-nil")
		}
		if got, want := record.Backup.Executor, "runtime_startup"; got != want {
			t.Errorf("backup.executor got %q, want %q", got, want)
		}
		if got, want := record.Backup.VerifiedAtStop, "created_quiescent"; got != want {
			t.Errorf("backup.verifiedAtStop got %q, want %q", got, want)
		}
		if !record.Backup.SQLiteSnapshotSelfContained {
			t.Error("backup.sqliteSnapshotSelfContained got false, want true")
		}
		if record.Backup.SQLiteSnapshotMethod == nil || *record.Backup.SQLiteSnapshotMethod != "quiescent_wal_checkpoint_truncate" {
			t.Errorf("backup.sqliteSnapshotMethod got %v, want %q", record.Backup.SQLiteSnapshotMethod, "quiescent_wal_checkpoint_truncate")
		}
		assertBackupWatermarkIntervalValid(t, "startup-handoff-success", record.Backup)

		if record.Target.OriginAppVersion == record.Target.AppVersion {
			t.Errorf("target.originAppVersion got %q equal to target.appVersion, want distinct versions", record.Target.OriginAppVersion)
		}
		wantRepoDir := "runtime/candidates/" + record.OperationID + "/repo"
		if record.Candidate.StagedSourceDir == nil || *record.Candidate.StagedSourceDir != wantRepoDir {
			t.Errorf("candidate.stagedSourceDir got %v, want %q", record.Candidate.StagedSourceDir, wantRepoDir)
		}
		wantInstallerPath := "runtime/candidates/" + record.OperationID + "/installer/AUTO-MAS-Setup.exe"
		if record.Candidate.InstallerPath == nil || *record.Candidate.InstallerPath != wantInstallerPath {
			t.Errorf("candidate.installerPath got %v, want %q", record.Candidate.InstallerPath, wantInstallerPath)
		}
		inst := record.ProcessHandoff.Installer
		wantHandoffPath := "runtime-state/operations/" + record.OperationID + "/installer-handoff.json"
		if got := inst.HandoffPath; got != wantHandoffPath {
			t.Errorf("installer.handoffPath got %q, want %q", got, wantHandoffPath)
		}
		if got, want := inst.LockPath, "runtime-state/operations/installer.lock"; got != want {
			t.Errorf("installer.lockPath got %q, want %q", got, want)
		}
		if got, want := inst.GraceWindowSeconds, 30; got != want {
			t.Errorf("installer.graceWindowSeconds got %d, want %d", got, want)
		}
		wantReceiptPath := "runtime-state/operations/" + record.OperationID + "/installer-receipt.json"
		if got := inst.ReceiptPath; got != wantReceiptPath {
			t.Errorf("installer.receiptPath got %q, want %q", got, wantReceiptPath)
		}
		if record.ProcessHandoff.OldBackend.QuiescentVerifiedAt == nil || record.Backup.CompletedAt == nil {
			t.Fatal("quiescentVerifiedAt or backup.completedAt got nil, want RFC3339 timestamps")
		}

		oldBackendExitedAt := parseRFC3339(t, "oldBackend.exitedAt", record.ProcessHandoff.OldBackend.ExitedAt)
		installerLaunchedAt := parseRFC3339(t, "installer.launchedAt", inst.LaunchedAt)
		installerCompletedAt := parseRFC3339(t, "installer.completedAt", inst.CompletedAt)
		ownerStartedAt := parseRFC3339(t, "owner.startedAt", record.ProcessHandoff.Owner.StartedAt)
		installerExitedAt := parseRFC3339(t, "installer.exitedAt", inst.ExitedAt)
		quiescentVerifiedAt := parseRFC3339(t, "oldBackend.quiescentVerifiedAt", *record.ProcessHandoff.OldBackend.QuiescentVerifiedAt)
		backupCompletedAt := parseRFC3339(t, "backup.completedAt", *record.Backup.CompletedAt)

		if !oldBackendExitedAt.Before(installerLaunchedAt) {
			t.Errorf("oldBackend.exitedAt got %s, want strictly before installer.launchedAt %s", oldBackendExitedAt, installerLaunchedAt)
		}
		if !installerLaunchedAt.Before(installerCompletedAt) {
			t.Errorf("installer.launchedAt got %s, want strictly before installer.completedAt %s", installerLaunchedAt, installerCompletedAt)
		}
		if !installerCompletedAt.Before(ownerStartedAt) {
			t.Errorf("installer.completedAt got %s, want strictly before owner.startedAt %s", installerCompletedAt, ownerStartedAt)
		}
		if ownerStartedAt.After(installerExitedAt) {
			t.Errorf("owner.startedAt got %s, want <= installer.exitedAt %s (Inno [Run] nowait)", ownerStartedAt, installerExitedAt)
		}
		if !ownerStartedAt.Before(quiescentVerifiedAt) {
			t.Errorf("owner.startedAt got %s, want strictly before oldBackend.quiescentVerifiedAt %s", ownerStartedAt, quiescentVerifiedAt)
		}
		if !quiescentVerifiedAt.Before(backupCompletedAt) {
			t.Errorf("oldBackend.quiescentVerifiedAt got %s, want strictly before backup.completedAt %s", quiescentVerifiedAt, backupCompletedAt)
		}

		wantUpgradeRestoreOrder := []string{
			"stop_failed_backend_and_confirm_job_empty",
			"keep_new_app_and_new_sdk_without_downgrade",
			"verify_backup_archive_and_sqlite_snapshot_self_contained",
			"runtime_quiescent_restore_same_batch_config_data_history_if_migration_wrote",
			"remove_stale_sqlite_wal_shm_journal_sidecars_after_verified_restore",
			"open_backend_free_repair_page_for_new_sdk_resolve",
		}
		if !slices.Equal(record.RestoreReadOrder, wantUpgradeRestoreOrder) {
			t.Errorf("startup-handoff-success restoreReadOrder got %v, want %v", record.RestoreReadOrder, wantUpgradeRestoreOrder)
		}
		assertWalkthroughStages(t, "startup-handoff-success.json", record.WalkthroughSteps, []string{
			"stopping_backend",
			"installer_handoff",
			"verifying_handoff",
			"backing_up",
			"swapping",
			"migrating_and_loading",
			"completed",
		})
	})
}

// TestHandoffFixtures_FailureEvidence 校验确定无解与查询不完整两类失败样例的 T02 分命令状态、
// 重试标记、未替用户静默卸载以及既往与本轮新确认撤包并集保留契约。
func TestHandoffFixtures_FailureEvidence(t *testing.T) {
	t.Parallel()

	t.Run("unsolvable", func(t *testing.T) {
		t.Parallel()

		record := parseHandoffRecord(t, "unsolvable.json")
		if record.FailureEvidence == nil || record.UserDecisions == nil {
			t.Fatal("unsolvable.json failureEvidence/userDecisions got nil, want non-nil")
		}
		if got, want := record.FailureEvidence.Outcome, "unsolvable"; got != want {
			t.Errorf("failureEvidence.outcome got %q, want %q", got, want)
		}
		if record.FailureEvidence.T02CatalogStatus == nil || *record.FailureEvidence.T02CatalogStatus != "ok" {
			t.Errorf("failureEvidence.t02CatalogStatus got %v, want %q", record.FailureEvidence.T02CatalogStatus, "ok")
		}
		if record.FailureEvidence.T02YanksStatus == nil || *record.FailureEvidence.T02YanksStatus != "ok" {
			t.Errorf("failureEvidence.t02YanksStatus got %v, want %q", record.FailureEvidence.T02YanksStatus, "ok")
		}
		if record.FailureEvidence.Retryable {
			t.Error("failureEvidence.retryable got true, want false")
		}
		if len(record.FailureEvidence.SourceAttempts) == 0 {
			t.Fatal("len(failureEvidence.sourceAttempts) got 0, want > 0")
		}
		for i, attempt := range record.FailureEvidence.SourceAttempts {
			if attempt.QueryIncomplete {
				t.Errorf("sourceAttempts[%d] (%s) queryIncomplete got true, want false", i, attempt.Source)
			}
			// uv 0.12.3 对依赖求解无解返回 ExitStatus::Failure = 1（2 为工具/CLI 错误，不可混作确定无解）
			if got, want := attempt.ExitCode, 1; got != want {
				t.Errorf("sourceAttempts[%d] (%s) exitCode got %d, want %d (uv Failure, not Error=2)", i, attempt.Source, got, want)
			}
			if got, want := attempt.Status, "unsolvable"; got != want {
				t.Errorf("sourceAttempts[%d] (%s) status got %q, want %q", i, attempt.Source, got, want)
			}
		}
		if got := len(record.UserDecisions.ConfirmedUninstalls); got != 0 {
			t.Errorf("len(userDecisions.confirmedUninstalls) got %d, want 0", got)
		}
		if got := len(record.FailureEvidence.MissingPackages); got == 0 {
			t.Errorf("len(failureEvidence.missingPackages) got %d, want > 0", got)
		}
		if got := len(record.FailureEvidence.Conflicts); got == 0 {
			t.Errorf("len(failureEvidence.conflicts) got %d, want > 0", got)
		}
	})

	t.Run("query-incomplete", func(t *testing.T) {
		t.Parallel()

		record := parseHandoffRecord(t, "query-incomplete.json")
		if record.FailureEvidence == nil {
			t.Fatal("query-incomplete.json failureEvidence got nil, want non-nil")
		}
		if got, want := record.FailureEvidence.Outcome, "query_incomplete"; got != want {
			t.Errorf("failureEvidence.outcome got %q, want %q", got, want)
		}
		if record.FailureEvidence.T02QueryCommand == nil || *record.FailureEvidence.T02QueryCommand != "yanks" {
			t.Errorf("failureEvidence.t02QueryCommand got %v, want %q", record.FailureEvidence.T02QueryCommand, "yanks")
		}
		if record.FailureEvidence.T02QueryStatus == nil || *record.FailureEvidence.T02QueryStatus != "incomplete" {
			t.Errorf("failureEvidence.t02QueryStatus got %v, want %q", record.FailureEvidence.T02QueryStatus, "incomplete")
		}
		if !record.FailureEvidence.Retryable {
			t.Error("failureEvidence.retryable got false, want true")
		}
		hasIncomplete := false
		for _, attempt := range record.FailureEvidence.SourceAttempts {
			if attempt.QueryIncomplete {
				hasIncomplete = true
				break
			}
		}
		if !hasIncomplete {
			t.Error("sourceAttempts has queryIncomplete=true got false, want true")
		}

		hasPriorRetained := false
		hasNewlyConfirmed := false
		wantExcluded := make(map[string][]string)
		for _, pkg := range record.FailureEvidence.RevokedPackages {
			if pkg.RetainedFromPriorSnapshot {
				hasPriorRetained = true
			} else {
				hasNewlyConfirmed = true
			}
			if !slices.Contains(wantExcluded[pkg.PackageName], pkg.Version) {
				wantExcluded[pkg.PackageName] = append(wantExcluded[pkg.PackageName], pkg.Version)
			}
		}
		if !hasPriorRetained {
			t.Error("revokedPackages has retainedFromPriorSnapshot=true got false, want true")
		}
		if !hasNewlyConfirmed {
			t.Error("revokedPackages has retainedFromPriorSnapshot=false got false, want true")
		}
		if got, want := len(record.FailureEvidence.ExcludedVersions), len(wantExcluded); got != want {
			t.Fatalf("len(excludedVersions) got %d, want %d", got, want)
		}
		for pkg, wantVers := range wantExcluded {
			gotVers := slices.Clone(record.FailureEvidence.ExcludedVersions[pkg])
			sortedWant := slices.Clone(wantVers)
			slices.Sort(gotVers)
			slices.Sort(sortedWant)
			if !slices.Equal(gotVers, sortedWant) {
				t.Errorf("excludedVersions[%q] got %v, want exact union %v", pkg, gotVers, sortedWant)
			}
		}
	})
}

// TestHandoffFixtures_InterruptedCases 校验中断重启全部 15 类辨认样例：先锁后检、版本/畸形守卫、
// 降级权威、三阶段族、安装器覆盖无回执补记、单文件回执陈旧拒收与匹配推进、starting_backend 写脏拦截以及在线备份区间受损强制重备。
func TestHandoffFixtures_InterruptedCases(t *testing.T) {
	t.Parallel()

	suite := parseInterruptedHandoffSuite(t, "interrupted-handoff.json")

	tests := []struct {
		name  string
		key   string
		check func(t *testing.T, entry interruptedHandoffCaseFixture)
	}{
		{
			name: "interruptedAtVerifyingHandoff",
			key:  "interruptedAtVerifyingHandoff",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.ObservedAtRestart == nil || entry.ObservedAtRestart.CurrentBaseline == nil ||
					entry.Record.Baseline == nil || entry.Record.ProcessHandoff == nil || entry.Record.ProcessHandoff.Owner == nil {
					t.Fatal("interruptedAtVerifyingHandoff required fields got nil, want non-nil")
				}
				if !entry.ObservedAtRestart.OperationLockAcquired {
					t.Error("observedAtRestart.operationLockAcquired got false, want true")
				}
				if !entry.ObservedAtRestart.OwnerPIDAlive {
					t.Error("observedAtRestart.ownerPidAlive got false, want true")
				}
				ownerStartedAt := parseRFC3339(t, "owner.startedAt", entry.Record.ProcessHandoff.Owner.StartedAt)
				actualStartedAt := parseRFC3339(t, "ownerPidActualStartedAt", entry.ObservedAtRestart.OwnerPIDActualStartedAt)
				if !actualStartedAt.After(ownerStartedAt) {
					t.Errorf("ownerPidActualStartedAt got %s, want strictly after owner.startedAt %s", actualStartedAt, ownerStartedAt)
				}
				assertBaselineFormats(t, "interruptedAtVerifyingHandoff.currentBaseline", *entry.ObservedAtRestart.CurrentBaseline)
				if diffs := diffBaselineFields(*entry.Record.Baseline, *entry.ObservedAtRestart.CurrentBaseline); len(diffs) != 0 {
					t.Errorf("baseline diff fields got %v, want empty", diffs)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "stale_interrupted_operation"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.OwnerIdentityStatus, "pid_reused"; got != want {
					t.Errorf("expectedDecision.ownerIdentityStatus got %q, want %q", got, want)
				}
				if got, want := d.StageFamily, "pre_swap_same_app"; got != want {
					t.Errorf("expectedDecision.stageFamily got %q, want %q", got, want)
				}
				if !d.BaselineMatched {
					t.Error("expectedDecision.baselineMatched got false, want true")
				}
				if got, want := d.Action, "resume_at_stage"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "verifying_handoff" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "verifying_handoff")
				}
				if !d.PreserveExistingEnvironmentOnCancel {
					t.Error("expectedDecision.preserveExistingEnvironmentOnCancel got false, want true")
				}
			},
		},
		{
			name: "unknownSchemaVersionOnly",
			key:  "unknownSchemaVersionOnly",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.SchemaVersion != 99 || entry.Record.HandoffProtocol != 1 {
					t.Errorf("unknownSchemaVersionOnly versions got (schema:%d, protocol:%d), want (99, 1)", entry.Record.SchemaVersion, entry.Record.HandoffProtocol)
				}
				assertFailClosedPreserveAll(t, "unknownSchemaVersionOnly", entry.ExpectedDecision, "unknown_handoff_protocol")
			},
		},
		{
			name: "unknownHandoffProtocolOnly",
			key:  "unknownHandoffProtocolOnly",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.SchemaVersion != 1 || entry.Record.HandoffProtocol != 0 {
					t.Errorf("unknownHandoffProtocolOnly versions got (schema:%d, protocol:%d), want (1, 0)", entry.Record.SchemaVersion, entry.Record.HandoffProtocol)
				}
				assertFailClosedPreserveAll(t, "unknownHandoffProtocolOnly", entry.ExpectedDecision, "unknown_handoff_protocol")
			},
		},
		{
			name: "malformedKnownVersionRecord",
			key:  "malformedKnownVersionRecord",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.SchemaVersion != 1 || entry.Record.HandoffProtocol != 1 {
					t.Errorf("malformedKnownVersionRecord versions got (schema:%d, protocol:%d), want (1, 1)", entry.Record.SchemaVersion, entry.Record.HandoffProtocol)
				}
				if entry.Record.Kind != "" || entry.Record.Stage != "" {
					t.Errorf("malformedKnownVersionRecord (kind, stage) got (%q, %q), want both empty", entry.Record.Kind, entry.Record.Stage)
				}
				assertFailClosedPreserveAll(t, "malformedKnownVersionRecord", entry.ExpectedDecision, "malformed_operation_record")
			},
		},
		{
			name: "downgradeBlockedRecord",
			key:  "downgradeBlockedRecord",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Target == nil || entry.ObservedAtRestart == nil {
					t.Fatal("downgradeBlockedRecord target/observedAtRestart got nil, want non-nil")
				}
				if got, want := entry.ObservedAtRestart.CurrentAppVersion, "v5.9.0"; got != want {
					t.Errorf("observedAtRestart.currentAppVersion got %q, want %q", got, want)
				}
				if got, want := entry.ObservedAtRestart.AuthoritativeElectronInitializedVersion, "v5.10.0-beta.1"; got != want {
					t.Errorf("observedAtRestart.authoritativeElectronInitializedVersion got %q, want %q", got, want)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "downgrade_blocked"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.Action, "block_startup_show_repair"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage != nil {
					t.Errorf("expectedDecision.retryStage got %q, want nil", *d.RetryStage)
				}
				if d.PreserveExistingEnvironment == nil || !*d.PreserveExistingEnvironment {
					t.Errorf("expectedDecision.preserveExistingEnvironment got %v, want true", d.PreserveExistingEnvironment)
				}
			},
		},
		{
			name: "baselineDriftedRecord",
			key:  "baselineDriftedRecord",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Baseline == nil || entry.Record.Candidate == nil || entry.ObservedAtRestart == nil || entry.ObservedAtRestart.CurrentBaseline == nil {
					t.Fatal("baselineDriftedRecord required fields got nil, want non-nil")
				}
				wantRepoDir := "runtime/candidates/" + entry.Record.OperationID + "/repo"
				if entry.Record.Candidate.StagedSourceDir == nil || *entry.Record.Candidate.StagedSourceDir != wantRepoDir {
					t.Errorf("candidate.stagedSourceDir got %v, want %q", entry.Record.Candidate.StagedSourceDir, wantRepoDir)
				}
				assertBaselineFormats(t, "baselineDriftedRecord.currentBaseline", *entry.ObservedAtRestart.CurrentBaseline)
				actualDiffs := diffBaselineFields(*entry.Record.Baseline, *entry.ObservedAtRestart.CurrentBaseline)
				d := entry.ExpectedDecision
				if got, want := d.Classification, "baseline_drifted"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.StageFamily, "pre_swap_same_app"; got != want {
					t.Errorf("expectedDecision.stageFamily got %q, want %q", got, want)
				}
				if !slices.Equal(d.DriftedFields, actualDiffs) {
					t.Errorf("expectedDecision.driftedFields got %v, want exact diff set %v", d.DriftedFields, actualDiffs)
				}
				if want := []string{"installedPluginsDigest"}; !slices.Equal(actualDiffs, want) {
					t.Errorf("actual baseline diff set got %v, want %v", actualDiffs, want)
				}
				if got, want := d.Action, "invalidate_candidate_and_resolve"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "solving" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "solving")
				}
				if !d.RequiresFreshUserConfirmation {
					t.Error("expectedDecision.requiresFreshUserConfirmation got false, want true")
				}
			},
		},
		{
			name: "fullUpgradeInstalledBeforeSwap",
			key:  "fullUpgradeInstalledBeforeSwap",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Target == nil || entry.Record.Baseline == nil || entry.Record.PendingIntent == nil ||
					entry.ObservedAtRestart == nil || entry.ObservedAtRestart.CurrentPreSwapEnvironment == nil {
					t.Fatal("fullUpgradeInstalledBeforeSwap required fields got nil, want non-nil")
				}
				if !entry.ObservedAtRestart.OperationLockAcquired {
					t.Error("observedAtRestart.operationLockAcquired got false, want true")
				}
				if entry.ObservedAtRestart.InstallerLockHeld == nil || *entry.ObservedAtRestart.InstallerLockHeld {
					t.Errorf("observedAtRestart.installerLockHeld got %v, want false", entry.ObservedAtRestart.InstallerLockHeld)
				}
				if got, want := entry.ObservedAtRestart.InstallerReceiptStatus, "succeeded"; got != want {
					t.Errorf("observedAtRestart.installerReceiptStatus got %q, want %q", got, want)
				}
				assertPreSwapEnvMatchesBaseline(t, "fullUpgradeInstalledBeforeSwap", entry.Record.Target.AppVersion, entry.ObservedAtRestart.CurrentAppVersion, *entry.Record.Baseline, *entry.ObservedAtRestart.CurrentPreSwapEnvironment)
				d := entry.ExpectedDecision
				if got, want := d.Classification, "expected_upgrade_handoff"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.StageFamily, "full_upgrade_installed_pre_swap"; got != want {
					t.Errorf("expectedDecision.stageFamily got %q, want %q", got, want)
				}
				if !d.ExpectedAppVersionSwitched || !d.PreSwapEnvironmentMatched {
					t.Errorf("flags got (switched:%v, preSwapMatched:%v), want (true, true)", d.ExpectedAppVersionSwitched, d.PreSwapEnvironmentMatched)
				}
				if got, want := d.Action, "resume_at_stage"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "verifying_handoff" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "verifying_handoff")
				}
			},
		},
		{
			name: "installerOverwrittenWithoutReceipt",
			key:  "installerOverwrittenWithoutReceipt",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Target == nil || entry.Record.Baseline == nil || entry.ObservedAtRestart == nil || entry.ObservedAtRestart.CurrentPreSwapEnvironment == nil {
					t.Fatal("installerOverwrittenWithoutReceipt required fields got nil, want non-nil")
				}
				obs := entry.ObservedAtRestart
				if !obs.OperationLockAcquired {
					t.Error("observedAtRestart.operationLockAcquired got false, want true")
				}
				if obs.InstallerLockHeld == nil || *obs.InstallerLockHeld {
					t.Errorf("observedAtRestart.installerLockHeld got %v, want false", obs.InstallerLockHeld)
				}
				if obs.InstallerProcessAlive == nil || *obs.InstallerProcessAlive {
					t.Errorf("observedAtRestart.installerProcessAlive got %v, want false", obs.InstallerProcessAlive)
				}
				if obs.InstallerReceiptPresent == nil || *obs.InstallerReceiptPresent {
					t.Errorf("observedAtRestart.installerReceiptPresent got %v, want false", obs.InstallerReceiptPresent)
				}
				if obs.InstalledFilesIntegrityVerified == nil || !*obs.InstalledFilesIntegrityVerified {
					t.Errorf("observedAtRestart.installedFilesIntegrityVerified got %v, want true", obs.InstalledFilesIntegrityVerified)
				}
				assertPreSwapEnvMatchesBaseline(t, "installerOverwrittenWithoutReceipt", entry.Record.Target.AppVersion, obs.CurrentAppVersion, *entry.Record.Baseline, *obs.CurrentPreSwapEnvironment)

				d := entry.ExpectedDecision
				if got, want := d.Classification, "installer_overwritten_receipt_missing"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.StageFamily, "full_upgrade_installed_pre_swap"; got != want {
					t.Errorf("expectedDecision.stageFamily got %q, want %q", got, want)
				}
				if d.InstallerTakeoverSynthesized == nil || !*d.InstallerTakeoverSynthesized {
					t.Errorf("expectedDecision.installerTakeoverSynthesized got %v, want true", d.InstallerTakeoverSynthesized)
				}
				if got, want := d.TakeoverRecordTarget, "active.json#processHandoff.installer"; got != want {
					t.Errorf("expectedDecision.takeoverRecordTarget got %q, want %q", got, want)
				}
				if d.ForbidElectronWritingInstallerReceipt == nil || !*d.ForbidElectronWritingInstallerReceipt {
					t.Errorf("expectedDecision.forbidElectronWritingInstallerReceipt got %v, want true", d.ForbidElectronWritingInstallerReceipt)
				}
				if got, want := d.Action, "record_takeover_in_active_and_resume"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "verifying_handoff" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "verifying_handoff")
				}
			},
		},
		{
			name: "crashAfterInstallerSpawnBeforeIdentityWrite",
			key:  "crashAfterInstallerSpawnBeforeIdentityWrite",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				obs := entry.ObservedAtRestart
				if obs == nil {
					t.Fatal("crashAfterInstallerSpawnBeforeIdentityWrite observedAtRestart got nil, want non-nil")
				}
				if !obs.OperationLockAcquired {
					t.Error("observedAtRestart.operationLockAcquired got false, want true")
				}
				if got, want := obs.InstallerHandoffState, "spawning"; got != want {
					t.Errorf("observedAtRestart.installerHandoffState got %q, want %q", got, want)
				}
				if obs.InstallerIdentityRecorded == nil || *obs.InstallerIdentityRecorded {
					t.Errorf("observedAtRestart.installerIdentityRecorded got %v, want false", obs.InstallerIdentityRecorded)
				}
				if obs.WithinGraceWindow == nil || !*obs.WithinGraceWindow {
					t.Errorf("observedAtRestart.withinGraceWindow got %v, want true", obs.WithinGraceWindow)
				}
				if obs.InstallerLockHeld == nil || !*obs.InstallerLockHeld {
					t.Errorf("observedAtRestart.installerLockHeld got %v, want true", obs.InstallerLockHeld)
				}
				if obs.InstallerReceiptPresent == nil || *obs.InstallerReceiptPresent {
					t.Errorf("observedAtRestart.installerReceiptPresent got %v, want false", obs.InstallerReceiptPresent)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "installer_spawn_in_progress_preemption_blocked"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if d.AllowConcurrentRetryOrCancel == nil || *d.AllowConcurrentRetryOrCancel {
					t.Errorf("expectedDecision.allowConcurrentRetryOrCancel got %v, want false", d.AllowConcurrentRetryOrCancel)
				}
				if d.AllowStartBackend == nil || *d.AllowStartBackend {
					t.Errorf("expectedDecision.allowStartBackend got %v, want false", d.AllowStartBackend)
				}
				if got, want := d.Action, "bounded_wait_or_exit_until_installer_finishes"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage != nil {
					t.Errorf("expectedDecision.retryStage got %q, want nil", *d.RetryStage)
				}
			},
		},
		{
			name: "fullUpgradeSwappedBeforeSettle",
			key:  "fullUpgradeSwappedBeforeSettle",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Target == nil || entry.Record.Candidate == nil || entry.ObservedAtRestart == nil || entry.ObservedAtRestart.CurrentPostSwapIdentity == nil {
					t.Fatal("fullUpgradeSwappedBeforeSettle required fields got nil, want non-nil")
				}
				post := entry.ObservedAtRestart.CurrentPostSwapIdentity
				target := entry.Record.Target
				if !commitHexPattern.MatchString(post.SourceCommit) {
					t.Errorf("currentPostSwapIdentity.sourceCommit got %q, want 40-char lowercase hex", post.SourceCommit)
				}
				if post.AppVersion != target.AppVersion || post.SDKVersion != target.SDKVersion ||
					post.SourceCommit != target.TargetSourceCommit || post.CandidateDigest != entry.Record.Candidate.CandidateDigest {
					t.Errorf("currentPostSwapIdentity got %+v, want match with target %+v and candidateDigest %q", post, target, entry.Record.Candidate.CandidateDigest)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "post_swap_resume"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.StageFamily, "post_swap"; got != want {
					t.Errorf("expectedDecision.stageFamily got %q, want %q", got, want)
				}
				if !d.PostSwapIdentityMatched {
					t.Error("expectedDecision.postSwapIdentityMatched got false, want true")
				}
				if got, want := d.Action, "resume_at_stage"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "settling" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "settling")
				}
			},
		},
		{
			name: "crashAfterSwapBeforeReceipt",
			key:  "crashAfterSwapBeforeReceipt",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.PendingIntent == nil || entry.Record.Candidate == nil || entry.ObservedAtRestart == nil {
					t.Fatal("crashAfterSwapBeforeReceipt required fields got nil, want non-nil")
				}
				if got, want := entry.Record.AttemptSeq, 2; got != want {
					t.Errorf("record.attemptSeq got %d, want %d", got, want)
				}
				if got, want := entry.Record.PendingIntent.AttemptSeq, entry.Record.AttemptSeq; got != want {
					t.Errorf("pendingIntent.attemptSeq got %d, want %d", got, want)
				}
				if entry.ObservedAtRestart.RuntimeReceiptOnDisk != nil {
					t.Errorf("observedAtRestart.runtimeReceiptOnDisk got %+v, want nil", entry.ObservedAtRestart.RuntimeReceiptOnDisk)
				}
				if got, want := entry.ObservedAtRestart.DiskSwapState, "new_candidate_active_previous_preserved"; got != want {
					t.Errorf("observedAtRestart.diskSwapState got %q, want %q", got, want)
				}
				if got, want := entry.ObservedAtRestart.ActiveCandidateDigest, entry.Record.Candidate.CandidateDigest; got != want {
					t.Errorf("observedAtRestart.activeCandidateDigest got %q, want %q", got, want)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "reconciled_from_disk_facts"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.ReconciledStage, "starting_backend"; got != want {
					t.Errorf("expectedDecision.reconciledStage got %q, want %q", got, want)
				}
				if got, want := d.Action, "advance_and_resume"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "starting_backend" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "starting_backend")
				}
				if d.ReexecuteSwap == nil || *d.ReexecuteSwap {
					t.Errorf("expectedDecision.reexecuteSwap got %v, want false", d.ReexecuteSwap)
				}
			},
		},
		{
			name: "staleRuntimeReceiptRejected",
			key:  "staleRuntimeReceiptRejected",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.PendingIntent == nil || entry.ObservedAtRestart == nil || entry.ObservedAtRestart.RuntimeReceiptOnDisk == nil {
					t.Fatal("staleRuntimeReceiptRejected required fields got nil, want non-nil")
				}
				r := entry.ObservedAtRestart.RuntimeReceiptOnDisk
				if got, want := r.OperationID, entry.Record.OperationID; got != want {
					t.Errorf("runtimeReceiptOnDisk.operationId got %q, want %q", got, want)
				}
				if !(r.AttemptSeq < entry.Record.AttemptSeq) {
					t.Errorf("runtimeReceiptOnDisk.attemptSeq got %d, want < record.attemptSeq %d", r.AttemptSeq, entry.Record.AttemptSeq)
				}
				if got, want := r.Status, "failed"; got != want {
					t.Errorf("runtimeReceiptOnDisk.status got %q, want %q", got, want)
				}
				if got, want := r.Outcome, "swap_failed"; got != want {
					t.Errorf("runtimeReceiptOnDisk.outcome got %q, want %q", got, want)
				}
				if got, want := entry.ObservedAtRestart.DiskSwapState, "old_environment_intact"; got != want {
					t.Errorf("observedAtRestart.diskSwapState got %q, want %q", got, want)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "stale_receipt_rejected"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.RejectedStaleAttemptSeq, 1; got != want {
					t.Errorf("expectedDecision.rejectedStaleAttemptSeq got %d, want %d", got, want)
				}
				if got, want := d.ReconciledStage, "verifying_handoff"; got != want {
					t.Errorf("expectedDecision.reconciledStage got %q, want %q", got, want)
				}
				if got, want := d.Action, "resume_at_stage"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "verifying_handoff" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "verifying_handoff")
				}
			},
		},
		{
			name: "matchingRuntimeReceiptAdvancesActive",
			key:  "matchingRuntimeReceiptAdvancesActive",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.PendingIntent == nil || entry.Record.PendingIntent.ExpectedArtifactDigest == nil ||
					entry.ObservedAtRestart == nil || entry.ObservedAtRestart.RuntimeReceiptOnDisk == nil {
					t.Fatal("matchingRuntimeReceiptAdvancesActive required fields got nil, want non-nil")
				}
				r := entry.ObservedAtRestart.RuntimeReceiptOnDisk
				if got, want := r.OperationID, entry.Record.OperationID; got != want {
					t.Errorf("runtimeReceiptOnDisk.operationId got %q, want %q", got, want)
				}
				if got, want := r.AttemptSeq, entry.Record.AttemptSeq; got != want {
					t.Errorf("runtimeReceiptOnDisk.attemptSeq got %d, want %d", got, want)
				}
				if got, want := r.Step, entry.Record.PendingIntent.Step; got != want {
					t.Errorf("runtimeReceiptOnDisk.step got %q, want %q", got, want)
				}
				if got, want := r.Status, "succeeded"; got != want {
					t.Errorf("runtimeReceiptOnDisk.status got %q, want %q", got, want)
				}
				if got, want := r.Outcome, "none"; got != want {
					t.Errorf("runtimeReceiptOnDisk.outcome got %q, want %q", got, want)
				}
				if got, want := r.ArtifactDigest, *entry.Record.PendingIntent.ExpectedArtifactDigest; got != want {
					t.Errorf("runtimeReceiptOnDisk.artifactDigest got %q, want %q", got, want)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "reconciled_from_matching_receipt"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.ConsumedAttemptSeq, 2; got != want {
					t.Errorf("expectedDecision.consumedAttemptSeq got %d, want %d", got, want)
				}
				if got, want := d.ReconciledStage, "starting_backend"; got != want {
					t.Errorf("expectedDecision.reconciledStage got %q, want %q", got, want)
				}
				if got, want := d.Action, "advance_and_resume"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "starting_backend" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "starting_backend")
				}
				if d.ReexecuteSwap == nil || *d.ReexecuteSwap {
					t.Errorf("expectedDecision.reexecuteSwap got %v, want false", d.ReexecuteSwap)
				}
			},
		},
		{
			name: "crashWhileStartingBackendAfterMigrationWrite",
			key:  "crashWhileStartingBackendAfterMigrationWrite",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Backup == nil || entry.Record.Backup.WriteWatermark == nil || entry.ObservedAtRestart == nil {
					t.Fatal("crashWhileStartingBackendAfterMigrationWrite required fields got nil, want non-nil")
				}
				if got, want := entry.Record.Stage, "starting_backend"; got != want {
					t.Errorf("record.stage got %q, want %q", got, want)
				}
				if entry.Record.FailureEvidence != nil {
					t.Errorf("record.failureEvidence got %+v, want nil (unrecorded mid-startup crash)", entry.Record.FailureEvidence)
				}
				if got, backupWM := entry.ObservedAtRestart.CurrentQuiescentWatermark, *entry.Record.Backup.WriteWatermark; got == backupWM {
					t.Errorf("currentQuiescentWatermark got %q equal to backup.writeWatermark, want mutated watermark", got)
				}
				if entry.ObservedAtRestart.NonWriteProven == nil || *entry.ObservedAtRestart.NonWriteProven {
					t.Errorf("observedAtRestart.nonWriteProven got %v, want false", entry.ObservedAtRestart.NonWriteProven)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "starting_backend_dirty_write_suspected"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.StageFamily, "post_swap"; got != want {
					t.Errorf("expectedDecision.stageFamily got %q, want %q", got, want)
				}
				if d.AllowDirectRestart == nil || *d.AllowDirectRestart {
					t.Errorf("expectedDecision.allowDirectRestart got %v, want false", d.AllowDirectRestart)
				}
				if got, want := d.Action, "restore_before_retry_or_rollback"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "rolling_back" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "rolling_back")
				}
				assertPreConfigRestoreReadOrder(t, "crashWhileStartingBackendAfterMigrationWrite", d.RestoreReadOrder)
			},
		},
		{
			name: "onlineBackupMutatedBeforeWatermark",
			key:  "onlineBackupMutatedBeforeWatermark",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Backup == nil || entry.Record.Backup.PreBackupWatermark == nil ||
					entry.Record.Backup.PostBackupWatermark == nil || entry.ObservedAtRestart == nil {
					t.Fatal("onlineBackupMutatedBeforeWatermark required fields got nil, want non-nil")
				}
				pre := *entry.Record.Backup.PreBackupWatermark
				post := *entry.Record.Backup.PostBackupWatermark
				if pre == post {
					t.Errorf("backup preBackupWatermark (%q) got equal to postBackupWatermark, want mutated interval", pre)
				}
				if entry.Record.Backup.WatermarkIntervalProven {
					t.Error("backup.watermarkIntervalProven got true, want false")
				}
				if got := entry.ObservedAtRestart.QuiescentDiskWatermark; got != post {
					t.Errorf("observedAtRestart.quiescentDiskWatermark got %q, want equal to postBackupWatermark %q", got, post)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "backup_watermark_interval_broken"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if d.AllowReuseOnlineBackup == nil || *d.AllowReuseOnlineBackup {
					t.Errorf("expectedDecision.allowReuseOnlineBackup got %v, want false", d.AllowReuseOnlineBackup)
				}
				if got, want := d.RequiredVerifiedAtStop, "rebacked_up"; got != want {
					t.Errorf("expectedDecision.requiredVerifiedAtStop got %q, want %q", got, want)
				}
				if got, want := d.Action, "force_quiescent_rebackup"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "backing_up" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "backing_up")
				}
			},
		},
		{
			name: "failedSwapRollbackReadOrder",
			key:  "failedSwapRollbackReadOrder",
			check: func(t *testing.T, entry interruptedHandoffCaseFixture) {
				if entry.Record.Backup == nil || entry.Record.FailureEvidence == nil {
					t.Fatal("failedSwapRollbackReadOrder backup/failureEvidence got nil, want non-nil")
				}
				if !entry.Record.Backup.SQLiteSnapshotSelfContained {
					t.Error("record.backup.sqliteSnapshotSelfContained got false, want true")
				}
				assertBackupWatermarkIntervalValid(t, "failedSwapRollbackReadOrder", entry.Record.Backup)
				if !entry.Record.Backup.RestoreRequiredBeforeConfigLoad {
					t.Error("record.backup.restoreRequiredBeforeConfigLoad got false, want true")
				}
				if entry.Record.FailureEvidence.FailedStage == nil || *entry.Record.FailureEvidence.FailedStage != "config_migration" {
					t.Errorf("record.failureEvidence.failedStage got %v, want %q", entry.Record.FailureEvidence.FailedStage, "config_migration")
				}
				if got, want := entry.Record.FailureEvidence.RecoveryResult, "restored_previous"; got != want {
					t.Errorf("record.failureEvidence.recoveryResult got %q, want %q", got, want)
				}
				d := entry.ExpectedDecision
				if got, want := d.Classification, "swap_boot_failed"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if d.MigrationReentrancyProven == nil || *d.MigrationReentrancyProven {
					t.Errorf("expectedDecision.migrationReentrancyProven got %v, want false", d.MigrationReentrancyProven)
				}
				if got, want := d.Action, "rollback_and_restore_before_config_read"; got != want {
					t.Errorf("expectedDecision.action got %q, want %q", got, want)
				}
				if d.RetryStage == nil || *d.RetryStage != "rolling_back" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "rolling_back")
				}
				assertPreConfigRestoreReadOrder(t, "failedSwapRollbackReadOrder", d.RestoreReadOrder)
			},
		},
		{
			name: "catalog-release-manifest-missing",
			key:  "catalogReleaseManifestMissing",
			check: func(t *testing.T, tc interruptedHandoffCaseFixture) {
				if got, want := tc.Record.Stage, "metadata_checking"; got != want {
					t.Errorf("stage got %q, want %q", got, want)
				}
				if got, want := tc.Record.Status, "needs_repair"; got != want {
					t.Errorf("status got %q, want %q", got, want)
				}
				ev := tc.Record.FailureEvidence
				if ev == nil {
					t.Fatalf("failureEvidence got nil, want non-nil")
				}
				if ev.T02QueryCommand == nil || *ev.T02QueryCommand != "catalog" {
					t.Errorf("failureEvidence.t02QueryCommand got %v, want %q", ev.T02QueryCommand, "catalog")
				}
				if ev.T02QueryStatus == nil || *ev.T02QueryStatus != "missing" {
					t.Errorf("failureEvidence.t02QueryStatus got %v, want %q", ev.T02QueryStatus, "missing")
				}
				if got, want := ev.Outcome, "query_incomplete"; got != want {
					t.Errorf("failureEvidence.outcome got %q, want %q", got, want)
				}
				if got, want := ev.Code, "RELEASE_MANIFEST_MISSING"; got != want {
					t.Errorf("failureEvidence.code got %q, want %q", got, want)
				}
				if !ev.Retryable {
					t.Error("failureEvidence.retryable got false, want true")
				}
				d := tc.ExpectedDecision
				if got, want := d.MappedOutcome, "query_incomplete"; got != want {
					t.Errorf("expectedDecision.mappedOutcome got %q, want %q", got, want)
				}
				if d.ForbidUnsolvableClassification == nil || !*d.ForbidUnsolvableClassification {
					t.Errorf("expectedDecision.forbidUnsolvableClassification got %v, want true", d.ForbidUnsolvableClassification)
				}
				if d.RetryStage == nil || *d.RetryStage != "metadata_checking" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "metadata_checking")
				}
			},
		},
		{
			name: "yanked-complete-unsolvable",
			key:  "yankedCompleteUnsolvable",
			check: func(t *testing.T, tc interruptedHandoffCaseFixture) {
				if got, want := tc.Record.Stage, "solving"; got != want {
					t.Errorf("stage got %q, want %q", got, want)
				}
				if got, want := tc.Record.Status, "needs_repair"; got != want {
					t.Errorf("status got %q, want %q", got, want)
				}
				if tc.Record.UserDecisions == nil || len(tc.Record.UserDecisions.ConfirmedUninstalls) != 0 {
					t.Errorf("userDecisions.confirmedUninstalls got %+v, want empty", tc.Record.UserDecisions)
				}
				ev := tc.Record.FailureEvidence
				if ev == nil {
					t.Fatalf("failureEvidence got nil, want non-nil")
				}
				if ev.T02CatalogStatus == nil || *ev.T02CatalogStatus != "ok" {
					t.Errorf("failureEvidence.t02CatalogStatus got %v, want %q", ev.T02CatalogStatus, "ok")
				}
				if ev.T02YanksStatus == nil || *ev.T02YanksStatus != "yanked" {
					t.Errorf("failureEvidence.t02YanksStatus got %v, want %q", ev.T02YanksStatus, "yanked")
				}
				if len(ev.SourceAttempts) == 0 {
					t.Error("failureEvidence.sourceAttempts got empty, want non-empty")
				}
				foundSolveAttempt := false
				for i, attempt := range ev.SourceAttempts {
					if attempt.QueryIncomplete {
						t.Errorf("sourceAttempts[%d].queryIncomplete got true, want false", i)
					}
					if attempt.Source == "pypi" {
						foundSolveAttempt = true
						// uv 0.12.3 对依赖无解走 ExitStatus::Failure = 1，严禁误写为工具错误 ExitStatus::Error = 2
						if got, want := attempt.ExitCode, 1; got != want {
							t.Errorf("sourceAttempts[%d] (pypi) exitCode got %d, want %d (uv Failure, not Error=2)", i, got, want)
						}
						if got, want := attempt.Status, "unsolvable"; got != want {
							t.Errorf("sourceAttempts[%d] (pypi) status got %q, want %q", i, got, want)
						}
					}
				}
				if !foundSolveAttempt {
					t.Error("failureEvidence.sourceAttempts missing pypi solve attempt")
				}
				if len(ev.RevokedPackages) == 0 {
					t.Error("failureEvidence.revokedPackages got empty, want non-empty")
				}
				if got, want := ev.ExcludedVersions["auto-mas-plugin-mumu"], []string{"0.1.3"}; !slices.Equal(got, want) {
					t.Errorf("failureEvidence.excludedVersions[auto-mas-plugin-mumu] got %v, want %v", got, want)
				}
				if len(ev.Conflicts) == 0 {
					t.Error("failureEvidence.conflicts got empty, want non-empty")
				}
				if got, want := ev.Outcome, "unsolvable"; got != want {
					t.Errorf("failureEvidence.outcome got %q, want %q", got, want)
				}
				if ev.Retryable {
					t.Error("failureEvidence.retryable got true, want false")
				}
				d := tc.ExpectedDecision
				if got, want := d.MappedOutcome, "unsolvable"; got != want {
					t.Errorf("expectedDecision.mappedOutcome got %q, want %q", got, want)
				}
				if d.ForbidQueryIncompleteClassification == nil || !*d.ForbidQueryIncompleteClassification {
					t.Errorf("expectedDecision.forbidQueryIncompleteClassification got %v, want true", d.ForbidQueryIncompleteClassification)
				}
				if d.RetryStage != nil {
					t.Errorf("expectedDecision.retryStage got %q, want nil", *d.RetryStage)
				}
				if d.PreserveExistingEnvironment == nil || !*d.PreserveExistingEnvironment {
					t.Errorf("expectedDecision.preserveExistingEnvironment got %v, want true", d.PreserveExistingEnvironment)
				}
				if !d.RequiresFreshUserConfirmation {
					t.Error("expectedDecision.requiresFreshUserConfirmation got false, want true")
				}
			},
		},
		{
			name: "uv-exit-one-artifact-read-failed",
			key:  "uvExitOneArtifactReadFailed",
			check: func(t *testing.T, tc interruptedHandoffCaseFixture) {
				if got, want := tc.Record.Stage, "solving"; got != want {
					t.Errorf("stage got %q, want %q", got, want)
				}
				if got, want := tc.Record.Status, "needs_repair"; got != want {
					t.Errorf("status got %q, want %q", got, want)
				}
				ev := tc.Record.FailureEvidence
				if ev == nil {
					t.Fatal("failureEvidence got nil, want non-nil")
				}
				if ev.T02CatalogStatus == nil || *ev.T02CatalogStatus != "ok" {
					t.Errorf("failureEvidence.t02CatalogStatus got %v, want %q", ev.T02CatalogStatus, "ok")
				}
				if ev.T02YanksStatus == nil || *ev.T02YanksStatus != "ok" {
					t.Errorf("failureEvidence.t02YanksStatus got %v, want %q", ev.T02YanksStatus, "ok")
				}
				uvAttempts := 0
				for i, attempt := range ev.SourceAttempts {
					if attempt.Tool != "uv" {
						continue
					}
					uvAttempts++
					if got, want := attempt.ExitCode, 1; got != want {
						t.Errorf("sourceAttempts[%d] (uv) exitCode got %d, want %d", i, got, want)
					}
					if !attempt.QueryIncomplete {
						t.Errorf("sourceAttempts[%d] (uv) queryIncomplete got false, want true", i)
					}
					if got, want := attempt.Status, "artifact_read_failed"; got != want {
						t.Errorf("sourceAttempts[%d] (uv) status got %q, want %q", i, got, want)
					}
				}
				if got, want := uvAttempts, 1; got != want {
					t.Errorf("uv sourceAttempts count got %d, want %d", got, want)
				}
				if got, want := ev.Outcome, "query_incomplete"; got != want {
					t.Errorf("failureEvidence.outcome got %q, want %q (exit 1 alone must not prove unsolvable)", got, want)
				}
				if !ev.Retryable {
					t.Error("failureEvidence.retryable got false, want true")
				}
				d := tc.ExpectedDecision
				if got, want := d.Classification, "uv_exit_one_not_unsolvable_proof"; got != want {
					t.Errorf("expectedDecision.classification got %q, want %q", got, want)
				}
				if got, want := d.MappedOutcome, "query_incomplete"; got != want {
					t.Errorf("expectedDecision.mappedOutcome got %q, want %q", got, want)
				}
				if d.ForbidUnsolvableClassification == nil || !*d.ForbidUnsolvableClassification {
					t.Errorf("expectedDecision.forbidUnsolvableClassification got %v, want true", d.ForbidUnsolvableClassification)
				}
				if d.RetryStage == nil || *d.RetryStage != "solving" {
					t.Errorf("expectedDecision.retryStage got %v, want %q", d.RetryStage, "solving")
				}
				if d.PreserveExistingEnvironment == nil || !*d.PreserveExistingEnvironment {
					t.Errorf("expectedDecision.preserveExistingEnvironment got %v, want true", d.PreserveExistingEnvironment)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			entry, ok := suite.Cases[tc.key]
			if !ok {
				t.Fatalf("interrupted-handoff.json case %q got absent, want present", tc.key)
			}
			tc.check(t, entry)
		})
	}
}

func readHandoffFixture(t *testing.T, name string) []byte {
	t.Helper()

	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) got ok=false, want true")
	}
	path := filepath.Join(filepath.Dir(source), "..", "..", "testdata", "handoff", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read testdata/handoff/%s got err %v, want nil", name, err)
	}
	return data
}

func parseHandoffRecord(t *testing.T, name string) handoffRecordFixture {
	t.Helper()

	var record handoffRecordFixture
	if err := json.Unmarshal(readHandoffFixture(t, name), &record); err != nil {
		t.Fatalf("unmarshal testdata/handoff/%s got err %v, want nil", name, err)
	}
	return record
}

func parseInterruptedHandoffSuite(t *testing.T, name string) interruptedHandoffSuiteFixture {
	t.Helper()

	var suite interruptedHandoffSuiteFixture
	if err := json.Unmarshal(readHandoffFixture(t, name), &suite); err != nil {
		t.Fatalf("unmarshal testdata/handoff/%s got err %v, want nil", name, err)
	}
	return suite
}

func assertBackupWatermarkIntervalValid(t *testing.T, label string, backup *handoffBackupFixture) {
	t.Helper()

	if backup.PreBackupWatermark == nil || backup.PostBackupWatermark == nil || backup.WriteWatermark == nil {
		t.Fatalf("%s backup watermark fields got nil, want pre/post/write watermarks", label)
	}
	if !backup.WatermarkIntervalProven {
		t.Errorf("%s backup.watermarkIntervalProven got false, want true", label)
	}
	if got, want := *backup.PreBackupWatermark, *backup.PostBackupWatermark; got != want {
		t.Errorf("%s backup.preBackupWatermark got %q, want equal to postBackupWatermark %q", label, got, want)
	}
	if got, want := *backup.WriteWatermark, *backup.PostBackupWatermark; got != want {
		t.Errorf("%s backup.writeWatermark got %q, want equal to postBackupWatermark %q", label, got, want)
	}
}

func assertPreSwapEnvMatchesBaseline(t *testing.T, label, targetAppVersion, currentAppVersion string, base handoffBaselineFixture, pre handoffPreSwapEnvFixture) {
	t.Helper()

	if currentAppVersion != targetAppVersion {
		t.Errorf("%s observedAtRestart.currentAppVersion got %q, want %q", label, currentAppVersion, targetAppVersion)
	}
	if !commitHexPattern.MatchString(pre.SourceCommit) {
		t.Errorf("%s currentPreSwapEnvironment.sourceCommit got %q, want 40-char lowercase hex", label, pre.SourceCommit)
	}
	if pre.SDKVersion != base.SDKVersion || pre.SourceCommit != base.SourceCommit ||
		pre.EnvironmentDigest != base.EnvironmentDigest || pre.InstalledPluginsDigest != base.InstalledPluginsDigest ||
		pre.RevocationSnapshotDigest != base.RevocationSnapshotDigest {
		t.Errorf("%s currentPreSwapEnvironment got %+v, want exact 5-field match with baseline %+v", label, pre, base)
	}
}

func assertRecordFrozenEnums(t *testing.T, label string, record handoffRecordFixture) {
	t.Helper()

	if !slices.Contains(validHandoffKinds, record.Kind) {
		t.Errorf("%s kind got %q, want one of %v", label, record.Kind, validHandoffKinds)
	}
	if !slices.Contains(validHandoffStages, record.Stage) {
		t.Errorf("%s stage got %q, want one of %v", label, record.Stage, validHandoffStages)
	}
	if !slices.Contains(validHandoffStatuses, record.Status) {
		t.Errorf("%s status got %q, want one of %v", label, record.Status, validHandoffStatuses)
	}
	if record.PendingIntent != nil {
		if !slices.Contains(validHandoffStages, record.PendingIntent.Step) {
			t.Errorf("%s pendingIntent.step got %q, want one of %v", label, record.PendingIntent.Step, validHandoffStages)
		}
		if !slices.Contains(validHandoffStages, record.PendingIntent.TargetStage) {
			t.Errorf("%s pendingIntent.targetStage got %q, want one of %v", label, record.PendingIntent.TargetStage, validHandoffStages)
		}
	}
	if record.Backup != nil {
		if !slices.Contains(validBackupExecutors, record.Backup.Executor) {
			t.Errorf("%s backup.executor got %q, want one of %v", label, record.Backup.Executor, validBackupExecutors)
		}
		if !slices.Contains(validBackupVerifiedAtStop, record.Backup.VerifiedAtStop) {
			t.Errorf("%s backup.verifiedAtStop got %q, want one of %v", label, record.Backup.VerifiedAtStop, validBackupVerifiedAtStop)
		}
	}
	if record.ProcessHandoff != nil && record.ProcessHandoff.OldBackend != nil {
		if !slices.Contains(validBackendExitReasons, record.ProcessHandoff.OldBackend.ExitReason) {
			t.Errorf("%s oldBackend.exitReason got %q, want one of %v", label, record.ProcessHandoff.OldBackend.ExitReason, validBackendExitReasons)
		}
	}
	if record.FailureEvidence != nil {
		if !slices.Contains(validFailureOutcomes, record.FailureEvidence.Outcome) {
			t.Errorf("%s failureEvidence.outcome got %q, want one of %v", label, record.FailureEvidence.Outcome, validFailureOutcomes)
		}
		if record.FailureEvidence.FailedStage != nil {
			stage := *record.FailureEvidence.FailedStage
			if !slices.Contains(validHandoffStages, stage) && !slices.Contains(validHealthFailureStages, stage) {
				t.Errorf("%s failureEvidence.failedStage got %q, want in active stages or health failure stages", label, stage)
			}
		}
		if !slices.Contains(validRecoveryResults, record.FailureEvidence.RecoveryResult) {
			t.Errorf("%s failureEvidence.recoveryResult got %q, want one of %v", label, record.FailureEvidence.RecoveryResult, validRecoveryResults)
		}
		for i, attempt := range record.FailureEvidence.SourceAttempts {
			switch attempt.Tool {
			case "t02_cli":
				if attempt.T02JSONStatus == nil {
					t.Errorf("%s sourceAttempts[%d] (t02_cli) t02JsonStatus got nil, want non-nil", label, i)
					continue
				}
				status := *attempt.T02JSONStatus
				if !slices.Contains([]string{"ok", "yanked", "missing", "incomplete"}, status) {
					t.Errorf("%s sourceAttempts[%d] t02JsonStatus got %q, want one of [ok yanked missing incomplete]", label, i, status)
				}
				wantExit := 1
				if status == "ok" {
					wantExit = 0
				}
				if attempt.ExitCode != wantExit {
					t.Errorf("%s sourceAttempts[%d] (t02_cli status=%q) exitCode got %d, want %d (release_query.py:55)", label, i, status, attempt.ExitCode, wantExit)
				}
			case "uv":
				if attempt.Status == "unsolvable" {
					if attempt.ExitCode != 1 {
						t.Errorf("%s sourceAttempts[%d] (uv unsolvable) exitCode got %d, want 1", label, i, attempt.ExitCode)
					}
					if attempt.QueryIncomplete {
						t.Errorf("%s sourceAttempts[%d] (uv unsolvable) queryIncomplete got true, want false", label, i)
					}
				}
			default:
				t.Errorf("%s sourceAttempts[%d].tool got %q, want \"t02_cli\" or \"uv\"", label, i, attempt.Tool)
			}
		}
	}
	for i, step := range record.WalkthroughSteps {
		if !slices.Contains(validHandoffStages, step.Stage) {
			t.Errorf("%s walkthroughSteps[%d].stage got %q, want one of %v", label, i, step.Stage, validHandoffStages)
		}
	}
}

func assertVersionAndCommitFormats(t *testing.T, label string, record handoffRecordFixture) {
	t.Helper()

	if record.Target != nil {
		assertAppAndSDKPair(t, label+".target", record.Target.AppVersion, record.Target.SDKVersion)
		if !appVersionRegex.MatchString(record.Target.OriginAppVersion) {
			t.Errorf("%s target.originAppVersion got %q, want vX.Y.Z[-beta.N]", label, record.Target.OriginAppVersion)
		}
		if !appVersionRegex.MatchString(record.Target.LastSuccessfulAppVersion) {
			t.Errorf("%s target.lastSuccessfulAppVersion got %q, want vX.Y.Z[-beta.N]", label, record.Target.LastSuccessfulAppVersion)
		}
		if !commitHexPattern.MatchString(record.Target.TargetSourceCommit) {
			t.Errorf("%s target.targetSourceCommit got %q, want 40-char lowercase hex", label, record.Target.TargetSourceCommit)
		}
	}
	if record.Baseline != nil {
		assertBaselineFormats(t, label+".baseline", *record.Baseline)
	}
}

func assertBaselineFormats(t *testing.T, label string, base handoffBaselineFixture) {
	t.Helper()

	assertAppAndSDKPair(t, label, base.AppVersion, base.SDKVersion)
	if !commitHexPattern.MatchString(base.SourceCommit) {
		t.Errorf("%s.sourceCommit got %q, want 40-char lowercase hex", label, base.SourceCommit)
	}
}

func assertAppAndSDKPair(t *testing.T, label, appVersion, sdkVersion string) {
	t.Helper()

	if !appVersionRegex.MatchString(appVersion) {
		t.Errorf("%s.appVersion got %q, want vX.Y.Z[-beta.N]", label, appVersion)
	}
	if !pep440SDKRegex.MatchString(sdkVersion) {
		t.Errorf("%s.sdkVersion got %q, want valid PEP 440 version", label, sdkVersion)
	}
	if wantSDK, ok := appVersionToSDK[appVersion]; ok && sdkVersion != wantSDK {
		t.Errorf("%s.sdkVersion for %q got %q, want %q", label, appVersion, sdkVersion, wantSDK)
	}
}

func assertNativeLockMatches(t *testing.T, label, operationID string, lock *handoffLockFixture, wantSHA256 string, wantSize int) {
	t.Helper()

	if lock == nil {
		t.Fatalf("%s lock got nil, want non-nil native lock metadata", label)
	}
	wantPath := "runtime-state/operations/" + operationID + "/native.uv.lock"
	if got := lock.Path; got != wantPath {
		t.Errorf("%s lock.path got %q, want %q", label, got, wantPath)
	}
	if got, want := lock.UVVersion, "0.12.3"; got != want {
		t.Errorf("%s lock.uvVersion got %q, want %q", label, got, want)
	}
	if !lock.PreservedVerbatim {
		t.Errorf("%s lock.preservedVerbatim got false, want true", label)
	}
	if got, want := lock.FixtureFile, "native.uv.lock"; got != want {
		t.Errorf("%s lock.fixtureFile got %q, want %q", label, got, want)
	}
	if got := lock.SHA256; got != wantSHA256 {
		t.Errorf("%s lock.sha256 got %q, want %q", label, got, wantSHA256)
	}
	if got := lock.SizeBytes; got != wantSize {
		t.Errorf("%s lock.sizeBytes got %d, want %d", label, got, wantSize)
	}
}

func assertCandidateIsolated(t *testing.T, label, operationID string, candidate *handoffCandidateFixture) {
	t.Helper()

	if candidate == nil {
		t.Fatalf("%s candidate got nil, want non-nil candidate metadata", label)
	}
	prefix := "runtime/candidates/" + operationID + "/"
	wantVenvDir := prefix + "venv"
	if got := candidate.VenvDir; got != wantVenvDir {
		t.Errorf("%s candidate.venvDir got %q, want %q", label, got, wantVenvDir)
	}
	if candidate.StagedSourceDir != nil {
		if wantRepoDir := prefix + "repo"; *candidate.StagedSourceDir != wantRepoDir {
			t.Errorf("%s candidate.stagedSourceDir got %q, want %q", label, *candidate.StagedSourceDir, wantRepoDir)
		}
	}
	if candidate.InstallerPath != nil {
		if !strings.HasPrefix(*candidate.InstallerPath, prefix+"installer/") {
			t.Errorf("%s candidate.installerPath got %q, want prefix %q", label, *candidate.InstallerPath, prefix+"installer/")
		}
	}
	if candidate.CandidateDigest == "" {
		t.Errorf("%s candidate.candidateDigest got empty, want non-empty digest", label)
	}
}

func assertFailClosedPreserveAll(t *testing.T, label string, d handoffExpectedDecision, wantClass string) {
	t.Helper()

	if got := d.Classification; got != wantClass {
		t.Errorf("%s expectedDecision.classification got %q, want %q", label, got, wantClass)
	}
	if got, want := d.Action, "fail_closed_preserve_all"; got != want {
		t.Errorf("%s expectedDecision.action got %q, want %q", label, got, want)
	}
	if d.RetryStage != nil {
		t.Errorf("%s expectedDecision.retryStage got %q, want nil", label, *d.RetryStage)
	}
	if d.MutateOrDeleteRecord == nil || *d.MutateOrDeleteRecord {
		t.Errorf("%s expectedDecision.mutateOrDeleteRecord got %v, want false", label, d.MutateOrDeleteRecord)
	}
	if d.MutateOrDeleteCandidate == nil || *d.MutateOrDeleteCandidate {
		t.Errorf("%s expectedDecision.mutateOrDeleteCandidate got %v, want false", label, d.MutateOrDeleteCandidate)
	}
}

func assertWalkthroughStages(t *testing.T, label string, steps []handoffWalkthroughStep, wantStages []string) {
	t.Helper()

	if len(steps) == 0 {
		t.Fatalf("%s walkthroughSteps got empty, want %d steps", label, len(wantStages))
	}
	gotStages := make([]string, 0, len(steps))
	for i, s := range steps {
		if gotStep, wantStep := s.Step, i+1; gotStep != wantStep {
			t.Errorf("%s walkthroughSteps[%d].step got %d, want %d", label, i, gotStep, wantStep)
		}
		gotStages = append(gotStages, s.Stage)
	}
	if !slices.Equal(gotStages, wantStages) {
		t.Errorf("%s walkthroughSteps stages got %v, want %v", label, gotStages, wantStages)
	}
}

func diffBaselineFields(recorded, observed handoffBaselineFixture) []string {
	var diffs []string
	if recorded.AppVersion != observed.AppVersion {
		diffs = append(diffs, "appVersion")
	}
	if recorded.SDKVersion != observed.SDKVersion {
		diffs = append(diffs, "sdkVersion")
	}
	if recorded.SourceCommit != observed.SourceCommit {
		diffs = append(diffs, "sourceCommit")
	}
	if recorded.EnvironmentDigest != observed.EnvironmentDigest {
		diffs = append(diffs, "environmentDigest")
	}
	if recorded.InstalledPluginsDigest != observed.InstalledPluginsDigest {
		diffs = append(diffs, "installedPluginsDigest")
	}
	if recorded.RevocationSnapshotDigest != observed.RevocationSnapshotDigest {
		diffs = append(diffs, "revocationSnapshotDigest")
	}
	return diffs
}

func parseRFC3339(t *testing.T, label, value string) time.Time {
	t.Helper()

	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %s (%q) as RFC3339 got err %v, want nil", label, value, err)
	}
	return parsed
}

func assertPreConfigRestoreReadOrder(t *testing.T, label string, steps []string) {
	t.Helper()

	stopIdx := slices.Index(steps, "stop_failed_backend_and_confirm_job_empty")
	swapIdx := slices.Index(steps, "swap_previous_runtime_environment_back")
	verifyIdx := slices.Index(steps, "verify_backup_archive_and_sqlite_snapshot_self_contained")
	restoreIdx := slices.Index(steps, "restore_same_batch_config_data_history_before_config_import_or_db_open")
	sidecarIdx := slices.Index(steps, "remove_stale_sqlite_wal_shm_journal_sidecars_after_verified_restore")
	restartIdx := slices.Index(steps, "start_restored_backend_and_verify_business_ready")

	if stopIdx < 0 || swapIdx < 0 || verifyIdx < 0 || restoreIdx < 0 || sidecarIdx < 0 || restartIdx < 0 {
		t.Fatalf("%s restoreReadOrder got %v, want all 6 required steps", label, steps)
	}
	if !(stopIdx < swapIdx && swapIdx < verifyIdx && verifyIdx < restoreIdx && restoreIdx < sidecarIdx && sidecarIdx < restartIdx) {
		t.Errorf(
			"%s restoreReadOrder indices got (stop:%d, swap:%d, verify:%d, restore:%d, sidecar:%d, restart:%d), want strict ascending order",
			label, stopIdx, swapIdx, verifyIdx, restoreIdx, sidecarIdx, restartIdx,
		)
	}
}
