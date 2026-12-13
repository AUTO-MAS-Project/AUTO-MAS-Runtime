package gitrepo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

const testGitCommit = "0123456789abcdef0123456789abcdef01234567"

var (
	errTestResolve = errors.New("test resolve failure")
	errTestClone   = errors.New("test clone failure")
)

func TestCloneStorage_DoesNotExposePackfileWriter(t *testing.T) {
	called := false
	store := cloneStorage{init: func() error {
		called = true
		return nil
	}}
	if err := store.Init(); err != nil || !called {
		t.Fatalf("cloneStorage.Init() = %v, called = %t, want forwarded init", err, called)
	}
	if _, ok := any(store).(storer.PackfileWriter); ok {
		t.Fatal("cloneStorage exposes PackfileWriter; truncated packs could leak tmp_pack handles")
	}
	if _, ok := any(&store).(storer.PackfileWriter); ok {
		t.Fatal("*cloneStorage exposes PackfileWriter; truncated packs could leak tmp_pack handles")
	}
}

func TestPinnedReleaseReferenceUsesTagWhenBranchHasMoved(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0-beta.4")
	tag := plumbing.NewTagReferenceName(target.Version())
	branch := plumbing.NewBranchReferenceName(target.Branch())
	commit := strings.Repeat("a", 40)
	request := FetchRequest{Target: target, releaseCommit: commit}
	moved := plumbing.NewHashReference(branch, plumbing.NewHash(strings.Repeat("b", 40)))
	tagObject := plumbing.NewHashReference(tag, plumbing.NewHash(strings.Repeat("c", 40)))
	peeled := plumbing.NewHashReference(plumbing.ReferenceName(tag.String()+"^{}"), plumbing.NewHash(commit))
	if ref, exact := pinnedReleaseReference([]*plumbing.Reference{moved, tagObject, peeled}, request); ref != tag || exact {
		t.Fatalf("annotated release: got %s exact=%t", ref, exact)
	}
	if ref, exact := pinnedReleaseReference([]*plumbing.Reference{moved, tagObject}, request); ref != branch || !exact {
		t.Fatalf("unadvertised release: got %s exact=%t", ref, exact)
	}
}

func TestFetcher_CloneSingleBranchDepthOneWithoutTags(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0-beta.4")
	plan := mustGitPlan(t, "cnb")
	layout := mustGitLayout(t)
	caBundle := []byte("test-ca-bundle")
	progress := &progressRecorder{}
	ticker := newFakeTicker()

	client := &fakeGitClient{
		list: func(ctx context.Context, sourceURL string, gotCA []byte) ([]*plumbing.Reference, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("list transport has no deadline")
			}
			if sourceURL != "https://cnb.cool/AUTO-MAS-Project/AUTO-MAS.git" {
				t.Fatalf("ListReferences() URL = %q, want cnb source", sourceURL)
			}
			if string(gotCA) != string(caBundle) {
				t.Fatalf("ListReferences() CA = %q, want %q", gotCA, caBundle)
			}
			return targetBranchReferences(target), nil
		},
		clone: func(ctx context.Context, path string, options git.CloneOptions) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("clone transport has no deadline")
			}
			wantPath, err := layout.RepoUpdateDir("OPERATION-1")
			if err != nil {
				t.Fatalf("RepoUpdateDir() error = %v", err)
			}
			if path != wantPath {
				t.Fatalf("Clone() path = %q, want %q", path, wantPath)
			}
			if options.URL != "https://cnb.cool/AUTO-MAS-Project/AUTO-MAS.git" {
				t.Fatalf("CloneOptions.URL = %q, want cnb source", options.URL)
			}
			if got, want := options.ReferenceName, plumbing.NewBranchReferenceName(target.Branch()); got != want {
				t.Fatalf("ReferenceName = %q, want %q", got, want)
			}
			if !options.SingleBranch || options.Depth != 1 || options.Tags != git.NoTags {
				t.Fatalf("clone shape = single:%t depth:%d tags:%d, want true/1/NoTags", options.SingleBranch, options.Depth, options.Tags)
			}
			if !options.NoCheckout {
				t.Fatal("CloneOptions.NoCheckout = false, want true")
			}
			if options.RemoteName != "origin" || options.RecurseSubmodules != git.NoRecurseSubmodules {
				t.Fatalf("clone remote/submodules = %q/%d, want origin/disabled", options.RemoteName, options.RecurseSubmodules)
			}
			if options.InsecureSkipTLS {
				t.Fatal("InsecureSkipTLS = true, want false")
			}
			if string(options.CABundle) != string(caBundle) {
				t.Fatalf("CloneOptions.CABundle = %q, want %q", options.CABundle, caBundle)
			}
			if options.Progress == nil {
				t.Fatal("CloneOptions.Progress = nil, want controlled writer")
			}
			if _, err := options.Progress.Write([]byte("remote: secret natural-language progress\n")); err != nil {
				t.Fatalf("Progress.Write() error = %v", err)
			}
			// 脉冲来自时间心跳而非 sideband 写入：推进一个间隔以得到一条 running。
			ticker.advance(cloneHeartbeatInterval)
			return nil
		},
	}
	verifier := &fakeCloneVerifier{
		verify: func(_ context.Context, request VerificationRequest) (Revision, error) {
			if request.Target != target || request.Source.Key() != "cnb" {
				t.Fatalf("Verify() target/source = %#v/%q, want target/cnb", request.Target, request.Source.Key())
			}
			if len(request.AllowedSources) != 2 {
				t.Fatalf("Verify() allowed sources = %d, want 2", len(request.AllowedSources))
			}
			return newRevision(request.Target, testGitCommit, request.Source)
		},
	}
	remover := &fakeTreeRemover{
		remove: func(context.Context, filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			t.Fatal("RemoveTree() called on successful fetch")
			return filesystem.DeleteResult{}, nil
		},
	}
	fetcher := mustTestFetcher(t, fetcherDependencies{
		layout:       layout,
		rotator:      mustTestRotator(t),
		git:          client,
		remover:      remover,
		verifier:     verifier,
		emitProgress: progress.EmitProgress,
		caBundle:     caBundle,
		newTicker:    ticker.factory,
	})

	var stages []protocol.Stage
	result, err := fetcher.Fetch(t.Context(), FetchRequest{
		Plan:        plan,
		Target:      target,
		OperationID: "OPERATION-1",
		StageReporter: func(stage protocol.Stage) {
			stages = append(stages, stage)
		},
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if result.Revision.Commit() != testGitCommit || result.Revision.SourceKey() != "cnb" {
		t.Fatalf("Fetch() result = %#v, want commit/cnb", result)
	}
	wantPath, err := layout.RepoUpdateDir("OPERATION-1")
	if err != nil {
		t.Fatalf("RepoUpdateDir() error = %v", err)
	}
	if result.RepositoryPath != wantPath {
		t.Fatalf("RepositoryPath = %q, want %q", result.RepositoryPath, wantPath)
	}
	if !containsStageSequence(stages, protocol.StageWorkspaceClone, protocol.StageWorkspaceVerify) {
		t.Fatalf("reported stages = %v, want clone/verify", stages)
	}
	events := progress.Events()
	if len(events) < 3 {
		t.Fatalf("progress event count = %d, want at least start/pulse/success", len(events))
	}
	if got := events[len(events)-1].Status; got != protocol.ProgressSucceeded {
		t.Fatalf("last progress status = %q, want succeeded", got)
	}
	for _, event := range events {
		if strings.Contains(event.Message, "secret") || strings.Contains(event.Message, "remote:") {
			t.Fatalf("progress message exposes Git text: %q", event.Message)
		}
	}
}

func TestFetcher_PreCancelledPathInspectionReturnsCancelled(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	layout := mustGitLayout(t)
	update, err := layout.RepoUpdateDir("OPERATION-PRE-CANCEL")
	if err != nil {
		t.Fatalf("RepoUpdateDir() error = %v", err)
	}
	if err := os.MkdirAll(update, 0o700); err != nil {
		t.Fatalf("MkdirAll(update) error = %v", err)
	}
	clientCalled := false
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			clientCalled = true
			return nil, nil
		},
		clone: func(context.Context, string, git.CloneOptions) error {
			clientCalled = true
			return nil
		},
	}
	dependencies := successfulFetcherDependencies(t, client)
	dependencies.layout = layout
	fetcher := mustTestFetcher(t, dependencies)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = fetcher.Fetch(ctx, FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-PRE-CANCEL",
	})
	assertGitrepoCode(t, err, protocol.CodeOperationCancelled)
	if clientCalled {
		t.Fatal("Git client called for pre-cancelled fetch")
	}
}

