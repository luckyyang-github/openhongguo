package cliapp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const downloadStagePrefix = ".ohg-download-"

func newDownloadPart(dir string) (string, func(), error) {
	stage, err := os.MkdirTemp(dir, downloadStagePrefix+"*")
	if err != nil {
		return "", nil, err
	}
	lockPath := filepath.Join(stage, "owner.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		os.Remove(stage)
		return "", nil, err
	}
	if err := tryDownloadLock(lock); err != nil {
		// Without a lock, another process must never reclaim this stage.
		lock.Close()
		if removeErr := os.Remove(lockPath); removeErr != nil {
			os.Remove(stage)
			return "", nil, removeErr
		}
		lock = nil
	}
	return filepath.Join(stage, "episode.part"), func() { discardDownloadPart(stage, lock) }, nil
}

func discardDownloadPart(stage string, lock *os.File) {
	err := os.Remove(filepath.Join(stage, "episode.part"))
	if lock != nil {
		lock.Close()
		if err == nil || errors.Is(err, os.ErrNotExist) {
			os.Remove(filepath.Join(stage, "owner.lock"))
		}
	}
	os.Remove(stage)
}

func cleanDownloadParts(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), downloadStagePrefix) {
			continue
		}
		stage := filepath.Join(dir, entry.Name())
		// A part can only appear after its owner acquired the lock. Checking
		// it first avoids racing a worker that is still creating its stage.
		if _, err := os.Lstat(filepath.Join(stage, "episode.part")); err != nil {
			continue
		}
		lock, err := os.OpenFile(filepath.Join(stage, "owner.lock"), os.O_RDWR, 0)
		if err != nil {
			continue
		}
		if err := tryDownloadLock(lock); err != nil {
			lock.Close()
			continue
		}
		discardDownloadPart(stage, lock)
	}
	return nil
}
