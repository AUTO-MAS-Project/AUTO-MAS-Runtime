package relay

import (
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

// diagnoseAttempt 只写当前尝试的安全标量，不保存错误、地址或响应正文。
func diagnoseAttempt(diagnostics []*AttemptOutcome, kind, operation string, status int, cause error) {
	if len(diagnostics) == 0 || diagnostics[0] == nil {
		return
	}
	d := diagnostics[0]
	d.FailureKind, d.Operation = kind, operation
	if status >= 100 && status <= 599 {
		d.HTTPStatus = status
	}
	var errno syscall.Errno
	if errors.As(cause, &errno) {
		d.WindowsError = uint64(errno)
	}
}

func diagnoseNetwork(diagnostics []*AttemptOutcome, cause error) {
	diagnoseAttempt(diagnostics, mirror.NetworkFailureKind(cause).String(), "request", 0, cause)
}

func (e *engine) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

func (e *engine) finishAttempt(ctx context.Context, route Route, attempt *AttemptOutcome, outcome Outcome, startedAt time.Time) {
	attempt.Outcome = outcome
	attempt.Duration = max(time.Duration(0), e.now().Sub(startedAt))
	if attempt.FailureKind == "" {
		attempt.FailureKind = outcome.String()
	}
	e.recordPackageFailure(ctx, route, *attempt)
}

// 只有明确的连通性、超时和服务端故障能跨请求降级；文件校验与本地错误留在本次诊断中。
func (e *engine) recordPackageFailure(ctx context.Context, route Route, attempt AttemptOutcome) {
	h := e.cfg.PackageHistory
	if h == nil || (route != RouteSimple && route != RoutePackages) {
		return
	}
	var kind string
	switch attempt.Outcome {
	case OutcomeConnectTimeout, OutcomeReadTimeout:
		kind = "timeout"
	case OutcomeHTTPStatus:
		kind = mirror.PackageHTTPFailure(attempt.HTTPStatus)
	case OutcomeNetwork:
		switch attempt.FailureKind {
		case "dns_timeout", "connect_timeout", "network_timeout":
			kind = "timeout"
		case "proxy_failed", "dns_failed", "tls_certificate", "tls_failed", "connect_failed", "network_failed", "network":
			kind = "connection"
		}
	}
	if kind != "" {
		h.RecordFailure(ctx, attempt.Source, "", kind)
	}
}

// recordLocalFailure 保留尚未归属上游的文件级故障，不改变失败源或回退选择。
func (e *engine) recordLocalFailure(plan *chunkPlan, kind, operation string, cause error) {
	attempt := AttemptOutcome{Outcome: OutcomeNetwork}
	diagnoseAttempt([]*AttemptOutcome{&attempt}, kind, operation, 0, cause)
	plan.mu.Lock()
	plan.attempts = append(plan.attempts, attempt)
	plan.mu.Unlock()
}

func attemptLogFields(attempt AttemptOutcome, route Route, item string) map[string]any {
	fields := map[string]any{
		"route": route.String(), "item": item, "source": attempt.Source, "outcome": attempt.Outcome,
		"failureKind": attempt.FailureKind, "durationMs": max(int64(0), attempt.Duration.Milliseconds()),
	}
	if attempt.Operation != "" {
		fields["operation"] = attempt.Operation
	}
	if attempt.HTTPStatus != 0 {
		fields["httpStatus"] = attempt.HTTPStatus
	}
	if attempt.WindowsError != 0 {
		fields["windowsError"] = attempt.WindowsError
	}
	return fields
}