func TestFetcher_RotatesWhenPreferredSourceLacksBranch(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	plan := mustGitPlan(t, "cnb")
	var listed []string
	var cloned []string
	client := &fakeGitClient{
		list: func(_ context.Context, sourceURL string, _ []byte) ([]*plumbing.Reference, error) {
			listed = append(listed, sourceURL)
			if strings.Contains(sourceURL, "cnb.cool") {
				return []*plumbing.Reference{
					plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), plumbing.NewHash(testGitCommit)),
				}, nil
			}
			return targetBranchReferences(target), nil
		},
		clone: func(_ context.Context, _ string, options git.CloneOptions) error {
			cloned = append(cloned, options.URL)
			return nil
		},
	}
	fetcher := mustTestFetcher(t, successfulFetcherDependencies(t, client))

	result, err := fetcher.Fetch(t.Context(), FetchRequest{Plan: plan, Target: target, OperationID: "OPERATION-2"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if result.Revision.SourceKey() != "github" {
		t.Fatalf("SourceKey = %q, want github", result.Revision.SourceKey())
	}
	if len(listed) != 2 || !strings.Contains(listed[0], "cnb.cool") || !strings.Contains(listed[1], "github.com") {
		t.Fatalf("listed sources = %#v, want cnb then github", listed)
	}
	if len(cloned) != 1 || !strings.Contains(cloned[0], "github.com") {
		t.Fatalf("cloned sources = %#v, want only github", cloned)
	}
}

func TestFetcher_MapsResolveCloneAndBranchFailures(t *testing.T) {
	tests := []struct {
		name     string
		list     func(Target, string) ([]*plumbing.Reference, error)
		cloneErr error
		wantCode protocol.Code
	}{
		{
			name: "resolve",
			list: func(_ Target, _ string) ([]*plumbing.Reference, error) {
				return nil, errTestResolve
			},
			wantCode: protocol.CodeGitRemoteResolveFailed,
		},
		{
			name: "branch missing",
			list: func(_ Target, _ string) ([]*plumbing.Reference, error) {
				return nil, nil
			},
			wantCode: protocol.CodeGitBranchNotFound,
		},
		{
			name: "clone",
			list: func(target Target, _ string) ([]*plumbing.Reference, error) {
				return targetBranchReferences(target), nil
			},
			cloneErr: errTestClone,
			wantCode: protocol.CodeGitCloneFailed,
		},
		{
			name: "resolve outranks branch missing",
			list: func(_ Target, sourceURL string) ([]*plumbing.Reference, error) {
				if strings.Contains(sourceURL, "cnb.cool") {
					return nil, nil
				}
				return nil, errTestResolve
			},
			wantCode: protocol.CodeGitRemoteResolveFailed,
		},
		{
			name: "clone outranks resolve",
			list: func(target Target, sourceURL string) ([]*plumbing.Reference, error) {
				if strings.Contains(sourceURL, "cnb.cool") {
					return nil, errTestResolve
				}
				return targetBranchReferences(target), nil
			},
			cloneErr: errTestClone,
			wantCode: protocol.CodeGitCloneFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := mustParseTarget(t, "v5.4.0")
			client := &fakeGitClient{
				list: func(_ context.Context, sourceURL string, _ []byte) ([]*plumbing.Reference, error) {
					return tt.list(target, sourceURL)
				},
				clone: func(context.Context, string, git.CloneOptions) error {
					return tt.cloneErr
				},
			}
			fetcher := mustTestFetcher(t, successfulFetcherDependencies(t, client))
			_, err := fetcher.Fetch(t.Context(), FetchRequest{
				Plan:        mustGitPlan(t, "cnb"),
				Target:      target,
				OperationID: "OPERATION-3",
			})
			assertGitrepoCode(t, err, tt.wantCode)
		})
	}
}

