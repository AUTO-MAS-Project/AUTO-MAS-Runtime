//go:build linux || darwin

package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/health"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestPOSIXBackend_RealRuntimeLifecycle(t *testing.T) {
	binaries := t.TempDir()
	runtimeBinary := buildPOSIXFixture(t, binaries, "runtime", "../../cmd/auto-mas-runtime")
	uvBinary := buildPOSIXFixture(t, binaries, "uv", "../../testdata/fakeuv")
	backendBinary := buildPOSIXFixture(t, binaries, "backend", "../../testdata/fakebackend")
	for _, tc := range []struct {
		name           string
		force          bool
		explicit       bool
		managed        bool
		restart        bool
		exhaustRestart bool
		reuse          bool
		broken         bool
		mismatch       bool
		wrongArch      bool
		logRotation    bool
	}{
		{name: "stdin EOF"},
		{name: "shutdown control", explicit: true},
		{name: "shutdown timeout", force: true},
		{name: "managed stdin EOF", managed: true},
		{name: "managed shutdown timeout", managed: true, force: true, explicit: true},
		{name: "managed single restart", managed: true, restart: true},
		{name: "managed second crash", managed: true, restart: true, exhaustRestart: true},
		{name: "managed identity mismatch", managed: true, mismatch: true},
		{name: "managed wrong interpreter architecture", managed: true, wrongArch: true},
		{name: "single restart", restart: true},
		{name: "development second crash", restart: true, exhaustRestart: true},
		{name: "reuse managed environment", reuse: true, explicit: true},
		{name: "reuse wrong interpreter architecture", reuse: true, wrongArch: true},
		{name: "broken stdout and stdin EOF", broken: true},
		{name: "Darwin log rotation and stream truncation", logRotation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.exhaustRestart || tc.wrongArch || tc.logRotation) && runtime.GOOS != "darwin" {
				t.Skip("requires native launchd")
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			app := filepath.Join(root, "app")
			repo := filepath.Join(root, "repo")
			if err = os.MkdirAll(app, 0700); err != nil {
				t.Fatal(err)
			}
			layout, err := config.NewLayout(app, root)
			if err != nil {
				t.Fatal(err)
			}
			if tc.managed {
				repo = layout.RepoDir()
			}
			uvPath, err := layout.UVExecutable(uv.FixedVersion)
			if err != nil {
				t.Fatal(err)
			}
			python := config.PythonExecutableInVenv(filepath.Join(repo, ".venv"))
			if tc.managed || tc.reuse {
				python = layout.VenvPythonExecutable()
			}
			backendPath := python
			if tc.reuse && runtime.GOOS == "darwin" {
				arch := "x86_64"
				if runtime.GOARCH == "arm64" {
					arch = "aarch64"
				}
				backendPath = filepath.Join(layout.PythonDir(), "cpython-3.12.13-macos-"+arch+"-none", "bin", "python3.12")
				if err := os.MkdirAll(filepath.Dir(python), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(backendPath, python); err != nil {
					t.Fatal(err)
				}
			}
			interpreter := backendBinary
			if tc.wrongArch {
				otherArch := "arm64"
				if runtime.GOARCH == "arm64" {
					otherArch = "amd64"
				}
				t.Setenv("GOARCH", otherArch)
				t.Setenv("CGO_ENABLED", "0")
				interpreter = buildPOSIXFixture(t, root, "other-arch-backend", "../../testdata/fakebackend")
			}
			for target, source := range map[string]string{uvPath: uvBinary, backendPath: interpreter} {
				if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(source)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(target, data, 0700); err != nil {
					t.Fatal(err)
				}
			}
			venvConfig := filepath.Join(repo, ".venv", "pyvenv.cfg")
			if tc.reuse {
				venvConfig = layout.VenvConfigFile()
			}
			for target, data := range map[string]string{
				filepath.Join(repo, "main.py"):        "# fake backend\n",
				filepath.Join(repo, "pyproject.toml"): "[project]\nname='fixture'\nversion='1.0.0'\n",
				venvConfig:                            "home = managed\n",
			} {
				if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(target, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			port := pickPOSIXBackendPort(t)
			shutdown := filepath.Join(root, "shutdown")
			grandchildPIDFile := filepath.Join(root, "grandchild.pid")
			uvRecord := filepath.Join(root, "uv.ndjson")
			backendConfig := map[string]any{"shutdownFile": shutdown, "spawnGrandchild": true, "grandchildLifetimeMs": 60000, "health": []any{map[string]any{"ready": true, "backgroundStatus": "ready", "protocol": 1}}}
			var logPath, longLine string
			const stderrLine = "后端标准错误"
			if tc.logRotation {
				logPath = seedPOSIXRuntimeLogNearCapacity(t, layout)
				longLine = strings.Repeat("日志🧪", 110_000) + "长行末尾"
				backendConfig["events"] = []map[string]string{
					{"stream": "stdout", "line": longLine},
					{"stream": "stderr", "line": stderrLine},
				}
			}
			if tc.force {
				backendConfig["shutdownDelayMs"] = 10000
			}
			if tc.broken {
				backendConfig["shutdownEvents"] = []any{map[string]string{"stream": "stdout", "line": "closing after host disconnect"}}
			}
			if tc.restart {
				backendConfig["crashAfterHealthRequests"] = 3
				backendConfig["crashExitCode"] = 73
			}
			if tc.exhaustRestart {
				// 父进程退出后让后代继续持有 stdout 和 stderr，由 launchd 回收。
				backendConfig["leaveGrandchildOnCrash"] = true
				backendConfig["grandchildPidFile"] = grandchildPIDFile
			}
			if tc.managed {
				commit := seedPOSIXManagedRepository(t, layout)
				if tc.mismatch {
					commit = strings.Repeat("f", 40)
				}
				backendConfig["health"] = []any{map[string]any{"ready": true, "backgroundStatus": "ready", "protocol": 1, "version": "v1.0.0", "commit": commit}}
			}
			backendConfigPath := writePOSIXJSON(t, root, "backend.json", backendConfig)
			runPrefix := []string{"run"}
			if tc.reuse {
				runPrefix = append(runPrefix, "--no-project", "--no-python-downloads", "--python", python, "python")
			}
			uvConfigPath := writePOSIXJSON(t, root, "uv.json", map[string]any{"rules": []any{map[string]any{"argumentsPrefix": []string{"--version"}, "stdout": []string{"uv " + uv.FixedVersion}}, map[string]any{"argumentsPrefix": runPrefix, "exec": python}}})
			args := []string{"--app-root", app, "--output", "ndjson", "backend", "supervise", "--mode", "development", "--repo", repo, "--port", strconv.Itoa(port), "--shutdown-timeout", "1"}
			if tc.managed {
				args = []string{"--app-root", app, "--output", "ndjson", "backend", "supervise", "--mode", "managed", "--port", strconv.Itoa(port), "--shutdown-timeout", "1"}
			}
			if tc.reuse {
				args = append(args, "--reuse-managed-environment")
			}
			command := exec.CommandContext(t.Context(), runtimeBinary, args...)
			command.Env = append(os.Environ(), "FAKE_UV_CONFIG="+uvConfigPath, "FAKE_BACKEND_CONFIG="+backendConfigPath, "AUTO_MAS_TELEMETRY=disabled")
			if tc.exhaustRestart || tc.wrongArch {
				command.Env = append(command.Env, "FAKE_UV_RECORD="+uvRecord)
			}
			stdin, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			command.Stderr = &stderr
			if err = command.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			events := make(chan map[string]any, 128)
			go func() {
				scanner := bufio.NewScanner(stdout)
				if tc.logRotation {
					scanner.Buffer(make([]byte, 64<<10), 2<<20)
				}
				for scanner.Scan() {
					var event map[string]any
					if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
						events <- map[string]any{"type": "invalid"}
						continue
					}
					events <- event
				}
				close(events)
			}()
			go func() { done <- command.Wait() }()
			t.Cleanup(func() { _ = stdin.Close(); _ = command.Process.Kill() })
			timeout := time.NewTimer(20 * time.Second)
			defer timeout.Stop()
			running := false
			runningCount := 0
			var grandchildren []uint32
			results := 0
			forced := false
			protocolLogs := map[string][]string{}
			for {
				select {
				case event, ok := <-events:
					if !ok {
						expectedResults := 1
						if tc.broken {
							expectedResults = 0
						}
						if running == (tc.mismatch || tc.wrongArch) || results != expectedResults || tc.restart && runningCount != 2 {
							t.Fatalf("got running %v results %d stderr %s", running, results, stderr.String())
						}
						if tc.force && !forced {
							t.Fatal("missing forced termination warning")
						}
						select {
						case err := <-done:
							if tc.mismatch || tc.exhaustRestart {
								var exitErr *exec.ExitError
								if !errors.As(err, &exitErr) || exitErr.ExitCode() != int(protocol.ExitCodeBackendFailure) {
									t.Fatalf("backend failure exit = %v, want %d", err, protocol.ExitCodeBackendFailure)
								}
							} else if tc.wrongArch {
								var exitErr *exec.ExitError
								if !errors.As(err, &exitErr) || exitErr.ExitCode() != int(protocol.ExitCodeEnvironmentFailure) {
									t.Fatalf("interpreter architecture failure exit = %v, want %d", err, protocol.ExitCodeEnvironmentFailure)
								}
							} else if tc.broken {
								var exitErr *exec.ExitError
								if !errors.As(err, &exitErr) || exitErr.ExitCode() != int(protocol.ExitCodePreconditionFailed) {
									t.Fatalf("broken stdout exit = %v, want %d", err, protocol.ExitCodePreconditionFailed)
								}
							} else if err != nil {
								t.Fatal(err)
							}
						case <-timeout.C:
							t.Fatal("runtime wait timed out")
						}
						if !tc.force && !tc.mismatch && !tc.exhaustRestart && !tc.wrongArch {
							if data, err := os.ReadFile(shutdown); err != nil || strings.TrimSpace(string(data)) != "graceful" {
								t.Fatalf("shutdown marker %q %v", data, err)
							}
						}
						if tc.exhaustRestart {
							assertPOSIXCrashCleanup(t, layout, port, uvRecord, grandchildren)
						}
						if tc.wrongArch {
							if _, err := os.Lstat(uvRecord); !errors.Is(err, os.ErrNotExist) {
								t.Fatalf("uv invocation file stat = %v, want not found", err)
							}
						}
						if tc.logRotation {
							assertPOSIXRotatedLogs(t, logPath, longLine, stderrLine, protocolLogs)
						}
						if tc.reuse {
							if _, err := os.Lstat(filepath.Join(repo, ".venv")); !os.IsNotExist(err) {
								t.Fatalf("source .venv stat = %v, want no local environment", err)
							}
						}
						return
					}
					if event["type"] == "invalid" {
						t.Fatal("non-NDJSON stdout")
					}
					if tc.logRotation && event["type"] == "log" && event["source"] == "backend" {
						stream, _ := event["stream"].(string)
						message, _ := event["message"].(string)
						protocolLogs[stream] = append(protocolLogs[stream], message)
					}
					if event["type"] == "state" && event["status"] == "running" {
						running = true
						runningCount++
						if tc.broken {
							if err := stdout.Close(); err != nil {
								t.Fatal(err)
							}
						}
						if tc.exhaustRestart {
							data, readErr := os.ReadFile(grandchildPIDFile)
							if readErr != nil {
								t.Fatal(readErr)
							}
							pid, parseErr := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
							if parseErr != nil || pid == 0 {
								t.Fatalf("grandchild PID = %q, want nonzero PID: %v", data, parseErr)
							}
							grandchildren = append(grandchildren, uint32(pid))
						}
						if tc.restart && (runningCount == 1 || tc.exhaustRestart) {
							req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, health.HealthURLForPort(port), nil)
							if err != nil {
								t.Fatal(err)
							}
							response, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
							if err != nil {
								t.Fatal(err)
							}
							if err = response.Body.Close(); err != nil {
								t.Fatal(err)
							}
							continue
						}
						if tc.explicit {
							_, err = fmt.Fprintln(stdin, `{"protocol":1,"command":"shutdown","commandId":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`)
						} else {
							err = stdin.Close()
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					if event["type"] == "warning" && event["code"] == "BACKEND_FORCE_TERMINATED" {
						forced = true
					}
					if event["type"] == "result" {
						results++
						if tc.mismatch {
							if event["success"] != false || event["code"] != string(protocol.CodeBackendIdentityMismatch) {
								t.Fatalf("identity mismatch result: %+v; stderr %s", event, stderr.String())
							}
						} else if tc.exhaustRestart {
							if event["success"] != false || event["code"] != string(protocol.CodeBackendExitedUnexpectedly) {
								t.Fatalf("second crash result: %+v; stderr %s", event, stderr.String())
							}
						} else if tc.wrongArch {
							details, _ := event["details"].(map[string]any)
							if event["success"] != false || event["code"] != string(protocol.CodeEnvironmentBroken) || details["reason"] != "executable_arch" {
								t.Fatalf("wrong interpreter architecture result: %+v", event)
							}
						} else if event["success"] != true {
							t.Fatalf("failed result: %+v; stderr %s", event, stderr.String())
						}
					}
				case <-timeout.C:
					t.Fatalf("lifecycle timeout; running=%v stderr=%s", running, stderr.String())
				}
			}
		})
	}
}

const posixSeedLogSize = filesystem.MaxRuntimeLogBytes - (256 << 10)
const posixSeedLogPrefix = "old segment sentinel\n"

func seedPOSIXRuntimeLogNearCapacity(t *testing.T, layout *config.Layout) string {
	t.Helper()
	path, err := layout.RuntimeLogSegmentFile("backend supervise", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(posixSeedLogPrefix), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, posixSeedLogSize); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertPOSIXRotatedLogs(t *testing.T, oldPath, longLine, stderrLine string, events map[string][]string) {
	t.Helper()
	stdout := events["stdout"]
	if len(stdout) != 1 {
		t.Fatalf("stdout protocol event count = %d, want 1", len(stdout))
	}
	const truncation = "...[truncated]"
	prefix, ok := strings.CutSuffix(stdout[0], truncation)
	const protocolLimit = 1 << 20
	if !ok || len(stdout[0]) > protocolLimit || len(stdout[0]) < protocolLimit-3 ||
		!utf8.ValidString(stdout[0]) || !strings.HasPrefix(longLine, prefix) {
		t.Fatalf("stdout protocol event size = %d, want bounded UTF-8 and truncation marker", len(stdout[0]))
	}
	if stderr := events["stderr"]; len(stderr) != 1 || stderr[0] != stderrLine {
		t.Fatalf("stderr protocol events = %q, want %q once", stderr, stderrLine)
	}

	old, err := os.Open(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := old.Stat()
	if err != nil || info.Size() <= posixSeedLogSize || info.Size() > filesystem.MaxRuntimeLogBytes {
		t.Fatalf("old log = %v, %v, want append before reaching capacity", info, err)
	}
	sentinel := make([]byte, len(posixSeedLogPrefix))
	if _, err := io.ReadFull(old, sentinel); err != nil || string(sentinel) != posixSeedLogPrefix {
		t.Fatalf("old log prefix = %q, %v, want original sentinel", sentinel, err)
	}
	if _, err := old.Seek(posixSeedLogSize, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	nextPath := strings.TrimSuffix(oldPath, ".log") + ".001.log"
	next, err := os.Open(nextPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := next.Close(); err != nil {
			t.Error(err)
		}
	})
	var fileStdout, fileStderr strings.Builder
	for _, segment := range []*os.File{old, next} {
		decoder := json.NewDecoder(segment)
		for {
			var entry struct {
				Message string `json:"message"`
				Details struct {
					Stream string `json:"stream"`
				} `json:"details"`
			}
			if err := decoder.Decode(&entry); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("decode %s: %v", segment.Name(), err)
			}
			switch entry.Details.Stream {
			case "stdout":
				fileStdout.WriteString(entry.Message)
			case "stderr":
				fileStderr.WriteString(entry.Message)
			}
		}
	}
	if fileStdout.String() != longLine || fileStderr.String() != stderrLine {
		t.Fatalf("full file output bytes = stdout %d / stderr %d, want %d / %d", fileStdout.Len(), fileStderr.Len(), len(longLine), len(stderrLine))
	}
}

func assertPOSIXCrashCleanup(t *testing.T, layout *config.Layout, port int, uvRecord string, grandchildren []uint32) {
	t.Helper()
	if len(grandchildren) != 2 || grandchildren[0] == grandchildren[1] {
		t.Fatalf("grandchild PIDs = %v, want one distinct PID per generation", grandchildren)
	}
	trace, err := os.ReadFile(uvRecord)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(trace))
	starts := 0
	for {
		var invocation struct {
			Arguments []string `json:"arguments"`
		}
		err := decoder.Decode(&invocation)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(invocation.Arguments) > 0 && invocation.Arguments[0] == "run" {
			starts++
		}
	}
	if starts != 2 {
		t.Fatalf("uv run invocations = %d, want 2", starts)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	probe := state.NewSystemPIDProbe()
	for _, pid := range grandchildren {
		for {
			alive, err := probe.Alive(ctx, pid)
			if err != nil {
				t.Fatalf("check grandchild PID %d: %v", pid, err)
			}
			if !alive {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("grandchild PID %d survived Runtime exit", pid)
			case <-tick.C:
			}
		}
	}
	if _, err := os.Lstat(layout.BackendStateFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backend transaction stat = %v, want not found", err)
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("bind released backend port: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}

func buildPOSIXFixture(t *testing.T, root, name, source string) string {
	t.Helper()
	path := filepath.Join(root, name)
	command := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", path, source)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	return path
}
func writePOSIXJSON(t *testing.T, root, name string, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, name)
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func seedPOSIXManagedRepository(t *testing.T, layout *config.Layout) string {
	t.Helper()
	repo, err := git.PlainInit(layout.RepoDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	version := layout.RepoVersionFile()
	if err = os.MkdirAll(filepath.Dir(version), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(version, []byte(`{"version":"v1.0.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main.py", "pyproject.toml", "res/version.json"} {
		if _, err = worktree.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := worktree.Commit("fixture", &git.CommitOptions{Author: &object.Signature{Name: "fixture", Email: "test@example.invalid", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	branch := plumbing.NewBranchReferenceName("release/v1.0.0")
	if err = repo.Storer.SetReference(plumbing.NewHashReference(branch, hash)); err != nil {
		t.Fatal(err)
	}
	if err = repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branch)); err != nil {
		t.Fatal(err)
	}
	if err = repo.Storer.SetShallow([]plumbing.Hash{hash}); err != nil {
		t.Fatal(err)
	}
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{catalog.Sources(mirror.KindGit)[0].BaseURL()}}); err != nil {
		t.Fatal(err)
	}
	store, err := state.NewStore(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := store.NewReadyEnvironment("v1.0.0", hash.String())
	if err != nil {
		t.Fatal(err)
	}
	if err = store.WriteEnvironment(t.Context(), ready); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	return hash.String()
}

func pickPOSIXBackendPort(t *testing.T) int {
	t.Helper()
	// 避开系统自动分配的高位端口，防止随后启动的回环中继抢占刚释放的探测端口。
	for i := 0; i < 100; i++ {
		port := 20000 + rand.IntN(10000)
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		if err = listener.Close(); err != nil {
			t.Fatal(err)
		}
		return port
	}
	t.Fatal("no available backend test port")
	return 0
}
