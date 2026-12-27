//go:build !windows

package state

// 仅 Windows 安装器交接需要额外获取父进程名称。
func leaseParent(uint32) (uint32, string) { return 0, "" }
