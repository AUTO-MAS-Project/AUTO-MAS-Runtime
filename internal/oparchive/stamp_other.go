//go:build !windows

package oparchive

import (
	"errors"
	"hash"
)

func stampFile(hash.Hash, string) error { return errors.ErrUnsupported }
