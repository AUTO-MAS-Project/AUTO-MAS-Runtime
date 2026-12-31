package cli

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/version"
)

func TestVersionCommand_HumanOutput(t *testing.T) {
	t.Parallel()
	result := runCLI(t, context.Background(), "version")
	if result.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0", result.exitCode)
	}
	if !strings.Contains(result.stdout, "HELLO") {
		t.Errorf("stdout = %q, want human HELLO line", result.stdout)
	}
	if !strings.Contains(result.stdout, "Runtime dev") {
		t.Errorf("stdout = %q, want runtime version line", result.stdout)
	}
	if !strings.Contains(result.stdout, "协议 1") {
		t.Errorf("stdout = %q, want protocol version line", result.stdout)
	}
	if !strings.Contains(result.stdout, "RESULT success=true") {
		t.Errorf("stdout = %q, want human success RESULT line", result.stdout)
	}
	if strings.Contains(result.stderr, "ERROR") {
		t.Errorf("stderr = %q, want no error", result.stderr)
	}
}

func TestVersionCommand_NDJSONDetails(t *testing.T) {
	t.Parallel()
	result := runCLI(t, context.Background(), "--output", "ndjson", "version")
	if result.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0", result.exitCode)
	}
	events := parseNDJSON(t, result.stdout)
	caps, _ := events[0].object["capabilities"].([]any)
	foundCandidateCap, foundTwoDirCap := false, false
	foundOperationCap, foundLifecycleCap, foundRotationCap := false, false, false
	for _, item := range caps {
		switch item {
		case string(protocol.CapabilityCandidateSolveV1):
			foundCandidateCap = true
		case string(protocol.CapabilityOperationHandoff):
			foundOperationCap = true
		case string(protocol.CapabilityTwoDirBackup):
			foundTwoDirCap = true
		case string(protocol.CapabilityPruneBackups):
			foundRotationCap = true
		case string(protocol.CapabilityOperationLifecycle):
			foundLifecycleCap = true
		}
	}
	wantCandidate := runtime.GOOS == "windows" || runtime.GOOS == "linux"
	if foundCandidateCap != wantCandidate {
		t.Errorf("hello capabilities = %v, want %s present = %v", caps, protocol.CapabilityCandidateSolveV1, wantCandidate)
	}
	if foundTwoDirCap != wantCandidate {
		t.Errorf("unexpected two directory backup capability: %v", caps)
	}
	if foundRotationCap != wantCandidate {
		t.Errorf("unexpected operation rotation capability: %v", caps)
	}
	if foundLifecycleCap != wantCandidate {
		t.Errorf("unexpected operation lifecycle capability: %v", caps)
	}
	if foundOperationCap != wantCandidate {
		t.Errorf("hello capabilities = %v, want %s present = %v", caps, protocol.CapabilityOperationHandoff, wantCandidate)
	}
	last := events[len(events)-1]
	if eventType(last) != string(protocol.TypeResult) {
		t.Fatalf("last event type = %q, want result", eventType(last))
	}
	if success, ok := last.object["success"].(bool); !ok || !success {
		t.Errorf("result success = %v, want true", last.object["success"])
	}
	details, ok := last.object["details"].(map[string]any)
	if !ok {
		t.Fatalf("result details = %#v, want object", last.object["details"])
	}
	if got := details["runtimeVersion"]; got != "dev" {
		t.Errorf("details.runtimeVersion = %v, want dev", got)
	}
	if got := details["alphaBackend"]; got != "dev" {
		t.Errorf("details.alphaBackend = %v, want dev", got)
	}
	if got := details["bootstrapEnvironmentReuse"]; got != true {
		t.Errorf("details.bootstrapEnvironmentReuse = %v, want true", got)
	}
	if got := details["candidateSolve"]; got != wantCandidate {
		t.Errorf("details.candidateSolve = %v, want %v", got, wantCandidate)
	}
	if got := details["operationHandoff"]; got != wantCandidate {
		t.Errorf("details.operationHandoff = %v, want %v", got, wantCandidate)
	}
	if details["mirrorResolve"] != true {
		t.Errorf("details.mirrorResolve = %v, want true", details["mirrorResolve"])
	}
	if got := details["protocolVersion"]; got != float64(protocol.Version) {
		t.Errorf("details.protocolVersion = %v, want %d", got, protocol.Version)
	}
	if got := details["commit"]; got != "" {
		t.Errorf("details.commit = %v, want empty", got)
	}
	if got := details["buildDate"]; got != "" {
		t.Errorf("details.buildDate = %v, want empty", got)
	}
	if got, ok := details["goVersion"].(string); !ok || !strings.HasPrefix(got, "go") {
		t.Errorf("details.goVersion = %v, want go prefix", details["goVersion"])
	}
}

