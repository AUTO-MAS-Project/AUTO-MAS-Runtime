package state

import (
	"context"
	"os"
	"time"
)

// OperationLeaseDetails 为 Electron 持有的交接租约附加可查的进程身份。
// 只发送创建时间和父进程文件名，查不到时保留锁结果，不记录路径或参数。
func OperationLeaseDetails(ctx context.Context) map[string]any {
	details := map[string]any{"locked": true}
	pid := os.Getppid()
	if pid <= 0 {
		return details
	}
	details["writerPid"] = pid
	probe := NewSystemPIDProbe()
	created, err := probe.CreatedAt(ctx, uint32(pid))
	if err != nil {
		return details
	}
	details["writerStartedAt"] = created.UTC().Format(time.RFC3339Nano)
	if parentID, name := leaseParent(uint32(pid)); parentID != 0 {
		details["parentPid"] = parentID
		// 父进程可能已退出。只有创建时间早于发起者时才采纳名称，以免把复用的 PID 记作父进程。
		if start, err := probe.CreatedAt(ctx, parentID); err == nil && !start.After(created) && name != "" {
			details["parentProcessName"] = name
		}
	}
	return details
}