func TestFetcher_CancelCleansTemporaryRepository(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	plan := mustGitPlan(t, "cnb")
	layout := mustGitLayout(t)
	cloneEntered := make(chan struct{})
	client := &fakeGitClient{
		list: func(_ context.Context, _ string, _ []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(ctx context.Context, _ string, _ git.CloneOptions) error {
			close(cloneEntered)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	type cleanupObservation struct {
		request filesystem.DeleteRequest
		ctxErr  error
	}
	cleanupCalled := make(chan cleanupObservation, 1)
	remover := &fakeTreeRemover{
		remove: func(ctx context.Context, request filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			cleanupCalled <- cleanupObservation{request: request, ctxErr: ctx.Err()}
			return filesystem.DeleteResult{Removed: true, AuditCompleted: true}, nil
		},
	}
	deps := successfulFetcherDependencies(t, client)
	deps.layout = layout
	deps.remover = remover
	fetcher := mustTestFetcher(t, deps)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	type fetchOutcome struct {
		result FetchResult
		err    error
	}
	done := make(chan fetchOutcome, 1)
	var stages []protocol.Stage
	go func() {
		result, err := fetcher.Fetch(ctx, FetchRequest{
			Plan:        plan,
			Target:      target,
			OperationID: "OPERATION-CANCEL",
			StageReporter: func(stage protocol.Stage) {
				stages = append(stages, stage)
			},
		})
		done <- fetchOutcome{result: result, err: err}
	}()

	<-cloneEntered
	cancel()
	outcome := <-done
	if outcome.result != (FetchResult{}) {
		t.Fatalf("Fetch() result = %#v, want zero on cancellation", outcome.result)
	}
	assertGitrepoCode(t, outcome.err, protocol.CodeOperationCancelled)
	observation := <-cleanupCalled
	if observation.ctxErr != nil {
		t.Fatalf("cleanup context error = %v, want independent live context", observation.ctxErr)
	}
	request := observation.request
	wantPath, err := layout.RepoUpdateDir("OPERATION-CANCEL")
	if err != nil {
		t.Fatalf("RepoUpdateDir() error = %v", err)
	}
	if request.Kind != filesystem.DeleteRepositoryUpdate || request.Target != wantPath || request.OperationID != "OPERATION-CANCEL" {
		t.Fatalf("cleanup request = %#v, want exact repository update", request)
	}
	if len(stages) == 0 || stages[len(stages)-1] != protocol.StageWorkspaceCleanup {
		t.Fatalf("reported stages = %v, want cleanup last", stages)
	}
}

func TestFetcher_CleanupDeadlineRemainsCleanupFailure(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(context.Context, string, git.CloneOptions) error {
			return errTestClone
		},
	}
	deps := successfulFetcherDependencies(t, client)
	cleanupDeadline := time.Now().Add(-time.Second)
	deps.cleanupContext = func(context.Context) (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), cleanupDeadline)
	}
	deps.remover = &fakeTreeRemover{
		remove: func(ctx context.Context, _ filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("cleanup context error = %v, want deadline exceeded", ctx.Err())
			}
			return filesystem.DeleteResult{}, ctx.Err()
		},
	}
	fetcher := mustTestFetcher(t, deps)

	_, err := fetcher.Fetch(t.Context(), FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-CLEANUP-DEADLINE",
	})
	assertGitrepoCode(t, err, protocol.CodeGitRepoCleanupFailed)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Fetch() error = %v, want retained cleanup deadline", err)
	}
}

func TestFetcher_OperationCancellationOutranksCleanupDeadline(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	cloneEntered := make(chan struct{})
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(ctx context.Context, _ string, _ git.CloneOptions) error {
			close(cloneEntered)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	deps := successfulFetcherDependencies(t, client)
	cleanupDeadline := time.Now().Add(-time.Second)
	deps.cleanupContext = func(context.Context) (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), cleanupDeadline)
	}
	deps.remover = &fakeTreeRemover{
		remove: func(ctx context.Context, _ filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("cleanup context error = %v, want deadline exceeded", ctx.Err())
			}
			return filesystem.DeleteResult{}, ctx.Err()
		},
	}
	fetcher := mustTestFetcher(t, deps)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := fetcher.Fetch(ctx, FetchRequest{
			Plan:        mustGitPlan(t, "cnb"),
			Target:      target,
			OperationID: "OPERATION-CANCEL-CLEANUP-DEADLINE",
		})
		done <- err
	}()
	<-cloneEntered
	cancel()
	err := <-done
	assertGitrepoCode(t, err, protocol.CodeOperationCancelled)
}

