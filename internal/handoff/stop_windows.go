package handoff

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

// 租约进程独占 operation.lock，命令在 mutation 锁内交替读写这一个内存槽。
// 只跨进程传递摘要。新租约更换随机代号，旧进程迟到的结果不能跨租约发布。
type stopSlot struct {
	lease [16]byte
	proof [32]byte
}

func mapping(l *config.Layout) windows.Handle {
	name, _ := windows.UTF16PtrFromString(fmt.Sprintf("Local\\AUTO-MAS-stop-%x", sha256.Sum256([]byte(l.OperationLockFile()))))
	h, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, 0, uint32(unsafe.Sizeof(stopSlot{})), name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return 0
	}
	return h
}

func transfer(h windows.Handle, slot *stopSlot, write bool) bool {
	size := unsafe.Sizeof(*slot)
	view, err := windows.MapViewOfFile(h, windows.FILE_MAP_WRITE, 0, 0, size)
	if err != nil {
		return false
	}
	defer windows.UnmapViewOfFile(view)
	move := windows.NewLazySystemDLL("ntdll.dll").NewProc("RtlMoveMemory")
	if err := move.Find(); err != nil {
		return false
	}
	if write {
		move.Call(view, uintptr(unsafe.Pointer(slot)), size)
	} else {
		move.Call(uintptr(unsafe.Pointer(slot)), view, size)
	}
	return true
}

// HoldStopProof 只在交接锁存续期间保留共享内存。不可用时所有命令自动完整复核。
func HoldStopProof(l *config.Layout) func() {
	h := mapping(l)
	if h == 0 {
		return func() {}
	}
	var slot stopSlot
	rand.Read(slot.lease[:])
	transfer(h, &slot, true)
	return func() {
		transfer(h, &stopSlot{}, true)
		_ = windows.CloseHandle(h)
	}
}

func takeProof(l *config.Layout) stopSlot {
	h := mapping(l)
	if h == 0 {
		return stopSlot{}
	}
	defer windows.CloseHandle(h)
	var slot stopSlot
	if !transfer(h, &slot, false) || !transfer(h, &stopSlot{lease: slot.lease}, true) {
		return stopSlot{}
	}
	return slot
}

func (slot stopSlot) publish(l *config.Layout, proof [32]byte) {
	h := mapping(l)
	if h == 0 {
		return
	}
	defer windows.CloseHandle(h)
	var current stopSlot
	if transfer(h, &current, false) && current.lease == slot.lease {
		slot.proof = proof
		transfer(h, &slot, true)
	}
}
