package media

import "golang.org/x/sys/windows"

func renameNoReplace(source, dest string) error {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dest)
	if err != nil {
		return err
	}
	// Flags=0 forbids both replacement and a cross-volume copy.
	return windows.MoveFileEx(from, to, 0)
}
