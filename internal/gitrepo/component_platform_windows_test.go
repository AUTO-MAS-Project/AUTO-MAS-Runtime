//go:build windows

package gitrepo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func TestComponent_GitReplacementOccupied(t *testing.T) {
	t.Run("directory handle without delete share maps to occupied", func(t *testing.T) {
		repository := newGitFixtureRepository(t,
			gitFixtureCommit{label: "old", version: "v1.0.0"},
			gitFixtureCommit{label: "new", version: "v2.0.0"},
		)
		repository.setBranch(t, "v1.0.0", "old")
		repository.setBranch(t, "v2.0.0", "new")
		server := newGitHTTPSFixture(t, map[string]*gitFixtureRepository{"origin": repository})
		source := server.source(t, "origin", "origin", true)
		plan := gitFixturePlan(t, []mirror.Source{source}, "")
		layout := componentLayout(t)
		fetcher, operator := componentFetcher(t, layout, server.caBundle)
		store := componentStateStore(t, layout)
		componentActivate(t, layout, fetcher, operator, store, plan, componentTarget(t, "v1.0.0"), componentOperationID(23))

		target := componentTarget(t, "v2.0.0")
		fetched, err := fetcher.Fetch(t.Context(), FetchRequest{
			Plan: plan, Target: target, OperationID: componentOperationID(24),
		})
		if err != nil {
			t.Fatalf("Fetch(new) error = %v", err)
		}
		tx := componentWriteUpdateTransaction(t, store, target, componentOperationID(24))
		handle := componentOpenNoDeleteHandle(t, layout.RepoDir())
		closed := false
		t.Cleanup(func() {
			if !closed {
				_ = windows.CloseHandle(handle)
			}
		})
		swapper, err := NewSwapper(layout, operator, store)
		if err != nil {
			t.Fatalf("NewSwapper() error = %v", err)
		}
		activeInspection, err := filesystem.InspectManagedDirectory(t.Context(), layout, layout.RepoDir())
		if err != nil {
			t.Fatalf("InspectManagedDirectory(active) error = %v", err)
		}
		_, err = swapper.Swap(t.Context(), SwapRequest{
			Transaction:    tx,
			Revision:       fetched.Revision,
			ActiveIdentity: activeInspection.Identity,
			UpdateIdentity: fetched.DirectoryIdentity,
			CommitEnvironment: func(context.Context, Revision) error {
				return nil
			},
		})
		assertComponentErrorCode(t, err, protocol.CodeDirectoryOccupied)
		if got, readErr := os.ReadFile(layout.RepoVersionFile()); readErr != nil || !strings.Contains(string(got), "v1.0.0") {
			t.Fatalf("old repository after occupied swap = %q, %v", got, readErr)
		}
		if closeErr := windows.CloseHandle(handle); closeErr != nil {
			t.Fatalf("CloseHandle() error = %v", closeErr)
		}
		closed = true
		removeComponentTransaction(t, store)
		removeComponentUpdate(t, operator, layout, componentOperationID(24))
		assertNoComponentTemporaryDirectories(t, layout)
		server.assertNoServerErrors(t)
	})

}

func componentOpenNoDeleteHandle(t *testing.T, path string) windows.Handle {
	t.Helper()
	pathUTF16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString() error = %v", err)
	}
	handle, err := windows.CreateFile(
		pathUTF16,
		windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile(directory) error = %v", err)
	}
	return handle
}

func componentPathIdentity(t *testing.T, path string) componentFileIdentity {
	t.Helper()
	pathUTF16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(%q) error = %v", filepath.Base(path), err)
	}
	handle, err := windows.CreateFile(
		pathUTF16,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile(%q) error = %v", filepath.Base(path), err)
	}
	var information windows.ByHandleFileInformation
	informationErr := windows.GetFileInformationByHandle(handle, &information)
	closeErr := windows.CloseHandle(handle)
	if informationErr != nil {
		t.Fatalf("GetFileInformationByHandle(%q) error = %v", filepath.Base(path), informationErr)
	}
	if closeErr != nil {
		t.Fatalf("CloseHandle(%q) error = %v", filepath.Base(path), closeErr)
	}
	return componentFileIdentity{
		volumeSerialNumber: information.VolumeSerialNumber,
		fileIndex: uint64(information.FileIndexHigh)<<32 |
			uint64(information.FileIndexLow),
	}
}

func componentFileAttributes(t *testing.T, path string) uint32 {
	t.Helper()
	pathUTF16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(%q) error = %v", filepath.Base(path), err)
	}
	attributes, err := windows.GetFileAttributes(pathUTF16)
	if err != nil {
		t.Fatalf("GetFileAttributes(%q) error = %v", filepath.Base(path), err)
	}
	return attributes
}

func assertComponentReadOnlyIndex(t *testing.T, path string) {
	t.Helper()
	if got := componentFileAttributes(t, path); got&windows.FILE_ATTRIBUTE_READONLY == 0 {
		t.Fatalf("got attributes %#x, want readonly", got)
	}
}
