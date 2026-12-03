//go:build !linux && !darwin && !windows

package media

import "errors"

func renameNoReplace(source, dest string) error {
	return errors.ErrUnsupported
}
