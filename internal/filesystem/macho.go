package filesystem

import (
	"context"
	"debug/macho"
	"encoding/binary"
	"errors"
	"runtime"
)

// ErrExecutableArchitecture 表示文件不是与 Runtime 同架构的单架构 Mach-O 可执行文件。
var ErrExecutableArchitecture = errors.New("executable is not a native Mach-O")

// ValidateDarwinExecutable 只读取已经授权路径的有界 Mach-O 文件头。
func ValidateDarwinExecutable(ctx context.Context, path string) error {
	const headerSize = 32
	data, err := ReadExternalFile(ctx, path, headerSize)
	if err != nil {
		return err
	}
	want := macho.CpuAmd64
	if runtime.GOARCH == "arm64" {
		want = macho.CpuArm64
	}
	var header macho.FileHeader
	_, err = binary.Decode(data, binary.LittleEndian, &header)
	if err != nil || len(data) != headerSize || header.Magic != macho.Magic64 ||
		header.Type != macho.TypeExec || header.Cpu != want {
		return ErrExecutableArchitecture
	}
	return nil
}
