//go:build !windows

package control

import "os"

func replaceFile(source, destination string) error {
	return os.Rename(source, destination)
}
