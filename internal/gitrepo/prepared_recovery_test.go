package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/logging"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
)

type preparedRecoveryLogger struct {
	componentSyncLogger
	warnings []map[string]any
}

func (l *preparedRecoveryLogger) Record(_ context.Context, level logging.Level, _ string, details map[string]any) (logging.WriteResult, error) {
	if level == logging.LevelWarn {
		l.warnings = append(l.warnings, details)
	}
	return logging.WriteResult{}, nil
}

type preparedRecoveryAuditor struct {
	records []filesystem.DeleteAuditRecord
}

func (a *preparedRecoveryAuditor) RecordDeletion(_ context.Context, record filesystem.DeleteAuditRecord) error {
	a.records = append(a.records, record)
	return nil
}

type beforePreparedRecoveryRuntime struct {
	syncRuntime
	before func()
}

func (r beforePreparedRecoveryRuntime) Recover(ctx context.Context, req RecoveryRequest) (RecoveryResult, error) {
	if req.DiscardStaged {
		r.before()
	}
	return r.syncRuntime.Recover(ctx, req)
}

func preparedTreeObjectPath(t *testing.T, path string, resTree bool) string {
	t.Helper()
	repo, err := git.PlainOpen(path)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree := commit.TreeHash.String()
	if resTree {
		root, err := commit.Tree()
		if err != nil {
			t.Fatal(err)
		}
		res, err := root.Tree("res")
		if err != nil {
			t.Fatal(err)
		}
		tree = res.Hash.String()
	}
	return filepath.Join(path, ".git", "objects", tree[:2], tree[2:])
}

