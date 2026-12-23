//go:build !darwin

package filesystem

import (
	"context"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

// ValidateManagedVenvPython 在非 Darwin 平台保留原有解释器探针。
func ValidateManagedVenvPython(context.Context, *config.Layout, string) error {
	return nil
}
