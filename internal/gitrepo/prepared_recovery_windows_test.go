//go:build windows

package gitrepo

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
)

func TestService_PreparedResReadDeniedPreservesStage(t *testing.T) {
	s, layout, req, calls := stagingFixture(t)
	if _, err := s.Stage(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	path, err := layout.RepoUpdateDir(req.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate)
	if err != nil {
		t.Fatal(err)
	}
	obj := preparedTreeObjectPath(t, path, true)
	original, err := windows.GetNamedSecurityInfo(obj, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := original.DACL()
	if err != nil {
		t.Fatal(err)
	}
	// Deny only read-data on this temporary loose object. Keep WRITE_DAC
	// so the original ACL can be restored before removing the fixture.
	denied, err := windows.SecurityDescriptorFromString("D:P(D;;0x00000001;;;WD)(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	deniedACL, _, err := denied.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(obj, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, deniedACL, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.SetNamedSecurityInfo(obj, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.ReadFile(obj); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("fixture must deny reading its object: %v", err)
	}
	_, err = s.readPreparedFetch(t.Context(), tx, req.Target)
	t.Logf("denied res inspection: %v", err)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read error lost permission cause: %v", err)
	}
	for _, tc := range []struct {
		version string
		op      int
	}{
		{version: "v1.0.0", op: 71},
		{version: "v2.0.0", op: 72},
	} {
		req.OperationID = componentOperationID(tc.op)
		req.Target = componentTarget(t, tc.version)
		req.UseCurrent = true
		result, err := s.Sync(t.Context(), req)
		assertGitrepoCode(t, err, protocol.CodeUpdateStateAmbiguous)
		if !errors.Is(err, os.ErrPermission) || result.Changed || *calls != 1 {
			t.Fatalf("unsafe recovery for %s: %+v %v calls=%d", tc.version, result, err, *calls)
		}
		pending, err := readPreparedRecoveryState(t, layout, state.TransactionUpdate)
		if err != nil || pending != tx {
			t.Fatalf("transaction was not preserved: %+v %v", pending, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("stage was not preserved: %v", err)
		}
	}
}
