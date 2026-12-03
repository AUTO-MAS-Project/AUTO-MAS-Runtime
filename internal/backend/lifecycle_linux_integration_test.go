//go:build linux && integration

package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/sys/unix"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestIntegration_LinuxRuntimeLifecycle(t *testing.T) {
	source := os.Getenv("AUTO_MAS_LINUX_BACKEND_SOURCE")
	archive := os.Getenv("AUTO_MAS_UV_INTEGRATION_ARCHIVE")
	if source == "" || archive == "" {
		t.Fatal("Linux integration gate requires AUTO_MAS_LINUX_BACKEND_SOURCE and AUTO_MAS_UV_INTEGRATION_ARCHIVE")
	}
	t.Setenv("AUTO_MAS_TELEMETRY", "disabled")
	root := t.TempDir()
	app := filepath.Join(root, "app")
	if err := os.Mkdir(app, 0700); err != nil {
		t.Fatal(err)
	}
	layout, err := config.NewLayout(app, root)
	if err != nil {
		t.Fatal(err)
	}
	version := exportLinuxBackend(t, source, layout)
	artifact, err := uv.ArtifactFor("linux", runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := layout.DownloadFile(artifact.Name)
	if err != nil {
		t.Fatal(err)
	}
	copyLinuxIntegrationFile(t, archive, cache, 0600)
	binary := buildPOSIXFixture(t, root, "runtime", "../../cmd/auto-mas-runtime")
	integrationLinuxCommand(t, binary, app, "bootstrap", "--version", version, "--if-needed")
	integrationLinuxCommand(t, binary, app, "dependencies", "check")
	integrationLinuxCommand(t, binary, app, "bootstrap", "--version", version, "--if-needed")
	integrationLinuxSupervise(t, binary, app)
	integrationLinuxCommand(t, binary, app, "dependencies", "rebuild")
	integrationLinuxCommand(t, binary, app, "dependencies", "check")
	integrationLinuxSupervise(t, binary, app)
	verifyLinuxPythonDetach(t, layout)
	integrationLinuxCommand(t, binary, app, "doctor")
}

