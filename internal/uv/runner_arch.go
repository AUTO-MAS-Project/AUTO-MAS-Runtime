package uv

import (
	"context"
	"errors"
	"runtime"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func checkDarwinUVExecutable(ctx context.Context, executable, version string, stage protocol.Stage) error {
	// Rosetta 能运行同版本 Intel uv，仅靠 --version 无法识别混装。
	err := filesystem.ValidateDarwinExecutable(ctx, executable)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return runnerCancellationError(stage, map[string]any{}, err)
	case errors.Is(err, filesystem.ErrExecutableArchitecture):
		return newError(protocol.CodeUVVersionMismatch, stage, "uv 制品与当前 macOS 架构不匹配",
			map[string]any{"expectedVersion": version, "expectedArch": runtime.GOARCH, "failureKind": "executable_arch"}, err)
	default:
		return newError(protocol.CodeUVExecFailed, stage, "无法读取 uv 可执行文件",
			map[string]any{"failureKind": "executable_read"}, err)
	}
}
