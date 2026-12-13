package filesystem

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

const operationCoordinatorTestRoot = "AUTO_MAS_TEST_OPERATION_COORDINATOR_ROOT"

func TestOperationCoordinatorHolder(t *testing.T) {
	root := os.Getenv(operationCoordinatorTestRoot)
	if root == "" {
		t.Skip("helper process")
	}
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := OpenOperationCoordinator(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	if _, err := fmt.Fprintln(os.Stdout, "held"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}

func TestOperationCoordinatorReleasedAfterProcessExit(t *testing.T) {
	for _, crash := range []bool{false, true} {
		name := "stdin closed"
		if crash {
			name = "process terminated"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOperationCoordinatorHolder$")
			command.Env = append(os.Environ(), operationCoordinatorTestRoot+"="+root)
			in, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if command.ProcessState == nil {
					_ = command.Process.Kill()
					_ = command.Wait()
				}
			})
			if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "held\n" {
				t.Fatalf("helper failed to acquire the lease: %q %v", line, err)
			}

			other, err := OpenOperationCoordinator(ctx, layout)
			if other != nil {
				_ = other.Close()
			}
			if !errors.Is(err, ErrOperationCoordinatorBusy) {
				t.Fatalf("another process must be excluded: %v", err)
			}
			if crash {
				err = command.Process.Kill()
			} else {
				err = in.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Wait(); err != nil && !crash {
				t.Fatal(err)
			}
			lease, err := OpenOperationCoordinator(ctx, layout)
			if err != nil {
				t.Fatal(err)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOperationCoordinatorLease(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := OpenOperationCoordinator(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	if other, err := OpenOperationCoordinator(t.Context(), layout); !errors.Is(err, ErrOperationCoordinatorBusy) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("same root must contend: %v", err)
	}

	differentRoot := t.TempDir()
	different, err := config.NewLayout(differentRoot, differentRoot)
	if err != nil {
		t.Fatal(err)
	}
	independent, err := OpenOperationCoordinator(t.Context(), different)
	if err != nil {
		t.Fatal(err)
	}
	if err := independent.Close(); err != nil {
		t.Fatal(err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(layout.OperationCoordinatorFile()); err != nil || info.Size() != 0 {
		t.Fatalf("operation lock file must remain in place: %v", err)
	}
	next, err := OpenOperationCoordinator(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}
