package oparchive

import (
	"fmt"
	"hash"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 逐项绑定卷、文件编号、大小、写入和 NTFS 状态变更时间。只请求属性权限。
func stampFile(h hash.Hash, filename string) error {
	path, err := windows.UTF16PtrFromString(filename)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.FileIndexHigh|info.FileIndexLow == 0 {
		return os.ErrInvalid
	}
	var basic [5]uint64
	if err := windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return err
	}
	change := basic[3]
	if change == 0 {
		return os.ErrInvalid
	}
	fmt.Fprintf(h, "%d/%d/%d/%d/%d/%d/%d/%d\n", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, info.FileSizeHigh, info.FileSizeLow, info.FileAttributes, info.LastWriteTime.Nanoseconds(), change)
	return nil
}