func corruptPreparedTree(t *testing.T, path, damage string) {
	t.Helper()
	obj := preparedTreeObjectPath(t, path, damage == "res" || damage == "res-missing")
	if err := os.Chmod(obj, 0o600); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	switch damage {
	case "res-missing":
		if err := os.Remove(obj); err != nil {
			t.Fatal(err)
		}
		return
	case "truncated":
		if err := os.Truncate(obj, 2); err != nil {
			t.Fatal(err)
		}
		return
	case "empty":
	case "zero", "res":
		info, err := os.Stat(obj)
		if err != nil {
			t.Fatal(err)
		}
		payload = make([]byte, info.Size())
	case "invalid":
		payload = []byte("invalid compressed git object")
	default:
		t.Fatalf("unexpected damage: %s", damage)
	}
	if err := os.WriteFile(obj, payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readPreparedRecoveryState(t *testing.T, layout *config.Layout, kind state.TransactionKind) (state.TransactionState, error) {
	t.Helper()
	st, err := state.NewStore(t.Context(), layout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}()
	tx, err := st.ReadTransaction(t.Context(), kind)
	if err != nil {
		return state.TransactionState{}, err
	}
	return tx.State(), nil
}

func TestPreparedUnreadableRequiresSingleCause(t *testing.T) {
	wrapped := fmt.Errorf("read repository version entry: %w", io.ErrUnexpectedEOF)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "single wrapped", err: errors.Join(wrapped), want: true},
		{name: "mixed close failure", err: errors.Join(wrapped, errors.New("close error"))},
		{name: "mixed permission failure", err: errors.Join(wrapped, os.ErrPermission)},
		{name: "mixed cancellation", err: errors.Join(wrapped, context.Canceled)},
		{name: "other EOF", err: io.EOF, want: true},
		{name: "other unreadable", err: errors.New("zlib reading error"), want: true},
		{name: "permission", err: os.ErrPermission},
		{name: "masked HEAD error", err: git.ErrRepositoryNotExists},
		{name: "masked branch error", err: plumbing.ErrReferenceNotFound},
		{name: "identity changed", err: filesystem.ErrIdentityChanged},
		{name: "invalid repository identity", err: errInvalidRepositoryID},
		{name: "invalid version size", err: errVersionFileTooLarge},
		{name: "read cleanup failure", err: errRepositoryReadCleanup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnreadablePrepared(t.Context(), tc.err); got != tc.want {
				t.Fatalf("isUnreadablePrepared(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestService_UnavailablePreparedStageRecovers(t *testing.T) {
	for _, tc := range []struct {
		name, damage                          string
		stage, useCurrent, remoteNew, healthy bool
	}{
		{name: "bootstrap-truncated", damage: "truncated", useCurrent: true},
		{name: "bootstrap-missing", damage: "missing", useCurrent: true},
		{name: "bootstrap-empty", damage: "empty", useCurrent: true},
		{name: "bootstrap-zero", damage: "zero", useCurrent: true},
		{name: "bootstrap-res", damage: "res", useCurrent: true},
		{name: "bootstrap-res-missing", damage: "res-missing", useCurrent: true},
		{name: "bootstrap-invalid", damage: "invalid", useCurrent: true},
		{name: "sync-truncated", damage: "truncated"},
		{name: "sync-zero-remote-new", damage: "zero", remoteNew: true},
		{name: "sync-missing", damage: "missing"},
		{name: "sync-truncated-remote-new", damage: "truncated", remoteNew: true},
		{name: "stage-truncated", damage: "truncated", stage: true},
		{name: "stage-res", damage: "res", stage: true},
		{name: "stage-missing", damage: "missing", stage: true},
		{name: "healthy-stage", healthy: true},
		{name: "healthy-repeat-stage", healthy: true, stage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, layout, req, calls := stagingFixture(t)
			before, err := s.Check(t.Context())
			if err != nil || !before.Healthy {
				t.Fatalf("healthy active before: %+v %v", before, err)
			}
			envBefore, err := os.ReadFile(layout.EnvironmentStateFile())
			if err != nil {
				t.Fatal(err)
			}
			staged, err := s.Stage(t.Context(), req)
			if err != nil || !staged.Staged || *calls != 1 {
				t.Fatalf("stage: %+v %v calls=%d", staged, err, *calls)
			}
			oldID := req.OperationID
			path, err := layout.RepoUpdateDir(oldID)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.healthy && tc.damage != "missing" {
				corruptPreparedTree(t, path, tc.damage)
			}
			if tc.damage == "missing" {
				// 模拟后台暂存目录已丢失，保留原目录作为隔离测试对照。
				if err := os.Rename(path, path+"-isolated-missing"); err != nil {
					t.Fatal(err)
				}
			}
			_, err = s.readPreparedFetch(t.Context(), tx, req.Target)
			t.Logf("prepared inspection = %v", err)
			if tc.damage == "truncated" && (!errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "read repository version entry")) {
				t.Fatalf("fixture did not reproduce issue #56: %v", err)
			}
			if !tc.healthy && tc.damage != "missing" && err == nil {
				t.Fatal("fixture did not corrupt prepared repository")
			}
			if tc.damage == "missing" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fixture did not remove stage: %v", err)
			}
			req.OperationID = componentOperationID(71)
			req.UseCurrent = tc.useCurrent
			log := &preparedRecoveryLogger{componentSyncLogger: componentSyncLogger{path: filepath.Join(layout.RuntimeLogDir(), "workspace-sync.log")}}
			auditor := &preparedRecoveryAuditor{}
			req.LoggerFactory = func(context.Context, string, string) (OperationLogger, error) { return log, nil }
			req.Auditor = auditor
			remoteCalls := 0
			s.resolveRemote = func(context.Context, mirror.Plan, Target) (string, error) {
				remoteCalls++
				if tc.remoteNew {
					return staged.Revision.Commit(), nil
				}
				return before.Commit, nil
			}
			if tc.useCurrent {
				s.buildPlan = func(context.Context, mirror.Policy) (mirror.Plan, error) {
					t.Fatal("bootstrap should not rebuild remote plan for healthy active")
					return mirror.Plan{}, nil
				}
			}
			if tc.stage {
				result, err := s.Stage(t.Context(), req)
				t.Logf("stage result: %+v err=%v calls=%d", result, err, *calls)
				wantCalls := 2
				wantID := req.OperationID
				if tc.healthy {
					wantCalls = 1
					wantID = oldID
				}
				if err != nil || !result.Staged || result.Revision != staged.Revision || *calls != wantCalls {
					t.Fatalf("stage got %+v %v calls=%d want verified stage calls=%d", result, err, *calls, wantCalls)
				}
				pending, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate)
				if err != nil || pending.OperationID != wantID || pending.Stage != protocol.StageWorkspaceVerify || pending.TargetCommit != result.Revision.Commit() {
					t.Fatalf("pending = %+v %v", pending, err)
				}
			} else {
				result, err := s.Sync(t.Context(), req)
				t.Logf("sync result: %+v err=%v calls=%d", result, err, *calls)
				wantChanged := tc.remoteNew || tc.healthy
				wantCalls := 1
				wantRevision := before.Commit
				wantStatus := protocol.StateReadyToStart
				if tc.remoteNew {
					wantCalls = 2
				}
				if wantChanged {
					wantRevision = staged.Revision.Commit()
					wantStatus = protocol.StateEnvironmentBroken
				}
				if err != nil || result.Changed != wantChanged || result.Revision.Commit() != wantRevision || result.Status != wantStatus || *calls != wantCalls {
					t.Fatalf("sync got %+v %v calls=%d want changed=%t revision=%s status=%s calls=%d", result, err, *calls, wantChanged, wantRevision, wantStatus, wantCalls)
				}
				if _, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("update transaction remains: %v", err)
				}
				if _, err := readPreparedRecoveryState(t, layout, state.TransactionMutation); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("mutation transaction remains: %v", err)
				}
			}
			wantRemoteCalls := 0
			if !tc.stage && !tc.healthy && !tc.useCurrent {
				wantRemoteCalls = 1
			}
			if remoteCalls != wantRemoteCalls {
				t.Fatalf("remote checks=%d want %d", remoteCalls, wantRemoteCalls)
			}
			after, err := s.Check(t.Context())
			wantCommit := before.Commit
			if !tc.stage && (tc.remoteNew || tc.healthy) {
				wantCommit = staged.Revision.Commit()
			}
			if err != nil || !after.Healthy || after.Commit != wantCommit {
				t.Fatalf("active = %+v %v want %s", after, err, wantCommit)
			}
			if after.Commit == before.Commit {
				envAfter, err := os.ReadFile(layout.EnvironmentStateFile())
				if err != nil || string(envAfter) != string(envBefore) {
					t.Fatalf("active environment changed: %v", err)
				}
				if data, err := os.ReadFile(filepath.Join(layout.RepoDir(), "marker-old")); err != nil || string(data) != "old" {
					t.Fatalf("active marker = %q %v", data, err)
				}
			}
			if !tc.healthy {
				if len(log.warnings) != 1 {
					t.Fatalf("warnings=%#v want one", log.warnings)
				}
				reason := "prepared_update_missing"
				cause := ""
				if tc.damage != "missing" {
					reason = "prepared_update_unreadable"
					cause = "read repository version entry"
				}
				if log.warnings[0]["reason"] != reason || log.warnings[0]["operationId"] != oldID || !strings.Contains(log.warnings[0]["cause"].(string), cause) {
					t.Fatalf("warning: %#v", log.warnings)
				}
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("old stage remains: %v", err)
				}
				oldDeletes := 0
				for _, record := range auditor.records {
					if record.OperationID == oldID && record.Kind == filesystem.DeleteRepositoryUpdate && record.Removed {
						oldDeletes++
					}
				}
				wantDeletes := 0
				if tc.damage != "missing" {
					wantDeletes = 1
				}
				if oldDeletes != wantDeletes {
					t.Fatalf("old audited deletes=%d want %d records=%+v", oldDeletes, wantDeletes, auditor.records)
				}
			} else if len(log.warnings) != 0 {
				t.Fatalf("healthy prepared update warned: %#v", log.warnings)
			}
		})
	}
}

