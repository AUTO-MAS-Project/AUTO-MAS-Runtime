package filesystem

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

const (
	deleteRetryCount = 3
	deleteRetryDelay = 10 * time.Second
)

// New 创建受管删除与原子重命名操作器。
func New(
	ctx context.Context,
	layout *config.Layout,
	auditor Auditor,
	optionValues ...Option,
) (*Operator, error) {
	configured := options{
		wait:   defaultWait,
		delays: defaultRenameDelays(),
	}
	for _, option := range optionValues {
		if option == nil {
			return nil, ErrInvalidArgument
		}
		if err := option(&configured); err != nil {
			return nil, fmt.Errorf("%w: operator option: %w", ErrInvalidArgument, err)
		}
	}
	return newWithDependencies(
		ctx,
		layout,
		auditor,
		configured,
		operatorDependencies{
			api: newProductionPathAPI(),
			finishedContext: func(
				operationCtx context.Context,
			) (context.Context, context.CancelFunc) {
				return context.WithTimeout(
					context.WithoutCancel(operationCtx),
					5*time.Second,
				)
			},
		},
	)
}

func newWithDependencies(
	ctx context.Context,
	layout *config.Layout,
	auditor Auditor,
	configured options,
	dependencies operatorDependencies,
) (*Operator, error) {
	if ctx == nil || layout == nil || auditor == nil ||
		!dependencies.api.valid() || configured.wait == nil ||
		len(configured.delays) == 0 || len(configured.delays) > 16 ||
		dependencies.finishedContext == nil {
		return nil, ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, delay := range configured.delays {
		if delay <= 0 {
			return nil, ErrInvalidArgument
		}
	}
	targets := []string{
		layout.AppRoot(),
		layout.RepoDir(),
		layout.StateDir(),
		layout.RuntimeDir(),
		layout.RuntimeCacheDir(),
		layout.UVCacheDir(),
		layout.DownloadCacheDir(),
		layout.BuildCacheDir(),
		layout.LogsDir(),
		layout.RuntimeLogDir(),
	}
	targets = append(targets, layout.ProtectedRootDirs()...)
	for _, target := range targets {
		if err := validateExistingLayoutPathWith(
			ctx,
			layout,
			target,
			dependencies.api,
		); err != nil {
			return nil, err
		}
	}
	return &Operator{
		layout:          layout,
		auditor:         auditor,
		api:             dependencies.api,
		wait:            configured.wait,
		delays:          append([]time.Duration(nil), configured.delays...),
		finishedContext: dependencies.finishedContext,
	}, nil
}

type authorizedDelete struct {
	request DeleteRequest
	target  CanonicalPath
	exists  bool
	chain   *pinnedChain
	root    *pinnedObject
}

func (o *Operator) authorizeDeleteRequest(
	ctx context.Context,
	request DeleteRequest,
) (authorizedDelete, error) {
	if ctx == nil {
		return authorizedDelete{}, fmt.Errorf("%w: context is nil", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return authorizedDelete{}, err
	}
	if !request.Kind.Valid() {
		return authorizedDelete{}, ErrInvalidArgument
	}
	if request.Target == "" ||
		validateAuditValue(request.OperationID) != nil ||
		validateAuditValue(request.Reason) != nil {
		return authorizedDelete{}, ErrInvalidArgument
	}
	if request.Kind == DeleteUVStaging || request.Kind == DeleteUVVersion {
		if request.Version == "" {
			return authorizedDelete{}, ErrInvalidArgument
		}
	} else if request.Version != "" {
		return authorizedDelete{}, ErrInvalidArgument
	}

	expectedPath, exact, err := o.expectedDeletePath(request)
	if err != nil {
		return authorizedDelete{}, err
	}
	target, err := canonicalizeContextWith(ctx, request.Target, o.api)
	if err != nil {
		return authorizedDelete{}, err
	}
	root := o.layout.AppRoot()
	if request.Kind == DeleteOperationRestore {
		root = request.RestoreDataRoot
		if err := rejectRawReparseChain(ctx, request.Target, o.api); err != nil {
			return authorizedDelete{}, err
		}
	}
	appRoot, err := canonicalizeContextWith(ctx, root, o.api)
	if err != nil {
		return authorizedDelete{}, err
	}
	if !appRoot.Contains(target) {
		return authorizedDelete{}, outsidePathError("authorize-delete", target.String(), ErrIdentityChanged)
	}
	if exact {
		expected, err := canonicalizeContextWith(ctx, expectedPath, o.api)
		if err != nil {
			return authorizedDelete{}, err
		}
		if !expected.Equal(target) {
			return authorizedDelete{}, outsidePathError(
				"authorize-delete",
				target.String(),
				ErrIdentityChanged,
			)
		}
	} else if err := o.authorizePythonCache(ctx, target); err != nil {
		return authorizedDelete{}, err
	}
	if err := o.rejectProtectedDeleteTarget(ctx, target); err != nil {
		return authorizedDelete{}, err
	}

	chain, exists, err := o.pinDeleteTarget(ctx, appRoot, target)
	if err != nil {
		return authorizedDelete{}, err
	}
	pinned := &chain.objects[len(chain.objects)-1]
	if request.ExpectedIdentity != nil && (!exists || !matchesDirectoryIdentity(request.ExpectedIdentity, pinned.identity)) {
		return authorizedDelete{}, errors.Join(
			&FileError{Operation: "delete-identity", Path: target.String(), Err: ErrIdentityChanged},
			chain.close(),
		)
	}
	return authorizedDelete{
		request: request,
		target:  target,
		exists:  exists,
		chain:   chain,
		root:    pinned,
	}, nil
}

func validateAuditValue(value string) error {
	if value == "" || strings.ContainsAny(value, "\x00\r\n") ||
		!utf8.ValidString(value) || utf8.RuneCountInString(value) > 512 {
		return ErrInvalidArgument
	}
	return nil
}

func (o *Operator) expectedDeletePath(
	request DeleteRequest,
) (string, bool, error) {
	switch request.Kind {
	case DeleteHandoff:
		return o.handoffDeletePath(request)
	case DeleteOperationRestore:
		return operationRestoreDeletePath(request)
	case DeleteUVCache:
		return o.layout.UVCacheDir(), true, nil
	case DeleteUVVersion:
		path, err := o.layout.UVVersionDir(request.Version)
		return path, true, wrapLayoutArgument(err)
	case DeleteManagedVenv:
		return o.layout.VenvDir(), true, nil
	case DeleteManagedPython:
		return o.layout.PythonDir(), true, nil
	case DeleteRepositoryUpdate:
		path, err := o.layout.RepoUpdateDir(request.OperationID)
		return path, true, wrapLayoutArgument(err)
	case DeleteRepositoryRetired:
		path, err := o.layout.RepoPreviousDir(request.OperationID)
		return path, true, wrapLayoutArgument(err)
	case DeleteDownloadTemporary:
		return o.layout.DownloadCacheDir(), true, nil
	case DeleteUVStaging:
		path, err := o.layout.UVStagingDir(request.Version, request.OperationID)
		return path, true, wrapLayoutArgument(err)
	case DeletePythonCache:
		return o.layout.RepoDir(), false, nil
	case DeleteBuildCache:
		return o.layout.BuildCacheDir(), true, nil
	case DeleteDependencySync:
		path, err := o.layout.DependencySyncDir(request.OperationID)
		return path, true, wrapLayoutArgument(err)
	case DeleteSolveStaging:
		path, err := o.layout.SolveStagingDir(request.OperationID)
		return path, true, wrapLayoutArgument(err)
	case DeleteCandidateVenv:
		path, err := o.layout.CandidateVenvDir(request.OperationID)
		return path, true, wrapLayoutArgument(err)
	default:
		return "", false, ErrInvalidArgument
	}
}

func wrapLayoutArgument(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: layout getter: %w", ErrInvalidArgument, err)
}

func (o *Operator) authorizePythonCache(
	ctx context.Context,
	target CanonicalPath,
) error {
	repo, err := canonicalizeContextWith(ctx, o.layout.RepoDir(), o.api)
	if err != nil {
		return err
	}
	if !repo.Contains(target) {
		return outsidePathError("authorize-delete", target.String(), ErrIdentityChanged)
	}
	result, err := compareStringOrdinal(filepath.Base(target.String()), "__pycache__", true)
	if err != nil || result != cstrEqual {
		return outsidePathError("authorize-delete", target.String(), ErrIdentityChanged)
	}
	return nil
}

func (o *Operator) rejectProtectedDeleteTarget(
	ctx context.Context,
	target CanonicalPath,
) error {
	exactRejected := []string{
		o.layout.AppRoot(),
		o.layout.RepoDir(),
	}
	for _, raw := range exactRejected {
		protected, err := canonicalizeContextWith(ctx, raw, o.api)
		if err != nil {
			return err
		}
		if protected.Equal(target) {
			return outsidePathError("authorize-delete", target.String(), ErrIdentityChanged)
		}
	}
	subtreeRejected := []string{
		o.layout.StateDir(),
		o.layout.LogsDir(),
	}
	subtreeRejected = append(subtreeRejected, o.layout.ProtectedRootDirs()...)
	for _, raw := range subtreeRejected {
		protected, err := canonicalizeContextWith(ctx, raw, o.api)
		if err != nil {
			return err
		}
		if protected.Equal(target) || protected.Contains(target) {
			return outsidePathError("authorize-delete", target.String(), ErrIdentityChanged)
		}
	}
	if isWindowsVolumeRoot(
		target.String(),
		filepath.VolumeName(target.String()),
	) {
		return outsidePathError("authorize-delete", target.String(), ErrIdentityChanged)
	}
	return nil
}

func (o *Operator) pinDeleteTarget(
	ctx context.Context,
	appRoot CanonicalPath,
	target CanonicalPath,
) (*pinnedChain, bool, error) {
	rootParent, err := canonicalizeContextWith(ctx, filepath.Dir(appRoot.String()), o.api)
	if err != nil {
		return nil, false, err
	}
	_, attributeErr := o.api.attributes(target.Native())
	exists := attributeErr == nil
	if attributeErr != nil && !isWindowsNotFound(attributeErr) {
		return nil, false, &FileError{
			Operation: "attributes",
			Path:      target.String(),
			Err:       attributeErr,
		}
	}
	if !exists {
		if err := rejectMissingReparseChain(ctx, target, o.api); err != nil {
			return nil, false, err
		}
	}
	pinnedTarget := target
	if exists {
		pinnedTarget, err = canonicalizeContextWith(ctx, filepath.Dir(target.String()), o.api)
		if err != nil {
			return nil, false, err
		}
	} else {
		existing := filepath.Dir(target.String())
		for {
			_, err := o.api.attributes(nativeWindowsPath(existing))
			if err == nil {
				break
			}
			if !isWindowsNotFound(err) {
				return nil, false, &FileError{
					Operation: "attributes",
					Path:      existing,
					Err:       err,
				}
			}
			next := filepath.Dir(existing)
			if next == existing {
				return nil, false, outsidePathError(
					"authorize-delete",
					target.String(),
					ErrIdentityChanged,
				)
			}
			existing = next
		}
		pinnedTarget, err = canonicalizeContextWith(ctx, existing, o.api)
		if err != nil {
			return nil, false, err
		}
		if !appRoot.Equal(pinnedTarget) && !appRoot.Contains(pinnedTarget) {
			return nil, false, outsidePathError(
				"authorize-delete",
				target.String(),
				ErrIdentityChanged,
			)
		}
	}
	chain, err := openPinnedChainWith(
		ctx,
		rootParent,
		pinnedTarget,
		directoryPinSpec(),
		o.api,
	)
	if err != nil {
		return nil, false, err
	}
	if exists {
		parent := chain.objects[len(chain.objects)-1]
		root, err := openRelativeCheckedWith(
			ctx,
			parent,
			filepath.Base(target.String()),
			authorizedDeleteRootSpec(),
			o.api,
		)
		if err != nil {
			return nil, false, errors.Join(err, chain.close())
		}
		chain.objects = append(chain.objects, root)
	}
	return chain, exists, nil
}

func authorizedDeleteRootSpec() openSpec {
	return openSpec{
		access: windows.DELETE |
			windows.FILE_READ_ATTRIBUTES |
			windows.FILE_LIST_DIRECTORY |
			windows.SYNCHRONIZE,
		share:     windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE,
		creation:  windows.OPEN_EXISTING,
		options:   windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT,
		directory: true,
	}
}

func (o *Operator) recordDeleteStarted(
	ctx context.Context,
	delete authorizedDelete,
) error {
	err := o.auditor.RecordDeletion(ctx, DeleteAuditRecord{
		Phase:       DeleteAuditStarted,
		OperationID: delete.request.OperationID,
		Kind:        delete.request.Kind,
		Target:      delete.target.String(),
		Reason:      delete.request.Reason,
		Result:      "started",
	})
	if err != nil {
		return &AuditError{
			Phase:           DeleteAuditStarted,
			MutationApplied: false,
			Cause:           err,
		}
	}
	return nil
}

// RemoveTree 以固定句柄递归删除已授权的受管目录，并完成双阶段审计。
func (o *Operator) RemoveTree(
	ctx context.Context,
	request DeleteRequest,
) (DeleteResult, error) {
	authorized, err := o.authorizeDeleteRequest(ctx, request)
	retryCount := 0
	for retryCount < deleteRetryCount && isTransientDeleteError(err) {
		if waitErr := o.wait(ctx, deleteRetryDelay); waitErr != nil {
			return DeleteResult{}, errors.Join(err, waitErr)
		}
		retryCount++
		authorized, err = o.authorizeDeleteRequest(ctx, request)
	}
	if err != nil {
		return DeleteResult{}, err
	}
	if err := o.recordDeleteStarted(ctx, authorized); err != nil {
		return DeleteResult{}, errors.Join(err, authorized.chain.close())
	}

	state := removalState{}
	var operationErr error
	resultName := "not_found"
	if authorized.exists {
		operationErr = o.removePinnedTree(ctx, authorized.root, &state)
		for retryCount < deleteRetryCount && isTransientDeleteError(operationErr) {
			if waitErr := o.wait(ctx, deleteRetryDelay); waitErr != nil {
				operationErr = errors.Join(operationErr, waitErr)
				break
			}
			retryCount++
			operationErr = o.removePinnedTree(ctx, authorized.root, &state)
		}
		if operationErr == nil {
			resultName = "succeeded"
		} else if errors.Is(operationErr, context.Canceled) ||
			errors.Is(operationErr, context.DeadlineExceeded) {
			resultName = "cancelled"
		} else {
			resultName = "failed"
		}
	}
	if operationErr != nil && state.removed {
		state.partial = true
	}
	result := DeleteResult{
		Removed: state.removed,
		Partial: state.partial,
	}

	finishedCtx, cancel := o.finishedContext(ctx)
	if finishedCtx == nil || cancel == nil {
		operationErr = errors.Join(
			operationErr,
			&AuditError{
				Phase:           DeleteAuditFinished,
				MutationApplied: result.Removed || result.Partial,
				Cause:           ErrInvalidArgument,
			},
		)
	} else {
		finishedErr := o.auditor.RecordDeletion(finishedCtx, DeleteAuditRecord{
			Phase:       DeleteAuditFinished,
			OperationID: request.OperationID,
			Kind:        request.Kind,
			Target:      authorized.target.String(),
			Reason:      request.Reason,
			Removed:     result.Removed,
			Partial:     result.Partial,
			Result:      resultName,
		})
		cancel()
		if finishedErr != nil {
			operationErr = errors.Join(
				operationErr,
				&AuditError{
					Phase:           DeleteAuditFinished,
					MutationApplied: result.Removed || result.Partial,
					Cause:           finishedErr,
				},
			)
		} else {
			result.AuditCompleted = true
		}
	}
	closeErr := authorized.chain.close()
	return result, errors.Join(operationErr, closeErr)
}

type removalState struct {
	removed bool
	partial bool
}

func (o *Operator) removePinnedTree(
	ctx context.Context,
	root *pinnedObject,
	state *removalState,
) error {
	if ctx == nil || root == nil || state == nil {
		return ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := o.api.listDirectory(root.handle)
	if err != nil {
		return &FileError{Operation: "list", Path: root.path.String(), Err: err}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return unsafeReparseError(filepath.Join(root.path.String(), entry.name))
		}
		directory := entry.attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
		spec := recursiveDeleteSpec(directory)
		child, err := openRelativeCheckedWith(ctx, *root, entry.name, spec, o.api)
		if err != nil {
			return err
		}
		childErr := error(nil)
		if directory {
			childErr = o.removePinnedTree(ctx, &child, state)
		} else {
			if err := ctx.Err(); err != nil {
				childErr = err
			} else if err := deleteByHandleWith(child.handle, o.api); err != nil {
				childErr = &FileError{
					Operation: "remove",
					Path:      child.path.String(),
					Err:       err,
				}
			} else {
				state.removed = true
			}
		}
		closeErr := closePinnedObject(o.api, &child)
		if childErr != nil || closeErr != nil {
			return errors.Join(childErr, closeErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := deleteByHandleWith(root.handle, o.api); err != nil {
		return &FileError{Operation: "remove", Path: root.path.String(), Err: err}
	}
	state.removed = true
	return nil
}

func recursiveDeleteSpec(directory bool) openSpec {
	if directory {
		return authorizedDeleteRootSpec()
	}
	return openSpec{
		access:    windows.DELETE | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE,
		share:     windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE,
		creation:  windows.OPEN_EXISTING,
		options:   windows.FILE_FLAG_OPEN_REPARSE_POINT,
		directory: false,
	}
}

func isTransientDeleteError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
