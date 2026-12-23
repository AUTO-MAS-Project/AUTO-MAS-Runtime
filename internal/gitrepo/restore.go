package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
)

const maxRestoredSourceBytes int64 = 64 << 20

type sourceRestore struct {
	path     string
	payload  []byte
	perm     os.FileMode
	expected *filesystem.DirectoryIdentity
}

type sourceFileSnapshot struct {
	data     []byte
	identity *filesystem.DirectoryIdentity
	exists   bool
}

type sourceRestoreFiles struct {
	read    func(context.Context, string, int64) (sourceFileSnapshot, error)
	verify  func(context.Context, string, int64) (sourceFileSnapshot, error)
	replace func(context.Context, sourceRestore) (filesystem.PublishResult, error)
	close   func() error
}

func trackedSourceMatches(ctx context.Context, read func(context.Context, string, int64) (sourceFileSnapshot, error), file *object.File, path string) (bool, error) {
	if (file.Mode != filemode.Regular && file.Mode != filemode.Executable) || file.Size < 0 || file.Size > maxRestoredSourceBytes {
		return false, errors.New("tracked source has unsupported mode or size")
	}
	actual, err := read(ctx, path, file.Size+1)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return actual.exists && int64(len(actual.data)) == file.Size && plumbing.ComputeHash(plumbing.BlobObject, actual.data) == file.Hash, nil
}

// Restore 以 Commit tree 为准核对跟踪文件；beforeWrite 为 nil 时只统计差异，否则验证后恢复。
func (goGitRepositoryReader) Restore(ctx context.Context, layout *config.Layout, lease directoryLease, commit string, beforeWrite func() error) (count int, returnErr error) {
	if ctx == nil || layout == nil || !validCommit(commit) {
		return 0, errInvalidRepositoryRead
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	repository, files, err := openGitRepository(ctx, repositoryAccess{path: layout.RepoDir(), lease: lease})
	if err != nil {
		return 0, err
	}
	defer func() { returnErr = errors.Join(returnErr, files.close()) }()
	sourceFiles, err := restoreFilesFor(ctx, files, layout)
	if err != nil {
		return 0, err
	}
	defer func() { returnErr = errors.Join(returnErr, sourceFiles.close()) }()
	if err := verifySourceObject(ctx, repository, plumbing.CommitObject, plumbing.NewHash(commit)); err != nil {
		return 0, err
	}
	objectCommit, err := repository.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return 0, err
	}
	tree, err := objectCommit.Tree()
	if err != nil {
		return 0, err
	}
	if err := verifySourceTrees(ctx, repository, tree); err != nil {
		return 0, err
	}
	policy, err := newCheckoutPolicy(repositoryCheckoutExclusions())
	if err != nil {
		return 0, err
	}
	var differences int
	pending := make([]sourceRestore, 0)
	err = tree.Files().ForEach(func(file *object.File) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		root, _, _ := strings.Cut(file.Name, "/")
		if _, excluded := policy.exclusions[root]; excluded {
			return nil
		}
		if (file.Mode != filemode.Regular && file.Mode != filemode.Executable) || file.Size < 0 || file.Size > maxRestoredSourceBytes {
			return errors.New("tracked source has unsupported mode or size")
		}
		path, err := layout.RepositoryFile(file.Name)
		if err != nil {
			return err
		}
		actual, err := sourceFiles.read(ctx, path, file.Size+1)
		if err != nil {
			return err
		}
		if actual.exists && int64(len(actual.data)) == file.Size && plumbing.ComputeHash(plumbing.BlobObject, actual.data) == file.Hash {
			return nil
		}
		differences++
		if beforeWrite == nil {
			return nil
		}
		reader, err := file.Reader()
		if err != nil {
			return err
		}
		payload, readErr := io.ReadAll(io.LimitReader(reader, maxRestoredSourceBytes+1))
		if err := errors.Join(readErr, reader.Close()); err != nil {
			return err
		}
		if int64(len(payload)) != file.Size || plumbing.ComputeHash(plumbing.BlobObject, payload) != file.Hash {
			return errors.New("tracked source blob hash does not match commit")
		}
		perm := os.FileMode(0o644)
		if file.Mode == filemode.Executable {
			perm = 0o755
		}
		pending = append(pending, sourceRestore{path: path, payload: payload, perm: perm, expected: actual.identity})
		return nil
	})
	// 修复可能创建缺失目录或替换文件，不能保留扫描中的目录句柄。
	err = errors.Join(err, sourceFiles.close())
	if err != nil {
		return 0, fmt.Errorf("inspect tracked source: %w", err)
	}
	head, err := repository.Head()
	if err != nil {
		return 0, err
	}
	if head.Hash().String() != commit {
		return 0, errors.New("repository commit changed during source inspection")
	}
	if len(pending) == 0 {
		return differences, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := beforeWrite(); err != nil {
		return 0, err
	}
	for _, file := range pending {
		published, err := sourceFiles.replace(ctx, file)
		if published.Published {
			count++
		}
		if err != nil {
			return count, err
		}
		actual, err := sourceFiles.verify(ctx, file.path, int64(len(file.payload))+1)
		if err != nil {
			return count, err
		}
		if !actual.exists || plumbing.ComputeHash(plumbing.BlobObject, actual.data) != plumbing.ComputeHash(plumbing.BlobObject, file.payload) {
			return count, errors.New("restored source verification failed")
		}
	}
	return count, nil
}

