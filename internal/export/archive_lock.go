package export

import (
	"fmt"
	"os"
	"path/filepath"
)

type archiveLock struct {
	file *os.File
}

func acquireArchiveLock(archiveDir string) (*archiveLock, bool, error) {
	lockPath := archiveDir + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0750); err != nil {
		return nil, false, fmt.Errorf("creating lock directory: %w", err)
	}
	root, err := os.OpenRoot(filepath.Dir(lockPath))
	if err != nil {
		return nil, false, fmt.Errorf("opening lock directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(filepath.Base(lockPath), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, fmt.Errorf("opening archive lock: %w", err)
	}
	acquired, err := tryArchiveLock(file)
	if !acquired {
		_ = file.Close()
		if err == nil {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("locking archive: %w", err)
	}
	return &archiveLock{file: file}, true, nil
}

func (l *archiveLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	var unlockErr error
	if err := unlockArchive(file); err != nil {
		unlockErr = fmt.Errorf("unlocking archive: %w", err)
	}
	if err := file.Close(); err != nil && unlockErr == nil {
		unlockErr = fmt.Errorf("closing archive lock: %w", err)
	}
	return unlockErr
}
