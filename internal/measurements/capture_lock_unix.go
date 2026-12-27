//go:build darwin || linux

package measurements

import (
	"errors"
	"os"

	"github.com/asari194617/audacity-tools/internal/diagnostic"
	"golang.org/x/sys/unix"
)

func lockCaptureDirectory(root *os.Root) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, diagnostic.FileError("open measurement ledger lock", err)
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("another duplex sequence is using this measurement ledger")
		}
		return nil, diagnostic.FileError("lock measurement ledger", err)
	}
	return dir, nil
}