func verifySourceTrees(ctx context.Context, repository *git.Repository, tree *object.Tree) error {
	if err := verifySourceObject(ctx, repository, plumbing.TreeObject, tree.Hash); err != nil {
		return err
	}
	for _, entry := range tree.Entries {
		if entry.Mode != filemode.Dir {
			continue
		}
		subtree, err := tree.Tree(entry.Name)
		if err != nil {
			return err
		}
		if err := verifySourceTrees(ctx, repository, subtree); err != nil {
			return err
		}
	}
	return nil
}

func verifySourceObject(ctx context.Context, repository *git.Repository, kind plumbing.ObjectType, hash plumbing.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := repository.Storer.EncodedObject(kind, hash)
	if err != nil {
		return err
	}
	if encoded.Size() < 0 || encoded.Size() > maxRestoredSourceBytes {
		return errors.New("source object size is invalid")
	}
	reader, err := encoded.Reader()
	if err != nil {
		return err
	}
	payload, readErr := io.ReadAll(io.LimitReader(reader, maxRestoredSourceBytes+1))
	if err := errors.Join(readErr, reader.Close()); err != nil {
		return err
	}
	if int64(len(payload)) != encoded.Size() || plumbing.ComputeHash(kind, payload) != hash {
		return errors.New("source object hash does not match commit")
	}
	return ctx.Err()
}

func (s *Service) restoreOrFinishUnchanged(ctx context.Context, request SyncRequest, runtime syncRuntime, machine *protocol.LifecycleMachine, check CheckResult, environment state.EnvironmentState, logPath string) (result SyncResult, returnErr error) {
	started := false
	var files *filesystem.StateFiles
	var previous *filesystem.StateFileSnapshot
	lease, err := filesystem.PinManagedDirectory(ctx, s.layout, s.layout.RepoDir())
	if err != nil {
		return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, err)
	}
	defer func() {
		var cleanupErr error
		if files != nil {
			if previous != nil && returnErr == nil {
				cleanupCtx, cancel := serviceCleanupContext(ctx)
				_, cleanupErr = files.RemoveTransactionIfUnchanged(cleanupCtx, *previous)
				cancel()
			}
			cleanupErr = errors.Join(cleanupErr, files.Close())
		}
		if cleanupErr = errors.Join(cleanupErr, lease.Close()); cleanupErr != nil {
			failure := serviceStateWriteError(protocol.StageWorkspaceCleanup, cleanupErr)
			failure.committed = started
			returnErr = errors.Join(returnErr, failure)
		}
	}()
	if check.directoryIdentity == nil || !check.directoryIdentity.Equal(lease.Identity()) {
		return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, filesystem.ErrIdentityChanged)
	}
	files, err = filesystem.NewStateFiles(ctx, s.layout)
	if err != nil {
		return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, serviceStateWriteError(protocol.StageWorkspaceVerify, err))
	}
	prior, err := files.Read(ctx, filesystem.StateSourceCheck, filesystem.MaxStateFileBytes)
	switch {
	case err == nil:
		previous = &prior
	case !errors.Is(err, filesystem.ErrStateFileNotFound):
		return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, serviceStateWriteError(protocol.StageWorkspaceVerify, err))
	case request.DeferSourceCheck && environment.Status == protocol.StateReadyToStart && environment.LastSuccessful.Version == check.Version && environment.LastSuccessful.Commit == check.Commit:
		if match, inspectErr := s.startupInputsMatch(ctx, lease, check.Commit); match && inspectErr == nil {
			if _, err := files.WriteAtomic(ctx, filesystem.StateSourceCheck, []byte(check.Commit)); err != nil {
				return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, serviceStateWriteError(protocol.StageWorkspaceVerify, err))
			}
			result, err := s.finishUnchanged(ctx, request, runtime, machine, check)
			result.SourceCheckDeferred = true
			return result, err
		}
	}
	count, err := s.reader.Restore(ctx, s.layout, lease, check.Commit, func() error {
		broken, err := runtime.NewBrokenEnvironment(environment.LastSuccessful, state.BrokenEnvironment{TargetVersion: check.Version, Branch: check.Branch, Commit: check.Commit, Reason: state.ReasonRepositoryChanged, Stage: protocol.StageWorkspaceVerify, LogPath: logPath})
		if err != nil {
			return serviceStateWriteError(protocol.StageWorkspaceVerify, err)
		}
		if err := runtime.WriteEnvironment(ctx, broken); err != nil {
			return serviceStateWriteError(protocol.StageWorkspaceVerify, err)
		}
		started = true
		if err := machine.Transition(protocol.StateEnvironmentBroken); err != nil {
			return err
		}
		return emitState(request, protocol.StageWorkspaceVerify, protocol.StateEnvironmentBroken, "正在恢复受管程序文件", map[string]any{})
	})
	if err != nil {
		code := protocol.CodeWorkspaceRestoreFailed
		var coded interface{ Code() protocol.Code }
		if errors.As(err, &coded) {
			code = coded.Code()
		}
		if isCancellation(ctx, err) {
			code = protocol.CodeOperationCancelled
		}
		failure := newError(code, protocol.StageWorkspaceVerify, "受管程序文件恢复失败", map[string]any{"restoredFiles": count, "logPath": logPath}, err)
		failure.committed = started
		return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, failure)
	}
	if count == 0 {
		return s.finishUnchanged(ctx, request, runtime, machine, check)
	}
	if err := emitState(request, protocol.StageWorkspaceVerify, protocol.StateEnvironmentBroken, "受管程序文件已恢复，正在重新准备运行环境", map[string]any{"restoredFiles": count}); err != nil {
		return SyncResult{}, s.finishPreSwap(ctx, request, runtime, machine, serviceCommittedOperationError(err))
	}
	cleanupCtx, cancel := serviceCleanupContext(ctx)
	defer cancel()
	if err := removeTransaction(cleanupCtx, runtime, state.TransactionMutation); err != nil {
		return SyncResult{}, serviceCommittedStateWriteError(protocol.StageWorkspaceCleanup, err)
	}
	return SyncResult{Revision: Revision{version: check.Version, branch: check.Branch, commit: check.Commit, sourceKey: check.Source}, Changed: true, Status: protocol.StateEnvironmentBroken, ControlCommandID: controlCommandID(request)}, nil
}

