package uv

import (
	"context"
	"debug/macho"
	"encoding/binary"
	"errors"
	"runtime"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func checkDarwinUVExecutable(ctx context.Context, executable, version string, stage protocol.Stage) error {
	const headerSize64 = 32
	headerBytes, err := filesystem.ReadExternalFile(ctx, executable, headerSize64)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return runnerCancellationError(stage, map[string]any{}, err)
		}
		return newError(protocol.CodeUVExecFailed, stage, "无法读取 uv 可执行文件",
			map[string]any{"failureKind": "executable_read"}, err)
	}

	want := macho.CpuAmd64
	if runtime.GOARCH == "arm64" {
		want = macho.CpuArm64
	}
	var header macho.FileHeader
	_, decodeErr := binary.Decode(headerBytes, binary.LittleEndian, &header)
	// Rosetta 能运行同版本 Intel uv，仅靠 --version 无法识别混装。
	if decodeErr == nil && len(headerBytes) == headerSize64 &&
		header.Magic == macho.Magic64 && header.Type == macho.TypeExec && header.Cpu == want {
		return nil
	}
	return newError(protocol.CodeUVVersionMismatch, stage, "uv 制品与当前 macOS 架构不匹配",
		map[string]any{"expectedVersion": version, "expectedArch": runtime.GOARCH, "failureKind": "executable_arch"},
		errors.New("uv is not a Mach-O executable for the runtime architecture"))
}
