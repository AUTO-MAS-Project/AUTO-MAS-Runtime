package backend

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/process"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func TestBackend_RestartActivationKeepsLocalAttemptFacts(t *testing.T) {
	const responseMarker = "test-raw-response-must-not-escape"
	for _, test := range []struct {
		name      string
		detail    string
		reason    string
		blockSink bool
	}{
		{name: "business not ready", detail: "后端尚未就绪", reason: "business_not_ready"},
		{name: "backend closing", detail: "后端正在关闭，无法启动自动业务", reason: "backend_closing"},
		{name: "unknown reason", detail: responseMarker, reason: "http_rejected"},
		{name: "blocked sink does not delay restart or cleanup", detail: "后端尚未就绪", reason: "business_not_ready", blockSink: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBackendFixture(t)
			f.proc.keepAlive = true
			successor := &fakeProcess{pid: 4343, keepAlive: true}
			f.uv.procSequence = []ManagedProcess{
				&attemptTestProcess{fakeProcess: f.proc, exitCode: 17},
				successor,
			}
			capabilities := filepath.Join(f.layout.RepoDir(), "res", "runtime-capabilities.json")
			if err := os.MkdirAll(filepath.Dir(capabilities), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(capabilities, []byte(`{"deferredBusinessStart":1}`), 0o600); err != nil {
				t.Fatal(err)
			}

			var activations atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/core/startup/activate" || r.Method != http.MethodPost {
					t.Errorf("activation request = %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var err error
				if activations.Add(1) == 1 {
					_, err = io.WriteString(w, `{"startupActivation":"active"}`)
				} else {
					w.WriteHeader(http.StatusConflict)
					_, err = fmt.Fprintf(w, `{"detail":%q,"ignored":%q}`, test.detail, responseMarker)
				}
				if err != nil {
					t.Errorf("write activation response: %v", err)
				}
			}))
			t.Cleanup(server.Close)
			_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(portText)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			mailbox := NewControlMailbox(8)
			request := f.request()
			request.Port = port
			request.Control = mailbox
			request.DeferBusinessStart = true
			supervisor := f.supervisor()
			journal := &attemptTestLogger{closed: make(chan struct{})}
			if test.blockSink {
				journal.entered, journal.release = make(chan struct{}), make(chan struct{})
			}
			release := sync.OnceFunc(func() {
				if journal.release != nil {
					close(journal.release)
				}
			})
			var observedOperationID string
			supervisor.deps.AttemptLogger = func(_ context.Context, operationID string) (Logger, error) {
				observedOperationID = operationID
				return journal, nil
			}
			done := make(chan error, 1)
			finished := make(chan struct{})
			t.Cleanup(func() { release(); cancel(); <-finished; mailbox.Close() })
			go func() {
				defer close(finished)
				done <- supervisor.Supervise(ctx, request)
			}()
			if test.blockSink {
				waitFor(t, journal.entered)
			}
			waitFor(t, f.emitter.running)
			if err := mailbox.Submit(ctx, protocol.ControlCommand{Command: protocol.ControlActivate, CommandID: "initial-activate"}); err != nil {
				t.Fatal(err)
			}
			waitForStatusCommand(t, f.emitter, "initial-activate")
			f.proc.Exit()

			select {
			case err = <-done:
				assertBackendCode(t, err, protocol.CodeBackendRestartFailed)
			case <-ctx.Done():
				t.Fatal("supervisor waited for diagnostic writes")
			}
			if calls := activations.Load(); calls != 2 || f.uv.startCalls != 2 {
				t.Fatalf("activations = %d, spawned = %d, want 2 each", calls, f.uv.startCalls)
			}
			if !successor.closed {
				t.Fatal("successor cleanup did not finish")
			}
			// 仅测试等待日志写端，验证 queued 尾记录和操作编号。
			release()
			waitFor(t, journal.closed)
			if observedOperationID != request.OperationID {
				t.Fatalf("diagnostic operation ID = %q, want %q", observedOperationID, request.OperationID)
			}
			var records []string
			for _, record := range journal.records {
				if record.Stream == "runtime" {
					records = append(records, record.Fragment)
				}
			}
			want := []string{
				"backend_attempt_started supervisorPid=9001 attempt=1 uvRootPid=4242",
				"backend_attempt_replaced supervisorPid=9001 attempt=2 uvRootPid=4343 previousUvRootPid=4242 previousUvRootExitCode=17",
				"backend_activation_failed supervisorPid=9001 attempt=2 uvRootPid=4343 httpStatus=409 reason=" + test.reason,
			}
			if !reflect.DeepEqual(records, want) {
				t.Fatalf("local attempt records = %q, want %q", records, want)
			}
			if strings.Contains(err.Error(), responseMarker) || strings.Contains(strings.Join(records, "\n"), responseMarker) {
				t.Fatal("raw activation response escaped")
			}
			for _, event := range f.emitter.states() {
				for _, field := range []string{"supervisorPid", "attempt", "uvRootPid", "previousUvRootPid", "previousUvRootExitCode", "httpStatus", "reason"} {
					if _, ok := event.Details[field]; ok {
						t.Fatalf("local diagnostic %q leaked into protocol state: %#v", field, event)
					}
				}
			}
		})
	}
}

func TestBackend_AttemptLogDoesNotBackpressureFullQueue(t *testing.T) {
	journal := &attemptTestLogger{entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	queue := startAttemptLog(func(context.Context, string) (Logger, error) { return journal, nil }, "diagnostic-test-operation")
	release := sync.OnceFunc(func() { close(journal.release) })
	finish := sync.OnceFunc(queue.finish)
	var sent chan struct{}
	t.Cleanup(func() {
		release()
		if sent != nil {
			waitFor(t, sent)
		}
		finish()
		waitFor(t, journal.closed)
	})
	queue.enqueue("writer held")
	waitFor(t, journal.entered)

	sent = make(chan struct{})
	go func() {
		for range attemptLogCapacity + 2 {
			queue.enqueue("bounded memory")
		}
		close(sent)
	}()
	waitFor(t, sent)
	if got := len(queue); got != attemptLogCapacity {
		t.Fatalf("queued diagnostics = %d, want %d", got, attemptLogCapacity)
	}
	finish()
	release()
	waitFor(t, journal.closed)
	if got := len(journal.records); got != attemptLogCapacity+1 {
		t.Fatalf("written diagnostics = %d, want %d", got, attemptLogCapacity+1)
	}
}

type attemptTestLogger struct {
	fakeLogger
	blockOnce sync.Once
	entered   chan struct{}
	release   chan struct{}
	closed    chan struct{}
}

func (l *attemptTestLogger) Record(ctx context.Context, record process.StreamRecord) error {
	if l.release != nil {
		l.blockOnce.Do(func() { close(l.entered); <-l.release })
	}
	return l.fakeLogger.Record(ctx, record)
}

func (l *attemptTestLogger) Close() error {
	err := l.fakeLogger.Close()
	close(l.closed)
	return err
}

type attemptTestProcess struct {
	*fakeProcess
	exitCode int
}

func (p *attemptTestProcess) Wait(ctx context.Context) (process.ExitResult, error) {
	result, err := p.fakeProcess.Wait(ctx)
	if err == nil {
		result.ExitCode = p.exitCode
	}
	return result, err
}
