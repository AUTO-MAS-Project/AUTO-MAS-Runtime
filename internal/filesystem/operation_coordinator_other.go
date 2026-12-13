//go:build !windows

package filesystem

import (
	"context"
	"errors"
	"io"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

func OpenOperationCoordinator(context.Context, *config.Layout) (io.Closer, error) {
	return nil, errors.ErrUnsupported
}