func TestService_UnavailablePreparedStagePreservesAmbiguousState(t *testing.T) {
	for _, scenario := range []string{"previous-present", "upgrade-previous-present", "corrupt-replaced", "missing-replaced", "active-replaced", "cancellation", "ordinary-sync"} {
		t.Run(scenario, func(t *testing.T) {
			s, layout, req, calls := stagingFixture(t)
			before, err := s.Check(t.Context())
			if err != nil || !before.Healthy {
				t.Fatalf("active: %+v %v", before, err)
			}
			if _, err := s.Stage(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			oldID := req.OperationID
			path, err := layout.RepoUpdateDir(oldID)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "missing-replaced" {
				if err := os.Rename(path, path+"-isolated-missing"); err != nil {
					t.Fatal(err)
				}
			} else {
				corruptPreparedTree(t, path, "truncated")
			}
			if scenario == "previous-present" || scenario == "upgrade-previous-present" {
				previous, err := layout.RepoPreviousDir(oldID)
				if err != nil {
					t.Fatal(err)
				}
				writeRecoveryRepository(t, previous, before.Version, recoverySourceURL(t), "previous")
			}
			if scenario == "ordinary-sync" {
				st, err := state.NewStore(t.Context(), layout)
				if err != nil {
					t.Fatal(err)
				}
				tx.Command = "workspace sync"
				if err := st.WriteTransaction(t.Context(), state.TransactionUpdate, tx); err != nil {
					t.Fatal(err)
				}
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			originalRuntime := s.newRuntime
			recoveryCalls := 0
			s.newRuntime = func(ctx context.Context, l *config.Layout, req SyncRequest, logger OperationLogger) (syncRuntime, error) {
				base, err := originalRuntime(ctx, l, req, logger)
				if err != nil {
					return nil, err
				}
				return beforePreparedRecoveryRuntime{syncRuntime: base, before: func() {
					recoveryCalls++
					switch scenario {
					case "corrupt-replaced":
						if err := os.Rename(path, path+"-isolated-old"); err != nil {
							t.Fatal(err)
						}
						writeRecoveryRepositoryWithExtraCommit(t, path, before.Version, recoverySourceURL(t), "replacement")
					case "missing-replaced":
						if err := os.Rename(path+"-isolated-missing", path); err != nil {
							t.Fatal(err)
						}
					case "active-replaced":
						if err := os.Rename(layout.RepoDir(), layout.RepoDir()+"-isolated-old"); err != nil {
							t.Fatal(err)
						}
						writeRecoveryRepository(t, layout.RepoDir(), before.Version, recoverySourceURL(t), "replacement")
					case "cancellation":
						cancel()
					}
				}}, nil
			}
			req.OperationID = componentOperationID(71)
			req.UseCurrent = true
			if scenario == "upgrade-previous-present" {
				req.Target = componentTarget(t, "v2.0.0")
				req.UseCurrent = false
			}
			log := &preparedRecoveryLogger{componentSyncLogger: componentSyncLogger{path: filepath.Join(layout.RuntimeLogDir(), "workspace-sync.log")}}
			auditor := &preparedRecoveryAuditor{}
			req.LoggerFactory = func(context.Context, string, string) (OperationLogger, error) { return log, nil }
			req.Auditor = auditor
			result, err := s.Sync(ctx, req)
			t.Logf("ambiguous %s: %+v %v recoveries=%d", scenario, result, err, recoveryCalls)
			if scenario == "cancellation" {
				assertGitrepoCode(t, err, protocol.CodeOperationCancelled)
			} else {
				assertGitrepoCode(t, err, protocol.CodeUpdateStateAmbiguous)
			}
			if result.Changed || *calls != 1 || len(log.warnings) != 0 || len(auditor.records) != 0 {
				t.Fatalf("unsafe mutation: result=%+v calls=%d warnings=%#v audits=%+v", result, *calls, log.warnings, auditor.records)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("prepared directory not preserved: %v", err)
			}
			pending, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate)
			if err != nil || pending.OperationID != tx.OperationID || pending.TargetCommit != tx.TargetCommit || pending.Stage != tx.Stage || pending.Command != tx.Command {
				t.Fatalf("transaction changed: %+v %v", pending, err)
			}
			after, err := s.Check(t.Context())
			if err != nil || !after.Healthy || after.Commit != before.Commit {
				t.Fatalf("active revision changed: %+v %v", after, err)
			}
			if scenario == "previous-present" || scenario == "upgrade-previous-present" {
				previous, err := layout.RepoPreviousDir(oldID)
				if err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(filepath.Join(previous, "marker-previous")); err != nil || string(data) != "previous" {
					t.Fatalf("previous changed: %q %v", data, err)
				}
			}
		})
	}
}

func TestService_CorruptStagedUpdateDoesNotBlockVersionUpgrade(t *testing.T) {
	s, layout, req, calls := stagingFixture(t)
	before, err := s.Check(t.Context())
	if err != nil || !before.Healthy {
		t.Fatalf("active before: %+v %v", before, err)
	}
	if _, err := s.Stage(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	oldID := req.OperationID
	path, err := layout.RepoUpdateDir(oldID)
	if err != nil {
		t.Fatal(err)
	}
	corruptPreparedTree(t, path, "truncated")
	req.Target = componentTarget(t, "v2.0.0")
	req.OperationID = componentOperationID(72)
	log := &preparedRecoveryLogger{componentSyncLogger: componentSyncLogger{path: filepath.Join(layout.RuntimeLogDir(), "workspace-sync.log")}}
	auditor := &preparedRecoveryAuditor{}
	req.LoggerFactory = func(context.Context, string, string) (OperationLogger, error) { return log, nil }
	req.Auditor = auditor
	result, err := s.Sync(t.Context(), req)
	t.Logf("version upgrade: %+v err=%v calls=%d", result, err, *calls)
	if err != nil || !result.Changed || result.Revision.Version() != "v2.0.0" || *calls != 2 {
		t.Fatalf("Sync = %+v, %v, fetches=%d, want new version", result, err, *calls)
	}
	after, err := s.Check(t.Context())
	if err != nil || !after.Healthy || after.Version != "v2.0.0" || after.Commit == before.Commit {
		t.Fatalf("active after: %+v %v", after, err)
	}
	if len(log.warnings) != 1 || log.warnings[0]["operationId"] != oldID || log.warnings[0]["reason"] != "prepared_update_unreadable" {
		t.Fatalf("warnings: %#v", log.warnings)
	}
	oldDeletes := 0
	for _, record := range auditor.records {
		if record.OperationID == oldID && record.Kind == filesystem.DeleteRepositoryUpdate && record.Removed {
			oldDeletes++
		}
	}
	if oldDeletes != 1 {
		t.Fatalf("old audited deletes=%d want 1", oldDeletes)
	}
	assertNoComponentTemporaryDirectories(t, layout)
}
