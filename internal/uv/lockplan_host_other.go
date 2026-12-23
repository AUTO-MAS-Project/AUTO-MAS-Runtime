//go:build !darwin

package uv

import "errors"

func hostMacOSWheelTarget() (wheelTarget, error) {
	return wheelTarget{}, errors.New("macos target is unavailable")
}