// TestFetcher_PrepareCancellationCleansCreatedRepository 证明目录租约已创建后
// 取消仍必须使用独立收口 context 删除本次临时目录，而不是只关闭租约留下现场。
func TestFetcher_PrepareCancellationCleansCreatedRepository(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	layout := mustGitLayout(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var cleanupRequest filesystem.DeleteRequest
	cleanupCalled := make(chan struct{}, 1)
	var expected *filesystem.DirectoryIdentity
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(context.Context, string, git.CloneOptions) error {
			t.Fatal("Clone() called after prepare cancellation")
			return nil
		},
	}
	deps := successfulFetcherDependencies(t, client)
	deps.layout = layout
	deps.prepareDir = func(_ context.Context, _ *config.Layout, path string) (directoryLease, error) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		inspection, err := filesystem.InspectManagedDirectory(t.Context(), layout, path)
		if err != nil || !inspection.Exists || inspection.Identity == nil {
			return nil, errors.Join(err, errDirectoryIdentityMissing)
		}
		expected = inspection.Identity
		lease := &identityTestLease{identity: inspection.Identity}
		cancel()
		return lease, nil
	}
	deps.remover = &fakeTreeRemover{
		remove: func(_ context.Context, request filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			cleanupRequest = request
			cleanupCalled <- struct{}{}
			return filesystem.DeleteResult{Removed: true, AuditCompleted: true}, nil
		},
	}
	fetcher := mustTestFetcher(t, deps)

	_, err := fetcher.Fetch(ctx, FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-PREPARE-CANCEL",
	})
	assertGitrepoCode(t, err, protocol.CodeOperationCancelled)
	select {
	case <-cleanupCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveTree() was not called after prepare cancellation")
	}
	if cleanupRequest.ExpectedIdentity == nil || expected == nil ||
		!reflect.DeepEqual(cleanupRequest.ExpectedIdentity, expected) {
		t.Fatalf("cleanup ExpectedIdentity = %#v, want %#v", cleanupRequest.ExpectedIdentity, expected)
	}
}

func TestFetcher_ExistingTemporaryRepositoryIsPreserved(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	layout := mustGitLayout(t)
	updatePath, err := layout.RepoUpdateDir("OPERATION-EXISTING")
	if err != nil {
		t.Fatalf("RepoUpdateDir() error = %v", err)
	}
	if err := os.MkdirAll(updatePath, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	marker := filepath.Join(updatePath, "owner-marker")
	if err := os.WriteFile(marker, []byte("foreign"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	clientCalled := false
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			clientCalled = true
			return targetBranchReferences(target), nil
		},
		clone: func(context.Context, string, git.CloneOptions) error {
			clientCalled = true
			return git.ErrRepositoryAlreadyExists
		},
	}
	deps := successfulFetcherDependencies(t, client)
	deps.layout = layout
	deps.remover = &fakeTreeRemover{
		remove: func(context.Context, filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			t.Fatal("RemoveTree() called for pre-existing update directory")
			return filesystem.DeleteResult{}, nil
		},
	}
	fetcher := mustTestFetcher(t, deps)

	_, err = fetcher.Fetch(t.Context(), FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-EXISTING",
	})
	assertGitrepoCode(t, err, protocol.CodeUpdateStateAmbiguous)
	if clientCalled {
		t.Fatal("Git client called despite pre-existing update directory")
	}
	if got, readErr := os.ReadFile(marker); readErr != nil || string(got) != "foreign" {
		t.Fatalf("marker after Fetch() = %q, %v; want preserved", got, readErr)
	}
}

