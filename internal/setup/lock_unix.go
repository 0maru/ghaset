//go:build linux || darwin

package setup

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func lockPool(path string) (func(), error) {
	if err := regularFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another setup is running for this pool: %s", path)
		}
		return nil, err
	}
	return func() { file.Close() }, nil
}