func exportLinuxBackend(t *testing.T, source string, layout *config.Layout) string {
	t.Helper()
	original, err := git.PlainOpenWithOptions(source, &git.PlainOpenOptions{DetectDotGit: true, EnableDotGitCommonDir: true})
	if err != nil {
		t.Fatal(err)
	}
	head, err := original.Head()
	if err != nil {
		t.Fatal(err)
	}
	commit, err := original.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := git.PlainInit(layout.RepoDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	files, err := commit.Files()
	if err != nil {
		t.Fatal(err)
	}
	err = files.ForEach(func(file *object.File) error {
		if file.Mode != filemode.Regular && file.Mode != filemode.Executable {
			return fmt.Errorf("unsupported integration source mode: %s", file.Name)
		}
		path, err := layout.RepositoryFile(file.Name)
		if err != nil {
			return err
		}
		data, err := file.Contents()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		mode := os.FileMode(0600)
		if file.Mode == filemode.Executable {
			mode = 0700
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			return err
		}
		_, err = tree.Add(file.Name)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Version string `json:"version"`
	}
	data, err := os.ReadFile(layout.RepoVersionFile())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	hash, err := tree.Commit("isolated integration snapshot", &git.CommitOptions{Author: &object.Signature{Name: "integration", Email: "integration@example.invalid", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	target, err := gitrepo.ParseTarget(metadata.Version)
	if err != nil {
		t.Fatal(err)
	}
	branch := plumbing.NewBranchReferenceName(target.Branch())
	for _, ref := range []*plumbing.Reference{plumbing.NewHashReference(branch, hash), plumbing.NewSymbolicReference(plumbing.HEAD, branch)} {
		if err := repo.Storer.SetReference(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Storer.SetShallow([]plumbing.Hash{hash}); err != nil {
		t.Fatal(err)
	}
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{catalog.Sources(mirror.KindGit)[0].BaseURL()}}); err != nil {
		t.Fatal(err)
	}
	t.Logf("backend source commit=%s isolated commit=%s version=%s", head.Hash(), hash, metadata.Version)
	return metadata.Version
}

func copyLinuxIntegrationFile(t *testing.T, from, to string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, mode); err != nil {
		t.Fatal(err)
	}
}

func integrationLinuxCommand(t *testing.T, binary, app string, args ...string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	options := append([]string{"--app-root", app, "--output", "ndjson", "--mirror", "uv=github", "--mirror", "python=github", "--mirror", "package-index=pypi"}, args...)
	cmd := exec.CommandContext(ctx, binary, options...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("runtime %v: %v\n%s\n%s", args, err, data, stderr.String())
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 2<<20)
	results, sequence := 0, float64(0)
	var last map[string]any
	for scanner.Scan() {
		if err := json.Unmarshal(scanner.Bytes(), &last); err != nil {
			t.Fatal(err)
		}
		if last["sequence"] != sequence+1 {
			t.Fatalf("non-monotonic sequence: %+v", last)
		}
		sequence++
		if last["type"] == "result" {
			results++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if results != 1 || last["type"] != "result" || last["success"] != true {
		t.Fatalf("got terminal %+v results=%d, want success", last, results)
	}
	t.Logf("runtime %v passed", args)
	return last
}

func integrationLinuxSupervise(t *testing.T, binary, app string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	port := pickPOSIXBackendPort(t)
	cmd := exec.CommandContext(ctx, binary, "--app-root", app, "--output", "ndjson", "backend", "supervise", "--mode", "managed", "--port", strconv.Itoa(port), "--shutdown-timeout", "15")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 2<<20)
	ready, results := false, 0
	var tail []string
	for scan.Scan() {
		var event map[string]any
		if err := json.Unmarshal(scan.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event["type"] == "log" {
			if len(tail) == 20 {
				tail = tail[1:]
			}
			tail = append(tail, scan.Text())
		}
		if event["type"] == "state" && event["status"] == "running" && !ready {
			ready = true
			if err := stdin.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if event["type"] == "result" {
			results++
			if event["success"] != true {
				t.Fatalf("real backend result=%+v\nrecent backend logs: %q", event, tail)
			}
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil || !ready || results != 1 {
		t.Fatalf("got ready=%v results=%d err=%v stderr=%s", ready, results, err, stderr.String())
	}
	t.Log("real backend ready -> stdin EOF -> shutdown passed")
}

func verifyLinuxPythonDetach(t *testing.T, layout *config.Layout) {
	t.Helper()
	executable, err := layout.UVExecutable(uv.FixedVersion)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := uv.NewRunner(uv.RunnerConfig{Executable: executable, ProjectDir: layout.RepoDir(), PythonInstallDir: layout.PythonDir(), ProjectEnvDir: layout.VenvDir(), CacheDir: layout.UVCacheDir()})
	if err != nil {
		t.Fatal(err)
	}
	script := `import json,os,signal
r,w=os.pipe()
pid=os.fork()
if pid==0:
 os.close(r)
 os.setsid()
 os.close(0);os.close(1);os.close(2)
 os.write(w,b"ready");os.close(w)
 signal.pause()
 os._exit(0)
os.close(w)
assert os.read(r,5)==b"ready"
os.close(r)
print(json.dumps({"pid":pid}))`
	result, err := runner.Run(t.Context(), []string{"run", "--no-project", "--no-python-downloads", "--python", layout.VenvPythonExecutable(), "python", "-I", "-S", "-c", script}, uv.RunOptions{Stage: protocol.StageBackendSpawn, Environment: map[string]string{"UV_OFFLINE": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	var child struct {
		PID uint32 `json:"pid"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &child); err != nil || child.PID == 0 {
		t.Fatalf("got %q %v, want detached child PID", result.Stdout, err)
	}
	fd, err := unix.PidfdOpen(int(child.PID), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			t.Error(err)
		}
		if err := unix.Close(fd); err != nil {
			t.Error(err)
		}
	})
	alive, err := state.NewSystemPIDProbe().Alive(t.Context(), child.PID)
	if err != nil || !alive {
		t.Fatalf("got alive=%v %v, want explicitly detached Python child alive", alive, err)
	}
}