func TestFetcher_FailureCleanupCarriesDirectoryIdentity(t *testing.T) {
	tests := []struct {
		name       string
		cloneErr   error
		emitErr    error
		wantCode   protocol.Code
		wantVerify bool
	}{
		{
			name:     "clone failure",
			cloneErr: errTestClone,
			wantCode: protocol.CodeGitCloneFailed,
		},
		{
			name:       "success progress failure after lease close",
			emitErr:    errors.New("progress output failed"),
			wantCode:   protocol.CodeOutputWriteFailed,
			wantVerify: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target := mustParseTarget(t, "v5.4.0")
			layout := mustGitLayout(t)
			var cleanupRequest filesystem.DeleteRequest
			var expected *filesystem.DirectoryIdentity
			client := &fakeGitClient{
				list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
					return targetBranchReferences(target), nil
				},
				clone: func(_ context.Context, path string, _ git.CloneOptions) error {
					if test.cloneErr == nil {
						return nil
					}
					return test.cloneErr
				},
			}
			deps := successfulFetcherDependencies(t, client)
			deps.layout = layout
			deps.prepareDir = func(_ context.Context, _ *config.Layout, path string) (directoryLease, error) {
				if err := os.MkdirAll(path, 0o700); err != nil {
					return nil, err
				}
				inspection, err := filesystem.InspectManagedDirectory(t.Context(), layout, path)
				if err != nil || !inspection.Exists || inspection.Identity == nil {
					return nil, errors.Join(err, errDirectoryIdentityMissing)
				}
				expected = inspection.Identity
				return &identityTestLease{identity: inspection.Identity}, nil
			}
			deps.remover = &fakeTreeRemover{
				remove: func(_ context.Context, request filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
					cleanupRequest = request
					return filesystem.DeleteResult{Removed: true, AuditCompleted: true}, nil
				},
			}
			if test.emitErr != nil {
				deps.emitProgress = func(event protocol.ProgressEvent) error {
					if event.Status == protocol.ProgressSucceeded {
						return test.emitErr
					}
					return nil
				}
			}
			if test.wantVerify {
				deps.verifier = &fakeCloneVerifier{
					verify: func(_ context.Context, request VerificationRequest) (Revision, error) {
						return newRevision(request.Target, testGitCommit, request.Source)
					},
				}
			}
			fetcher := mustTestFetcher(t, deps)
			_, err := fetcher.Fetch(t.Context(), FetchRequest{
				Plan:        mustGitPlan(t, "cnb"),
				Target:      target,
				OperationID: "OPERATION-CLEANUP-IDENTITY",
			})
			assertGitrepoCode(t, err, test.wantCode)
			if cleanupRequest.ExpectedIdentity == nil {
				t.Fatal("cleanup ExpectedIdentity = nil, want lease token")
			}
			if expected == nil || !reflect.DeepEqual(cleanupRequest.ExpectedIdentity, expected) {
				t.Fatalf("cleanup ExpectedIdentity = %#v, want %#v", cleanupRequest.ExpectedIdentity, expected)
			}
		})
	}
}

func TestFetcher_DirectoryLeaseCloseRetriesUntilSuccess(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	layout := mustGitLayout(t)
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(context.Context, string, git.CloneOptions) error {
			return nil
		},
	}
	closeFailure := errors.New("transient lease close failure")
	lease := &scriptedDirectoryLease{closeErrors: []error{closeFailure, nil}}
	deps := successfulFetcherDependencies(t, client)
	deps.layout = layout
	deps.prepareDir = func(_ context.Context, _ *config.Layout, path string) (directoryLease, error) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		inspection, err := filesystem.InspectManagedDirectory(t.Context(), layout, path)
		if err != nil || inspection.Identity == nil {
			return nil, errors.Join(err, errDirectoryIdentityMissing)
		}
		lease.identity = inspection.Identity
		return lease, nil
	}
	deps.remover = &fakeTreeRemover{
		remove: func(context.Context, filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			t.Fatal("RemoveTree() called after lease close retry succeeded")
			return filesystem.DeleteResult{}, nil
		},
	}
	fetcher := mustTestFetcher(t, deps)

	result, err := fetcher.Fetch(t.Context(), FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-CLOSE-RETRY",
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if result.DirectoryIdentity == nil {
		t.Fatal("Fetch() DirectoryIdentity = nil, want verified lease identity")
	}
	if lease.closeCalls != 2 {
		t.Fatalf("lease Close() calls = %d, want 2", lease.closeCalls)
	}
}

func TestFetcher_DirectoryLeaseCloseExhaustionPreservesTemporaryRepository(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	layout := mustGitLayout(t)
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(context.Context, string, git.CloneOptions) error {
			return nil
		},
	}
	closeFailure := errors.New("persistent lease close failure")
	lease := &scriptedDirectoryLease{closeErrors: []error{
		closeFailure,
		closeFailure,
		closeFailure,
	}}
	deps := successfulFetcherDependencies(t, client)
	deps.layout = layout
	var updatePath string
	deps.prepareDir = func(_ context.Context, _ *config.Layout, path string) (directoryLease, error) {
		updatePath = path
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		inspection, err := filesystem.InspectManagedDirectory(t.Context(), layout, path)
		if err != nil || inspection.Identity == nil {
			return nil, errors.Join(err, errDirectoryIdentityMissing)
		}
		lease.identity = inspection.Identity
		return lease, nil
	}
	deps.remover = &fakeTreeRemover{
		remove: func(context.Context, filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
			t.Fatal("RemoveTree() called while lease close remained unresolved")
			return filesystem.DeleteResult{}, nil
		},
	}
	fetcher := mustTestFetcher(t, deps)

	_, err := fetcher.Fetch(t.Context(), FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-CLOSE-EXHAUSTED",
	})
	assertGitrepoCode(t, err, protocol.CodeGitRepoCleanupFailed)
	if lease.closeCalls != directoryCloseAttempts {
		t.Fatalf("lease Close() calls = %d, want %d", lease.closeCalls, directoryCloseAttempts)
	}
	if _, statErr := os.Lstat(updatePath); statErr != nil {
		t.Fatalf("temporary repository after close exhaustion = %v, want preserved", statErr)
	}
}

const heartbeatSecretSideband = "remote: https://user:token@example.test/repo.git fatal: 99%\n"

func TestCloneHeartbeat_WritesDoNotProducePulses(t *testing.T) {
	recorder := &progressRecorder{}
	ticker := newFakeTicker()
	heartbeat := newCloneHeartbeat(recorder.EmitProgress, ticker.factory, cloneHeartbeatInterval, func() {})
	heartbeat.start()

	// 同一瞬间连续写入：假时钟不推进，sideband 的写入次数不得转成脉冲。
	for range 74 {
		written, err := heartbeat.Write([]byte(heartbeatSecretSideband))
		if err != nil {
			t.Fatalf("Write() error = %v", err)
		}
		if written != len(heartbeatSecretSideband) {
			t.Fatalf("Write() = %d, want %d", written, len(heartbeatSecretSideband))
		}
	}
	heartbeat.stop()

	if pulses := countPulses(recorder.Events()); pulses > 1 {
		t.Fatalf("pulses after 74 writes at the same instant = %d, want at most 1", pulses)
	}
	if err := heartbeat.Err(); err != nil {
		t.Fatalf("Err() = %v, want nil", err)
	}
}

