package filesystem

import (
	"path/filepath"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

const RenameHandoff RenameKind = "operation_handoff"
const DeleteHandoff DeleteKind = "operation_handoff"

// DeleteOperationRestore 授权清理本次还原创建且已钉住身份的临时目录。
const DeleteOperationRestore DeleteKind = "operation_restore"

func operationRestoreDeletePath(r DeleteRequest) (string, bool, error) {
	root := r.RestoreDataRoot
	if !protocol.ValidOperationID(r.OperationID) || r.ExpectedIdentity == nil ||
		!filepath.IsAbs(root) || root != filepath.Clean(root) ||
		r.Target != filepath.Clean(r.Target) || filepath.Dir(r.Target) != root {
		return "", false, ErrInvalidArgument
	}
	if _, err := config.NewLayout(root, root); err != nil {
		return "", false, ErrInvalidArgument
	}
	name := filepath.Base(r.Target)
	for _, prefix := range []string{".operation-restore-" + r.OperationID + "-", ".operation-displaced-" + r.OperationID + "-"} {
		if suffix, ok := strings.CutPrefix(name, prefix); ok &&
			suffix != "" && strings.Trim(suffix, "0123456789") == "" {
			return r.Target, true, nil
		}
	}
	return "", false, ErrInvalidArgument
}

func (o *Operator) handoffDeletePath(r DeleteRequest) (string, bool, error) {
	if protocol.ValidOperationID(r.OperationID) {
		for _, area := range []string{"previous", "candidates"} {
			expected := filepath.Join(o.layout.AppRoot(), "runtime", area, r.OperationID)
			if r.Target == expected {
				return expected, true, nil
			}
		}
	}
	return "", false, ErrInvalidArgument
}

func (o *Operator) handoffPaths(r RenameRequest) (string, string, error) {
	if !protocol.ValidOperationID(r.OperationID) {
		return "", "", ErrInvalidArgument
	}
	temporary, stageErr := o.layout.ReleaseSourceStageDir(r.OperationID)
	candidate, candidateErr := o.layout.CandidateRepoDir(r.OperationID)
	if stageErr == nil && candidateErr == nil && r.ExpectedSourceIdentity != nil &&
		r.Source == temporary && r.Destination == candidate {
		return temporary, candidate, nil
	}
	for _, component := range []struct{ name, active string }{{"venv", o.layout.VenvDir()}, {"repo", o.layout.RepoDir()}} {
		for _, area := range []string{"previous", "candidates"} {
			side := filepath.Join(o.layout.AppRoot(), "runtime", area, r.OperationID, component.name)
			if r.Source == side && r.Destination == component.active || r.Source == component.active && r.Destination == side {
				return r.Source, r.Destination, nil
			}
		}
	}
	return "", "", ErrInvalidArgument
}
