package cli

import (
	"cmp"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
)

func newCloneTransaction(t *testing.T, pid uint32, stage protocol.Stage) (*config.Layout, *state.Store, state.TransactionState) {
	t.Helper()
	root := t.TempDir()
	layout := t59Layout(t, root, root)
	store, err := state.NewStore(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	tx, err := store.NewTransaction(state.TransactionMutation, state.TransactionInput{
		OperationID: "01J00000000000000000000004", Command: "workspace sync",
		PID: pid, TargetVersion: "v5.4.0", Stage: stage,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteTransaction(t.Context(), state.TransactionMutation, tx); err != nil {
		t.Fatal(err)
	}
	return layout, store, tx
}

func TestEnvironmentEnsure_InterruptedClone(t *testing.T) {
	const blocked = protocol.CodeUpdateStateAmbiguous
	for _, tc := range []struct {
		name               string
		want               protocol.Code
		pid                uint32
		stage              protocol.Stage
		version, commit    string
		update, noBaseline bool
		residue            func(*config.Layout, string) (string, error)
	}{
		{name: "orphan", want: protocol.CodeOK},
		{name: "live", pid: uint32(os.Getpid()), want: protocol.CodeMutationInProgress},
		{name: "update record", update: true, want: blocked},
		{name: "staged directory", residue: (*config.Layout).RepoUpdateDir, want: blocked},
		{name: "previous directory", residue: (*config.Layout).RepoPreviousDir, want: blocked},
		{name: "different commit", commit: strings.Repeat("a", 40), want: blocked},
		{name: "verify", stage: protocol.StageWorkspaceVerify, want: blocked},
		{name: "different version", version: "v5.3.0", want: blocked},
		{name: "swap", stage: protocol.StageWorkspaceSwap, want: blocked},
		{name: "no baseline", noBaseline: true, want: blocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			layout, store, tx := newCloneTransaction(t, cmp.Or(tc.pid, ^uint32(0)), cmp.Or(tc.stage, protocol.StageWorkspaceClone))
			if tc.update {
				if err := store.WriteTransaction(ctx, state.TransactionUpdate, tx); err != nil {
					t.Fatal(err)
				}
			}
			ready, err := store.NewReadyEnvironment(cmp.Or(tc.version, tx.TargetVersion), cmp.Or(tc.commit, "0123456789abcdef0123456789abcdef01234567"))
			if err != nil {
				t.Fatal(err)
			}
			var residue string
			if tc.residue != nil {
				residue, err = tc.residue(layout, tx.OperationID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(residue, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.noBaseline {
				if err := store.WriteEnvironment(ctx, ready); err != nil {
					t.Fatal(err)
				}
			}
			root := layout.AppRoot()
			var calls []string
			stdout, stderr, code := t59Execute(t, root, strings.NewReader(""),
				[]string{"--app-root", root, "--output", "ndjson", "--offline", "environment", "ensure"},
				WithEnvironmentFactory(func(*config.Layout) (environmentService, error) {
					return &m5TestEnvironment{calls: &calls}, nil
				}),
				WithWorkspaceFactory(func(*config.Layout) (workspaceService, error) {
					return &m5TestWorkspace{calls: &calls}, nil
				}),
			)
			events := parseNDJSON(t, stdout)
			if got := events[len(events)-1].object["code"]; got != string(tc.want) || (code == 0) != (tc.want == protocol.CodeOK) {
				t.Fatalf("want %s, got %d: %s %s", tc.want, code, stdout, stderr)
			}
			left, err := store.ReadTransaction(ctx, state.TransactionMutation)
			if tc.want == protocol.CodeOK {
				if !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("mutation after success: %v", err)
				}
			} else if err != nil || left.State() != tx {
				t.Fatalf("lost original mutation: %#v, %v", left, err)
			}
			if tc.update {
				if update, err := store.ReadTransaction(ctx, state.TransactionUpdate); err != nil || update.State() != tx {
					t.Fatalf("lost update transaction: %#v, %v", update, err)
				}
			}
			if residue != "" {
				if _, err := os.Stat(residue); err != nil {
					t.Fatalf("lost workspace directory: %v", err)
				}
			}
			if !tc.noBaseline {
				if got, err := store.ReadEnvironment(ctx); err != nil || got != ready {
					t.Fatalf("stable environment changed: %#v, %v", got, err)
				}
			}
		})
	}
}
