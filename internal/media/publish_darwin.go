package media

import "golang.org/x/sys/unix"

func renameNoReplace(source, dest string) error {
	return unix.RenamexNp(source, dest, unix.RENAME_EXCL)
}