func TestVersionCommand_InjectedValues(t *testing.T) {
	t.Parallel()
	var stdout strings.Builder
	var stderr strings.Builder
	code := Execute(
		context.Background(),
		[]string{"--output", "ndjson", "version"},
		IO{
			In:  strings.NewReader(""),
			Out: &stdout,
			Err: &stderr,
		},
		WithCWD(t.TempDir()),
		WithClock(func() time.Time {
			return time.Date(2026, 8, 2, 8, 0, 0, 0, time.UTC)
		}),
		WithVersionSource(func(context.Context) (version.Info, error) {
			return version.Info{
				Version:   "v9.9.9",
				Protocol:  protocol.Version,
				Commit:    "0123456789abcdef0123456789abcdef01234567",
				BuildDate: "2026-08-02",
				GoVersion: "go1.26.5",
			}, nil
		}),
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	events := parseNDJSON(t, stdout.String())
	if got := eventString(events[0], "runtimeVersion"); got != "v9.9.9" {
		t.Errorf("hello runtimeVersion = %q, want v9.9.9", got)
	}
	details := events[len(events)-1].object["details"].(map[string]any)
	if got := details["runtimeVersion"]; got != "v9.9.9" {
		t.Errorf("details.runtimeVersion = %v, want v9.9.9", got)
	}
	if got := details["commit"]; got != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("details.commit = %v, want injected commit", got)
	}
	if got := details["buildDate"]; got != "2026-08-02" {
		t.Errorf("details.buildDate = %v, want injected build date", got)
	}
	if got := details["goVersion"]; got != "go1.26.5" {
		t.Errorf("details.goVersion = %v, want injected go version", got)
	}
}

// 版本源失败是内部故障，不是协议输出失败。架构设计要求「任何命令都不得把内部
// 故障伪装成输出写失败」，因此这里断言 INTERNAL_ERROR。
// 本用例此前断言 OUTPUT_WRITE_FAILED，是固化了缺陷行为，已随修复一并纠正。
func TestVersionCommand_SourceErrorMapsToInternalError(t *testing.T) {
	t.Parallel()
	var stdout strings.Builder
	var stderr strings.Builder
	code := Execute(
		context.Background(),
		[]string{"--output", "ndjson", "version"},
		IO{
			In:  strings.NewReader(""),
			Out: &stdout,
			Err: &stderr,
		},
		WithCWD(t.TempDir()),
		WithVersionSource(func(context.Context) (version.Info, error) {
			return version.Info{}, errors.New("version source failed")
		}),
	)
	if code != protocol.ExitCodePreconditionFailed {
		t.Fatalf("exit code = %d, want %d", code, protocol.ExitCodePreconditionFailed)
	}
	events := parseNDJSON(t, stdout.String())
	var errorEvent, resultEvent parsedEvent
	for _, event := range events {
		switch eventType(event) {
		case string(protocol.TypeError):
			errorEvent = event
		case string(protocol.TypeResult):
			resultEvent = event
		}
	}
	if got := eventString(errorEvent, "code"); got != string(protocol.CodeInternalError) {
		t.Errorf("error code = %q, want INTERNAL_ERROR", got)
	}
	if got := eventString(errorEvent, "message"); got != "无法获取版本信息" {
		t.Errorf("error message = %q, want 无法获取版本信息", got)
	}
	if got := eventString(resultEvent, "code"); got != string(protocol.CodeInternalError) {
		t.Errorf("result code = %q, want INTERNAL_ERROR", got)
	}
}

// 版本源返回 DeadlineExceeded 时同样要落到取消语义，而不是 INTERNAL_ERROR，
// 否则超时会被当成内部故障并触发遥测上报。
func TestVersionCommand_DeadlineExceededSourceMapsToOperationCancelled(t *testing.T) {
	t.Parallel()
	var stdout strings.Builder
	var stderr strings.Builder
	code := Execute(
		context.Background(),
		[]string{"--output", "ndjson", "version"},
		IO{
			In:  strings.NewReader(""),
			Out: &stdout,
			Err: &stderr,
		},
		WithCWD(t.TempDir()),
		WithVersionSource(func(context.Context) (version.Info, error) {
			return version.Info{}, context.DeadlineExceeded
		}),
	)
	if code != 130 {
		t.Fatalf("exit code = %d, want 130", code)
	}
	events := parseNDJSON(t, stdout.String())
	var resultEvent parsedEvent
	for _, event := range events {
		if eventType(event) == string(protocol.TypeResult) {
			resultEvent = event
		}
	}
	if got := eventString(resultEvent, "code"); got != string(protocol.CodeOperationCancelled) {
		t.Errorf("result code = %q, want OPERATION_CANCELLED", got)
	}
}

func TestVersionCommand_CancelledSourceMapsToOperationCancelled(t *testing.T) {
	t.Parallel()
	var stdout strings.Builder
	var stderr strings.Builder
	code := Execute(
		context.Background(),
		[]string{"--output", "ndjson", "version"},
		IO{
			In:  strings.NewReader(""),
			Out: &stdout,
			Err: &stderr,
		},
		WithCWD(t.TempDir()),
		WithVersionSource(func(context.Context) (version.Info, error) {
			return version.Info{}, context.Canceled
		}),
	)
	if code != 130 {
		t.Fatalf("exit code = %d, want 130", code)
	}
	events := parseNDJSON(t, stdout.String())
	var errorEvent, resultEvent parsedEvent
	for _, event := range events {
		switch eventType(event) {
		case string(protocol.TypeError):
			errorEvent = event
		case string(protocol.TypeResult):
			resultEvent = event
		}
	}
	if got := eventString(errorEvent, "code"); got != string(protocol.CodeOperationCancelled) {
		t.Errorf("error code = %q, want OPERATION_CANCELLED", got)
	}
	if got := eventString(resultEvent, "status"); got != "cancelled" {
		t.Errorf("result status = %q, want cancelled", got)
	}
}
