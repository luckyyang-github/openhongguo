//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package cliapp

import (
	"errors"
	"os"
)

func tryDownloadLock(file *os.File) error {
	return errors.ErrUnsupported
}