// VerifyTrackedCheckout checks HEAD and its tracked files at a managed source location.
func VerifyTrackedCheckout(ctx context.Context, layout *config.Layout, dir, commit string) error {
	lease, err := filesystem.PinManagedDirectory(ctx, layout, dir)
	if err != nil {
		return err
	}
	defer lease.Close()
	repository, err := git.PlainOpen(dir)
	if err != nil {
		return err
	}
	head, err := repository.Head()
	if err != nil {
		return err
	}
	if head.Hash().String() != commit {
		return errors.New("source commit mismatch")
	}
	revision, err := repository.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	tree, err := revision.Tree()
	if err != nil {
		return err
	}
	if err := verifySourceTrees(ctx, repository, tree); err != nil {
		return err
	}
	exclusions := repositoryCheckoutExclusions()
	readFile := func(ctx context.Context, path string, limit int64) (sourceFileSnapshot, error) {
		var (
			data []byte
			err  error
		)
		if runtime.GOOS == "linux" {
			data, err = filesystem.ReadManagedFile(ctx, layout, path, limit)
		} else {
			data, err = filesystem.ReadExternalFile(ctx, path, limit)
		}
		if errors.Is(err, os.ErrNotExist) {
			return sourceFileSnapshot{}, nil
		}
		if err != nil {
			return sourceFileSnapshot{}, err
		}
		return sourceFileSnapshot{data: data, exists: true}, nil
	}
	return tree.Files().ForEach(func(file *object.File) error {
		root, _, _ := strings.Cut(file.Name, "/")
		if slices.Contains(exclusions, root) {
			return nil
		}
		if !filepath.IsLocal(filepath.FromSlash(file.Name)) {
			return errors.New("invalid tracked source path")
		}
		read := readFile
		if runtime.GOOS == "windows" && isCheckoutScript(file.Name) {
			read = scriptCheckoutReader(tree, file, readFile)
		}
		match, err := trackedSourceMatches(ctx, read, file, filepath.Join(dir, filepath.FromSlash(file.Name)))
		if err != nil {
			return err
		}
		if !match {
			return fmt.Errorf("tracked source checkout modified: %s", file.Name)
		}
		return nil
	})
}
