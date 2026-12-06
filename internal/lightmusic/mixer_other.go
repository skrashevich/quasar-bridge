//go:build !linux || (!arm64 && !amd64)

package lightmusic

import (
	"context"
	"errors"
	"io"
)

func newMixerReader(context.Context) (io.ReadCloser, error) {
	return nil, errors.New("digital mixer capture requires Linux arm64/amd64")
}
