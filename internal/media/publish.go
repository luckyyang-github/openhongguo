package media

import (
	"errors"
	"os"
	"syscall"
)

// PublishFile moves a completed temporary file to an unused name on the same
// filesystem. Readers see only the complete file. If dest exists, the error
// matches os.ErrExist and source is untouched. Callers should clean up source
// on error, including when unlinking it after a successful hard link fails.
func PublishFile(source, dest string) error {
	err := renameNoReplace(source, dest)
	if err == nil {
		return nil
	}
	// Older kernels and some filesystems lack the exclusive rename flag.
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		if err := os.Link(source, dest); err != nil {
			return err
		}
		return os.Remove(source)
	}
	return &os.LinkError{Op: "publish", Old: source, New: dest, Err: err}
}
