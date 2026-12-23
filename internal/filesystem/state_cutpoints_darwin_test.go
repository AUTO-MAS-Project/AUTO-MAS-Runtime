package filesystem

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

func TestPOSIXState_WriterKilledAtCutpoints(t *testing.T) {
	if root := os.Getenv("AUTO_MAS_TEST_STATE_CUTPOINT_ROOT"); root != "" {
		runStateCutpointChild(t, root)
		return
	}

	for _, test := range []struct {
		name string
		want string
	}{
		{name: "temp-created", want: "old"},
		{name: "temp-synced", want: "old"},
		{name: "renamed", want: "new"},
		{name: "write-synced", want: "new"},
		{name: "unlinked"},
		{name: "remove-synced"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			files := openStateCutpointFixture(t, root)
			if _, err := files.WriteAtomic(t.Context(), StateMutation, []byte("old")); err != nil {
				t.Fatal(err)
			}
			killStateCutpointChild(t, root, test.name)
			reopened := openStateCutpointFixture(t, root)
			snapshot, err := reopened.Read(t.Context(), StateMutation, 1024)
			if test.want == "" {
				if !errors.Is(err, ErrStateFileNotFound) {
					t.Fatalf("Read() error = %v, want %v", err, ErrStateFileNotFound)
				}
			} else if err != nil || string(snapshot.Bytes()) != test.want {
				t.Fatalf("Read() = %q, %v, want %q", snapshot.Bytes(), err, test.want)
			}
			if result, err := reopened.WriteAtomic(t.Context(), StateMutation, []byte("next")); err != nil || !result.MutationApplied || result.RecoveryRequired {
				t.Fatalf("WriteAtomic() = %+v, %v, want successful replacement", result, err)
			}
		})
	}
}

func openStateCutpointFixture(t *testing.T, root string) *StateFiles {
	t.Helper()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	files, err := NewStateFiles(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := files.Close(); err != nil {
			t.Error(err)
		}
	})
	return files
}

func runStateCutpointChild(t *testing.T, root string) {
	t.Helper()
	files := openStateCutpointFixture(t, root)
	cutpoint := os.Getenv("AUTO_MAS_TEST_STATE_CUTPOINT")
	files.trace = func(event string) {
		if event != cutpoint {
			return
		}
		if _, err := fmt.Fprintln(os.Stdout, event); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if cutpoint == "unlinked" || cutpoint == "remove-synced" {
		snapshot, err := files.Read(t.Context(), StateMutation, 1024)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := files.RemoveTransactionIfUnchanged(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
	} else if _, err := files.WriteAtomic(t.Context(), StateMutation, []byte("new")); err != nil {
		t.Fatal(err)
	}
	t.Fatalf("operation returned before reaching %q", cutpoint)
}

func killStateCutpointChild(t *testing.T, root, cutpoint string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPOSIXState_WriterKilledAtCutpoints$")
	cmd.Env = append(os.Environ(), "AUTO_MAS_TEST_STATE_CUTPOINT_ROOT="+root, "AUTO_MAS_TEST_STATE_CUTPOINT="+cutpoint)
	cmd.Stderr = os.Stderr
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if readErr != nil || line != cutpoint+"\n" {
		t.Fatalf("child confirmation = %q, %v, want %q (wait: %v)", line, readErr, cutpoint, waitErr)
	}
	var exitErr *exec.ExitError
	if killErr != nil || !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != -1 {
		t.Fatalf("child kill = %v, wait = %v, want signaled exit", killErr, waitErr)
	}
}
