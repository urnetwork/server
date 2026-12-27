//go:build !linux && !darwin

package server

import (
	"errors"
	"io"
)

// The file clusters' layouts run on Linux and macOS alone, so nothing is held elsewhere.
func holdLoopbackPort(address string) (io.Closer, error) {
	return nil, errors.ErrUnsupported
}
