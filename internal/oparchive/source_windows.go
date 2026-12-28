package oparchive

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// 源树不允许重定向，遍历前只需查询一次根卷的枚举能力。
func sourceVolumeFlags(root string) (uint32, error) {
	dir, err := os.Open(root)
	if err != nil {
		return 0, err
	}
	var flags uint32
	err = windows.GetVolumeInformationByHandle(windows.Handle(dir.Fd()), nil, 0, nil, nil, &flags, nil, 0)
	return flags, errors.Join(err, dir.Close())
}

func sourceInfoForVolume(flags uint32, filename string, info fs.FileInfo) (fs.FileInfo, error) {
	// Go 在支持对象 ID 的卷上能从目录枚举获取身份或延迟按路径查询。
	if flags&windows.FILE_SUPPORTS_OBJECT_IDS != 0 {
		return info, nil
	}

	// exFAT 的枚举结果可能没有 ID。先用仓库的句柄检查确认卷和文件编号可用，
	// 再从同一非重定向句柄取得 FileInfo，与实际读取文件的 f.Stat() 同源。
	name, err := windows.UTF16PtrFromString(filename)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), filename)
	defer f.Close()
	_, id, err := filesystem.HandleFileID(h)
	if err != nil {
		return nil, err
	}
	pinned, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if id == [16]byte{} || pinned.Mode().Type() != info.Mode().Type() || pinned.Size() != info.Size() || !pinned.ModTime().Equal(info.ModTime()) {
		return nil, ErrSourceChanged
	}
	return pinned, nil
}
