//go:build windows

package filelock

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/windows"
)

type lock struct {
	file       *os.File
	overlapped windows.Overlapped
}

func Try(path string) (io.Closer, bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	result := &lock{file: file}
	err = windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &result.overlapped,
	)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return result, true, nil
}

func (l *lock) Close() error {
	unlockErr := windows.UnlockFileEx(
		windows.Handle(l.file.Fd()), 0, 1, 0, &l.overlapped,
	)
	return errors.Join(unlockErr, l.file.Close())
}