func TestCloneHeartbeat_PulsesWhileSidebandSilent(t *testing.T) {
	recorder := &progressRecorder{}
	ticker := newFakeTicker()
	heartbeat := newCloneHeartbeat(recorder.EmitProgress, ticker.factory, cloneHeartbeatInterval, func() {})
	heartbeat.start()

	// 无任何 sideband 写入，只推进时间：传输 packfile 的静默期也必须有心跳。
	ticker.advance(5 * time.Second)
	heartbeat.stop()

	if pulses := countPulses(recorder.Events()); pulses < 4 {
		t.Fatalf("pulses after 5s of silence = %d, want at least 4", pulses)
	}
	if !ticker.stopped() {
		t.Fatal("ticker still running after stop(), want stopped")
	}
}

func TestCloneHeartbeat_DoesNotExposeOrParseGitText(t *testing.T) {
	recorder := &progressRecorder{}
	ticker := newFakeTicker()
	heartbeat := newCloneHeartbeat(recorder.EmitProgress, ticker.factory, cloneHeartbeatInterval, func() {})
	heartbeat.start()

	for range 3 {
		if _, err := heartbeat.Write([]byte(heartbeatSecretSideband)); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
		ticker.advance(cloneHeartbeatInterval)
	}
	heartbeat.stop()

	events := recorder.Events()
	if len(events) == 0 {
		t.Fatal("no heartbeat events recorded, want at least one")
	}
	for _, event := range events {
		assertHeartbeatPulse(t, event)
	}
}

func TestCloneHeartbeat_OutputFailureStopsPulsing(t *testing.T) {
	errOutput := errors.New("progress output failed")
	recorder := &progressRecorder{}
	var emitCalls int
	var emitMu sync.Mutex
	emit := func(event protocol.ProgressEvent) error {
		emitMu.Lock()
		defer emitMu.Unlock()
		emitCalls++
		if emitCalls == 1 {
			return errOutput
		}
		return recorder.EmitProgress(event)
	}
	aborted := make(chan struct{})
	var abortOnce sync.Once
	ticker := newFakeTicker()
	heartbeat := newCloneHeartbeat(emit, ticker.factory, cloneHeartbeatInterval, func() {
		abortOnce.Do(func() { close(aborted) })
	})
	heartbeat.start()

	ticker.advance(3 * time.Second)
	heartbeat.stop()

	if err := heartbeat.Err(); !errors.Is(err, errOutput) {
		t.Fatalf("Err() = %v, want %v", err, errOutput)
	}
	select {
	case <-aborted:
	default:
		t.Fatal("abort callback not invoked after output failure")
	}
	emitMu.Lock()
	calls := emitCalls
	emitMu.Unlock()
	if calls != 1 {
		t.Fatalf("emit calls after failure = %d, want 1 (no further pulses)", calls)
	}
	if !ticker.stopped() {
		t.Fatal("ticker still running after output failure, want stopped")
	}
}

func TestFetcher_HeartbeatStopsBeforeTerminalEvent(t *testing.T) {
	tests := []struct {
		name         string
		cloneErr     error
		wantCode     protocol.Code
		wantTerminal protocol.ProgressStatus
	}{
		{
			name:         "success",
			wantTerminal: protocol.ProgressSucceeded,
		},
		{
			name:         "clone failure",
			cloneErr:     errTestClone,
			wantCode:     protocol.CodeGitCloneFailed,
			wantTerminal: protocol.ProgressFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := mustParseTarget(t, "v5.4.0")
			ticker := newFakeTicker()
			client := &fakeGitClient{
				list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
					return targetBranchReferences(target), nil
				},
				clone: func(_ context.Context, _ string, options git.CloneOptions) error {
					if _, err := options.Progress.Write([]byte(heartbeatSecretSideband)); err != nil {
						return err
					}
					ticker.advance(3 * time.Second)
					return tt.cloneErr
				},
			}
			recorder := &progressRecorder{}
			deps := successfulFetcherDependencies(t, client)
			deps.emitProgress = recorder.EmitProgress
			deps.newTicker = ticker.factory
			fetcher := mustTestFetcher(t, deps)

			_, err := fetcher.Fetch(t.Context(), FetchRequest{
				Plan:        mustGitPlan(t, "cnb"),
				Target:      target,
				OperationID: "OPERATION-HEARTBEAT",
			})
			if tt.wantCode != "" {
				assertGitrepoCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatalf("Fetch() error = %v, want nil", err)
			}
			if !ticker.stopped() {
				t.Fatal("ticker still running after Fetch() returned, want stopped")
			}

			events := recorder.Events()
			if len(events) == 0 {
				t.Fatal("no progress events recorded")
			}
			last := events[len(events)-1]
			if last.Status != tt.wantTerminal {
				t.Fatalf("last event = %#v, want status %q", last, tt.wantTerminal)
			}
			// 顺序断言：每个 attempt 的终态之后，除下一个 attempt 的 start 外不得再出现任何事件；
			// 尤其不得出现心跳 goroutine 迟到的 running 脉冲。
			pulsesSinceStart := 0
			for i, event := range events {
				assertClonePulseShape(t, event)
				if event.Message == cloneProgressPulseMessage {
					pulsesSinceStart++
					continue
				}
				if event.Status != protocol.ProgressRunning {
					if pulsesSinceStart == 0 {
						t.Fatalf("event[%d] terminal %q arrived without any heartbeat pulse before it", i, event.Status)
					}
					pulsesSinceStart = 0
					if i+1 < len(events) && events[i+1].Message != cloneProgressStartMessage {
						t.Fatalf("event[%d] after terminal = %#v, want next attempt start", i+1, events[i+1])
					}
				}
			}
		})
	}
}

