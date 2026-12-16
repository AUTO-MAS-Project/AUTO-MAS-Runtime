package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/process"
)

// activationResponseError 的分类只供本机日志，不影响放行判定或协议错误。
type activationResponseError struct {
	status int
	reason string
}

func (e *activationResponseError) Error() string {
	return fmt.Sprintf("backend activation returned status %d", e.status)
}

func newActivationResponseError(method string, status int, body []byte) *activationResponseError {
	reason := "http_rejected"
	if status == http.StatusOK {
		reason = "invalid_response"
	}
	// 只识别既有放行接口的固定拒绝原因。自由文本及未知版本的响应不进入日志。
	if method == http.MethodPost && status == http.StatusConflict && len(body) <= 4096 {
		var result struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &result) == nil {
			switch result.Detail {
			case "后端尚未就绪":
				reason = "business_not_ready"
			case "后端正在关闭，无法启动自动业务":
				reason = "backend_closing"
			}
		}
	}
	return &activationResponseError{status: status, reason: reason}
}

const attemptLogCapacity = 16

// attemptLog 只有监督循环发送和封口；写端的文件打开、记录和关闭均不占用监督循环。
type attemptLog chan string

func startAttemptLog(factory func(context.Context, string) (Logger, error), operationID string) attemptLog {
	if factory == nil {
		return nil
	}
	queue := make(attemptLog, attemptLogCapacity)
	go queue.write(factory, operationID)
	return queue
}

func (q attemptLog) write(factory func(context.Context, string) (Logger, error), operationID string) {
	var logger Logger
	defer func() {
		if logger != nil {
			// 独立观察者的收口从不改变监督结果。
			_ = logger.Close()
		}
	}()
	for message := range q {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if logger == nil {
			var err error
			logger, err = factory(ctx, operationID)
			if err != nil || logger == nil {
				cancel()
				return
			}
		}
		// 保留最初的业务错误；诊断写入失败不回传。
		_ = logger.Record(ctx, process.StreamRecord{Stream: "runtime", Fragment: message, EndOfLine: true})
		cancel()
	}
}

func (q attemptLog) enqueue(message string) {
	select {
	case q <- message:
	default:
		// 磁盘阻塞时允许丢诊断，不施加反压。
	}
}

func (q attemptLog) finish() {
	if q != nil {
		close(q)
	}
}

func (a *controlAttempt) recordLocal(request Request, event, fields string) {
	if a.diagnostics == nil {
		return
	}
	// 独立日志仍使用同一监督会话的 operationId。uv 根 PID 不是业务 PID。
	message := fmt.Sprintf("%s supervisorPid=%d attempt=%d uvRootPid=%d%s",
		event, request.RuntimePID, a.number, a.process.PID(), fields)
	a.diagnostics.enqueue(message)
}

func (a *controlAttempt) recordReplacement(request Request, previousRootPID uint32, previousExitCode *int) {
	fields := fmt.Sprintf(" previousUvRootPid=%d", previousRootPID)
	if previousExitCode != nil {
		fields += fmt.Sprintf(" previousUvRootExitCode=%d", *previousExitCode)
	}
	a.recordLocal(request, "backend_attempt_replaced", fields)
}

func (a *controlAttempt) recordActivationFailure(request Request, err error) {
	fields := " reason=activation_failed"
	var rejected *activationResponseError
	switch {
	case errors.As(err, &rejected):
		fields = fmt.Sprintf(" httpStatus=%d reason=%s", rejected.status, rejected.reason)
	case errors.Is(err, context.DeadlineExceeded):
		fields = " reason=activation_timeout"
	}
	a.recordLocal(request, "backend_activation_failed", fields)
}
