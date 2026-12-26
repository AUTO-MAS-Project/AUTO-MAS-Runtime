package cli

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
)

func TestEnvironmentEnsure_InterruptedClone(t *testing.T) {
	for _, tc := range []struct {
		name string
		want protocol.Code
	}{
		{"orphan", protocol.CodeOK},
		{"live", protocol.CodeMutationInProgress},
		{"update record", protocol.CodeUpdateStateAmbiguous},
		{"staged directory", protocol.CodeUpdateStateAmbiguous},
		{"previous directory", protocol.CodeUpdateStateAmbiguous},
		{"different commit", protocol.CodeUpdateStateAmbiguous},
		{"verify", protocol.CodeUpdateStateAmbiguous},
		{"different version", protocol.CodeUpdateStateAmbiguous},
		{"swap", protocol.CodeUpdateStateAmbiguous},
		{"no baseline", protocol.CodeUpdateStateAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, root := t.Context(), t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			store, err := state.NewStore(ctx, layout)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			}()
			tx, err := store.NewTransaction(state.TransactionMutation, state.TransactionInput{
				OperationID: "01J00000000000000000000004", Command: "workspace sync",
				PID: ^uint32(0), TargetVersion: "v5.4.0", Stage: protocol.StageWorkspaceClone,
			})
			if err != nil {
				t.Fatal(err)
			}
			var residue string
			version := tx.TargetVersion
			commit := "0123456789abcdef0123456789abcdef01234567"
			switch tc.name {
			case "live":
				tx.PID = uint32(os.Getpid())
			case "different version":
				version = "v5.3.0"
			case "verify":
				tx.Stage = protocol.StageWorkspaceVerify
			case "swap":
				tx.Stage = protocol.StageWorkspaceSwap
			case "different commit":
				commit = strings.Repeat("a", 40)
			case "update record":
				if err := store.WriteTransaction(ctx, state.TransactionUpdate, tx); err != nil {
					t.Fatal(err)
				}
			case "staged directory", "previous directory":
				dir := layout.RepoUpdateDir
				if tc.name == "previous directory" {
					dir = layout.RepoPreviousDir
				}
				residue, err = dir(tx.OperationID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(residue, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			ready, err := store.NewReadyEnvironment(version, commit)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name != "no baseline" {
				if err := store.WriteEnvironment(ctx, ready); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.WriteTransaction(ctx, state.TransactionMutation, tx); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			var calls []string
			code := Execute(ctx, []string{"--app-root", root, "--output", "ndjson", "--offline", "environment", "ensure"},
				IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}, WithCWD(root),
				WithEnvironmentFactory(func(*config.Layout) (environmentService, error) {
					return &m5TestEnvironment{calls: &calls}, nil
				}),
				WithWorkspaceFactory(func(*config.Layout) (workspaceService, error) {
					return &m5TestWorkspace{calls: &calls}, nil
				}),
			)
			events := parseNDJSON(t, stdout.String())
			if len(events) == 0 {
				t.Fatalf("missing result: %s", stderr.String())
			}
			if got := events[len(events)-1].object["code"]; got != string(tc.want) || (code == 0) != (tc.want == protocol.CodeOK) {
				t.Fatalf("want %s, got %d: %s %s", tc.want, code, stdout.String(), stderr.String())
			}
			left, err := store.ReadTransaction(ctx, state.TransactionMutation)
			if tc.want == protocol.CodeOK {
				if !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("mutation after success: %v", err)
				}
			} else if err != nil || left.State() != tx {
				t.Fatalf("lost original mutation: %#v, %v", left, err)
			}
			if tc.name == "update record" {
				if update, err := store.ReadTransaction(ctx, state.TransactionUpdate); err != nil || update.State() != tx {
					t.Fatalf("lost update transaction: %#v, %v", update, err)
				}
			}
			if residue != "" {
				if _, err := os.Stat(residue); err != nil {
					t.Fatalf("lost workspace directory: %v", err)
				}
			}
			if tc.name != "no baseline" {
				if got, err := store.ReadEnvironment(ctx); err != nil || got != ready {
					t.Fatalf("stable environment changed: %#v, %v", got, err)
				}
			}
		})
	}
}
