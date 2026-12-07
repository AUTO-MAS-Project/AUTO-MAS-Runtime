package filesystem

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestLinuxState_CrashHelper(t *testing.T) {
	root := os.Getenv("AUTO_MAS_STATE_CRASH_ROOT")
	if root == "" {
		return
	}
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	files, err := NewStateFiles(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	phase := StateWritePhase(os.Getenv("AUTO_MAS_STATE_CRASH_PHASE"))
	files.afterCommitPhase = func(got StateWritePhase) {
		if got == phase {
			if _, err := fmt.Fprintln(os.Stdout, "cutpoint"); err != nil {
				t.Fatal(err)
			}
			var input [1]byte
			if _, err := os.Stdin.Read(input[:]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := files.WriteAtomic(t.Context(), StateMutation, []byte(`{"version":2}`)); err != nil {
		t.Fatal(err)
	}
	t.Fatal("child passed requested cutpoint")
}

func TestLinuxState_ProcessCrash(t *testing.T) {
	for _, tc := range []struct {
		phase StateWritePhase
		want  string
	}{
		{phase: StateWritePhaseCreate, want: `{"version":1}`},
		{phase: StateWritePhaseSync, want: `{"version":1}`},
		{phase: StateWritePhaseRename, want: `{"version":2}`},
		{phase: StateWritePhaseFinalize, want: `{"version":2}`},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			files, err := NewStateFiles(t.Context(), layout)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := files.WriteAtomic(t.Context(), StateMutation, []byte(`{"version":1}`)); err != nil {
				t.Fatal(err)
			}
			if err := files.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLinuxState_CrashHelper$")
			command.Env = append(os.Environ(), "AUTO_MAS_STATE_CRASH_ROOT="+root, "AUTO_MAS_STATE_CRASH_PHASE="+string(tc.phase))
			in, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			command.Stderr = &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			t.Cleanup(func() {
				// 失败路径也回收本测试启动的精确子进程，不依赖名称查杀。
				if !waited {
					_ = command.Process.Kill()
					_ = command.Wait()
				}
				_ = in.Close()
			})
			ready, err := bufio.NewReader(out).ReadString('\n')
			if err != nil || ready != "cutpoint\n" {
				t.Fatalf("got %q, %v, stderr %s, want cutpoint", ready, err, stderr.String())
			}
			if err := command.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := command.Wait(); err == nil {
				t.Fatal("got successful child exit, want killed child")
			}
			waited = true
			recovered, err := NewStateFiles(t.Context(), layout)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := recovered.Close(); err != nil {
					t.Error(err)
				}
			})
			snapshot, err := recovered.Read(t.Context(), StateMutation, 1024)
			if err != nil || string(snapshot.Bytes()) != tc.want {
				t.Fatalf("got %q, %v, want %q", snapshot.Bytes(), err, tc.want)
			}
			if _, err := recovered.WriteAtomic(t.Context(), StateMutation, []byte(`{"version":3}`)); err != nil {
				t.Fatalf("gate not released after crash: %v", err)
			}
		})
	}
}