func TestFetcher_HeartbeatOutputFailureMapsToOutputWriteFailed(t *testing.T) {
	target := mustParseTarget(t, "v5.4.0")
	errOutput := errors.New("progress output failed")
	ticker := newFakeTicker()
	cloneCtxCancelled := false
	client := &fakeGitClient{
		list: func(context.Context, string, []byte) ([]*plumbing.Reference, error) {
			return targetBranchReferences(target), nil
		},
		clone: func(ctx context.Context, _ string, _ git.CloneOptions) error {
			ticker.advance(2 * time.Second)
			// 心跳输出失败后传输 context 必须已被取消，go-git 才会尽早退出。
			cloneCtxCancelled = ctx.Err() != nil
			return ctx.Err()
		},
	}
	deps := successfulFetcherDependencies(t, client)
	deps.newTicker = ticker.factory
	deps.emitProgress = func(event protocol.ProgressEvent) error {
		if event.Message == cloneProgressPulseMessage {
			return errOutput
		}
		return nil
	}
	fetcher := mustTestFetcher(t, deps)

	_, err := fetcher.Fetch(t.Context(), FetchRequest{
		Plan:        mustGitPlan(t, "cnb"),
		Target:      target,
		OperationID: "OPERATION-HEARTBEAT-OUTPUT",
	})
	assertGitrepoCode(t, err, protocol.CodeOutputWriteFailed)
	if !errors.Is(err, errOutput) {
		t.Fatalf("Fetch() error chain = %v, want to wrap %v", err, errOutput)
	}
	if !cloneCtxCancelled {
		t.Fatal("clone context not cancelled after heartbeat output failure")
	}
}

// assertHeartbeatPulse 断言事件是 workspace.clone 的固定文案心跳，且不含 Git 原文与任何数值字段。
func assertHeartbeatPulse(t *testing.T, event protocol.ProgressEvent) {
	t.Helper()
	assertClonePulseShape(t, event)
	if event.Status != protocol.ProgressRunning || event.Message != cloneProgressPulseMessage {
		t.Fatalf("heartbeat event = %#v, want running/%q", event, cloneProgressPulseMessage)
	}
}

// assertClonePulseShape 断言 workspace.clone 事件不外发 Git 原文，也不携带 current / total / percent。
func assertClonePulseShape(t *testing.T, event protocol.ProgressEvent) {
	t.Helper()
	if event.Stage != protocol.StageWorkspaceClone {
		t.Fatalf("event stage = %q, want %q", event.Stage, protocol.StageWorkspaceClone)
	}
	if strings.Contains(event.Message, "token") ||
		strings.Contains(event.Message, "99%") ||
		strings.Contains(event.Message, "remote:") {
		t.Fatalf("progress event exposes Git text: %#v", event)
	}
	if event.Current != nil || event.Total != nil || event.Percent != nil {
		t.Fatalf("progress event carries numeric progress: %#v, want none", event)
	}
}

func countPulses(events []protocol.ProgressEvent) int {
	count := 0
	for _, event := range events {
		if event.Message == cloneProgressPulseMessage {
			count++
		}
	}
	return count
}

// fakeTicker 是注入给心跳的假时钟工厂：每次 factory 调用产生一个独立的 ticker 实例（对应一次
// attempt），advance 同步推进时间，每跨过一个 interval 就向最新实例投递一次 tick 并等待消费者取走；
// 消费者已停止时丢弃剩余 tick，因此测试不依赖真实时间也不会挂起。
type fakeTicker struct {
	mu      sync.Mutex
	now     time.Time
	current *fakeTickerRun
}

type fakeTickerRun struct {
	interval time.Duration
	ticks    chan time.Time
	done     chan struct{}
	stopOnce sync.Once
}

func newFakeTicker() *fakeTicker {
	return &fakeTicker{now: time.Date(2026, time.September, 7, 12, 0, 0, 0, time.UTC)}
}

func (f *fakeTicker) factory(interval time.Duration) (<-chan time.Time, func()) {
	run := &fakeTickerRun{
		interval: interval,
		ticks:    make(chan time.Time),
		done:     make(chan struct{}),
	}
	f.mu.Lock()
	f.current = run
	f.mu.Unlock()
	return run.ticks, run.stop
}

func (r *fakeTickerRun) stop() {
	r.stopOnce.Do(func() { close(r.done) })
}

func (f *fakeTicker) latest() *fakeTickerRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

func (f *fakeTicker) stopped() bool {
	run := f.latest()
	if run == nil {
		return false
	}
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}

func (f *fakeTicker) advance(d time.Duration) {
	run := f.latest()
	if run == nil || run.interval <= 0 {
		return
	}
	for range int(d / run.interval) {
		f.mu.Lock()
		f.now = f.now.Add(run.interval)
		now := f.now
		f.mu.Unlock()
		select {
		case run.ticks <- now:
		case <-run.done:
			return
		}
	}
}

