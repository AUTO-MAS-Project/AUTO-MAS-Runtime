//go:build !windows

package handoff

import "github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"

type stopSlot struct {
	lease [16]byte
	proof [32]byte
}

func HoldStopProof(*config.Layout) func()         { return func() {} }
func takeProof(*config.Layout) stopSlot           { return stopSlot{} }
func (stopSlot) publish(*config.Layout, [32]byte) {}
