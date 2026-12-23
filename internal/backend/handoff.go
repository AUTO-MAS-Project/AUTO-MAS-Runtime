package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// operationPaths keeps Python's cwd on the user data volume even when source
// and venv are activated in a separate Runtime workspace.
func operationPaths(ctx context.Context, working, project, entry string) (string, string, error) {
	id := os.Getenv("AUTO_MAS_OPERATION_ID")
	if id == "" {
		return working, entry, nil
	}
	data := os.Getenv("AUTO_MAS_DATA_ROOT")
	if data == "" {
		data = working
		if data == "" {
			data = project
		}
	}
	if !protocol.ValidOperationID(id) || !filepath.IsAbs(data) {
		return "", "", newError(protocol.CodeInvalidArgument, protocol.StageBackendSpawn, "无效的操作编号或用户数据根目录", nil, errors.New("invalid operation launch context"))
	}
	if err := inspectDevelopmentObject(ctx, data, true); err != nil {
		return "", "", newError(protocol.CodeInvalidArgument, protocol.StageBackendSpawn, "操作数据目录不可用", nil, err)
	}
	if !filepath.IsAbs(entry) {
		entry = filepath.Join(project, entry)
	}
	return data, entry, nil
}
