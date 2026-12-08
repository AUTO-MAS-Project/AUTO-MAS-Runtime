package filesystem

import (
	"path/filepath"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

const RenameHandoff RenameKind = "operation_handoff"
const DeleteHandoff DeleteKind = "operation_handoff"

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
