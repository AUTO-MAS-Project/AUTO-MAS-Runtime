package uv

import (
	"fmt"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

func hostMacOSWheelTarget() (wheelTarget, error) {
	productVersion, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return wheelTarget{}, fmt.Errorf("read product version: %w", err)
	}
	parts := strings.SplitN(productVersion, ".", 3)
	if len(parts) < 2 {
		return wheelTarget{}, fmt.Errorf("invalid macos product version %q", productVersion)
	}
	var system unix.Utsname
	if err := unix.Uname(&system); err != nil {
		return wheelTarget{}, fmt.Errorf("read kernel identity: %w", err)
	}
	return wheelTarget{
		goos:          "darwin",
		goarch:        runtime.GOARCH,
		macOS:         parseMacOSVersion(parts[0], parts[1]),
		kernelRelease: unix.ByteSliceToString(system.Release[:]),
		kernelVersion: unix.ByteSliceToString(system.Version[:]),
	}, nil
}
