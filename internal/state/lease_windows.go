package state

import (
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// leaseParent 在同一快照中查找发起者与其父进程，避免接触命令行。
func leaseParent(pid uint32) (uint32, string) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, ""
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	var parent uint32
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID == pid {
			parent = entry.ParentProcessID
			break
		}
	}
	if parent == 0 {
		return 0, ""
	}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID == parent {
			return parent, filepath.Base(windows.UTF16ToString(entry.ExeFile[:]))
		}
	}
	return parent, ""
}
