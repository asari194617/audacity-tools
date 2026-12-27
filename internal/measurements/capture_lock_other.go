//go:build !darwin && !linux

package measurements

import (
	"errors"
	"os"
)

func lockCaptureDirectory(*os.Root) (*os.File, error) {
	return nil, errors.New("resumable duplex capture is unavailable on this platform")
}