type fakeGitClient struct {
	list  func(ctx context.Context, sourceURL string, caBundle []byte) ([]*plumbing.Reference, error)
	clone func(ctx context.Context, path string, options git.CloneOptions) error
}

func (f *fakeGitClient) ListReferences(ctx context.Context, sourceURL string, caBundle []byte) ([]*plumbing.Reference, error) {
	return f.list(ctx, sourceURL, caBundle)
}

func (f *fakeGitClient) Clone(ctx context.Context, access repositoryAccess, options git.CloneOptions) error {
	return f.clone(ctx, access.path, options)
}

type fakeCloneVerifier struct {
	verify func(ctx context.Context, request VerificationRequest) (Revision, error)
}

func (f *fakeCloneVerifier) Verify(ctx context.Context, request VerificationRequest) (Revision, error) {
	return f.verify(ctx, request)
}

type fakeTreeRemover struct {
	remove func(ctx context.Context, request filesystem.DeleteRequest) (filesystem.DeleteResult, error)
}

type identityTestLease struct {
	identity *filesystem.DirectoryIdentity
}

func (l *identityTestLease) Close() error { return nil }

func (l *identityTestLease) Identity() *filesystem.DirectoryIdentity {
	if l == nil || l.identity == nil {
		return nil
	}
	identity := *l.identity
	return &identity
}

type scriptedDirectoryLease struct {
	identity    *filesystem.DirectoryIdentity
	closeErrors []error
	closeCalls  int
}

func (l *scriptedDirectoryLease) Close() error {
	l.closeCalls++
	index := l.closeCalls - 1
	if index >= len(l.closeErrors) {
		return nil
	}
	return l.closeErrors[index]
}

func (l *scriptedDirectoryLease) Identity() *filesystem.DirectoryIdentity {
	if l == nil || l.identity == nil {
		return nil
	}
	identity := *l.identity
	return &identity
}

func (f *fakeTreeRemover) RemoveTree(ctx context.Context, request filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
	return f.remove(ctx, request)
}

type progressRecorder struct {
	mu     sync.Mutex
	events []protocol.ProgressEvent
}

func (r *progressRecorder) EmitProgress(event protocol.ProgressEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *progressRecorder) Events() []protocol.ProgressEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.ProgressEvent(nil), r.events...)
}

func mustParseTarget(t *testing.T, version string) Target {
	t.Helper()
	target, err := ParseTarget(version)
	if err != nil {
		t.Fatalf("ParseTarget(%q) error = %v", version, err)
	}
	return target
}

func mustGitLayout(t *testing.T) *config.Layout {
	t.Helper()
	base := t.TempDir()
	layout, err := config.NewLayout(filepath.Join(base, "app"), base)
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	return layout
}

func mustGitPlan(t *testing.T, preferred string) mirror.Plan {
	t.Helper()
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog() error = %v", err)
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{
		Preferred: map[mirror.Kind]string{mirror.KindGit: preferred},
	})
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}
	plan, err := mirror.BuildPlan(catalog, policy, mirror.KindGit)
	if err != nil {
		t.Fatalf("BuildPlan() error = %v", err)
	}
	return plan
}

func mustTestRotator(t *testing.T) *mirror.Rotator {
	t.Helper()
	rotator, err := mirror.NewRotator(
		mirror.WithMaxSourceAttempts(1),
		mirror.WithRotatorWait(func(context.Context, time.Duration) error { return nil }),
	)
	if err != nil {
		t.Fatalf("NewRotator() error = %v", err)
	}
	return rotator
}

func successfulFetcherDependencies(t *testing.T, client gitClient) fetcherDependencies {
	t.Helper()
	return fetcherDependencies{
		layout:  mustGitLayout(t),
		rotator: mustTestRotator(t),
		git:     client,
		remover: &fakeTreeRemover{
			remove: func(context.Context, filesystem.DeleteRequest) (filesystem.DeleteResult, error) {
				return filesystem.DeleteResult{Removed: true, AuditCompleted: true}, nil
			},
		},
		verifier: &fakeCloneVerifier{
			verify: func(_ context.Context, request VerificationRequest) (Revision, error) {
				return newRevision(request.Target, testGitCommit, request.Source)
			},
		},
		emitProgress: (&progressRecorder{}).EmitProgress,
	}
}

func mustTestFetcher(t *testing.T, dependencies fetcherDependencies) *Fetcher {
	t.Helper()
	fetcher, err := newFetcherWithDependencies(dependencies)
	if err != nil {
		t.Fatalf("newFetcherWithDependencies() error = %v", err)
	}
	return fetcher
}

func targetBranchReferences(target Target) []*plumbing.Reference {
	return []*plumbing.Reference{
		plumbing.NewHashReference(plumbing.NewBranchReferenceName(target.Branch()), plumbing.NewHash(testGitCommit)),
	}
}

func assertGitrepoCode(t *testing.T, err error, want protocol.Code) {
	t.Helper()
	var operationErr *Error
	if !errors.As(err, &operationErr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if got := operationErr.Code(); got != want {
		t.Fatalf("error code = %q, want %q (error = %v)", got, want, err)
	}
}

func assertCommittedGitrepoCode(t *testing.T, err error, want protocol.Code) {
	t.Helper()
	var operationErr *Error
	if !errors.As(err, &operationErr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if got := operationErr.Code(); got != want {
		t.Fatalf("error code = %q, want %q (error = %v)", got, want, err)
	}
	if !operationErr.Committed() {
		t.Fatalf("error = %v, want committed failure", err)
	}
}
