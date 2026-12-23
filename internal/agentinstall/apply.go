package agentinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	backupFileNameInfix         = ".pgengram-backup-"
	backupTimestampLayout       = "20060102T150405Z"
	newFilePermissions          = fs.FileMode(0o600)
	newDirectoryPermissions     = fs.FileMode(0o700)
	maximumBackupNameCollisions = 1000
)

// Apply writes every change of the plan and returns the paths of the backups
// it made.
//
// Before writing anything it checks that every file is still exactly as it
// was when the plan was made (same existence, same bytes as Before) and
// refuses otherwise, so nothing is written from a stale plan. Each existing
// file is first copied to "<path>.pgengram-backup-<UTC timestamp>". Files are
// written atomically (temporary file in the same directory, then rename) and
// keep their mode; new files get mode 0600 and new directories 0700. A
// symbolic link is followed, so the file it points to is updated and the link
// stays. When an error occurs part-way, the backups made so far are returned
// with the error.
func Apply(plan *Plan, options Options) ([]string, error) {
	if plan == nil {
		return nil, errors.New("agentinstall: Apply needs a plan")
	}
	for _, change := range plan.Changes {
		currentContent, currentlyExists, err := readFileIfExists(change.Path)
		if err != nil {
			return nil, err
		}
		if currentlyExists != change.Exists || !bytes.Equal(currentContent, change.Before) {
			return nil, fmt.Errorf("agentinstall: %s changed on disk after the plan was made, so nothing was written; make the plan again and review it", change.Path)
		}
	}

	backupTimestamp := options.currentTime().UTC().Format(backupTimestampLayout)
	var backupPaths []string
	for _, change := range plan.Changes {
		fileMode := newFilePermissions
		if change.Exists {
			fileInfo, err := os.Stat(change.Path)
			if err != nil {
				return backupPaths, fmt.Errorf("agentinstall: reading the mode of %s: %w", change.Path, err)
			}
			fileMode = fileInfo.Mode().Perm()
			backupPath, err := writeBackupFile(change.Path, change.Before, fileMode, backupTimestamp)
			if err != nil {
				return backupPaths, err
			}
			backupPaths = append(backupPaths, backupPath)
		}
		if change.After == nil {
			if err := os.Remove(change.Path); err != nil {
				return backupPaths, fmt.Errorf("agentinstall: removing %s: %w", change.Path, err)
			}
			continue
		}
		if err := writeFileAtomically(change.Path, change.After, fileMode); err != nil {
			return backupPaths, err
		}
	}
	return backupPaths, nil
}

// writeBackupFile copies the old content beside the original and returns the
// backup's path. It never overwrites an earlier backup: when the name is
// taken it appends "-2", "-3", and so on.
func writeBackupFile(originalPath string, oldContent []byte, fileMode fs.FileMode, backupTimestamp string) (string, error) {
	baseBackupPath := originalPath + backupFileNameInfix + backupTimestamp
	for attempt := 1; attempt <= maximumBackupNameCollisions; attempt++ {
		backupPath := baseBackupPath
		if attempt > 1 {
			backupPath = fmt.Sprintf("%s-%d", baseBackupPath, attempt)
		}
		backupFile, err := os.OpenFile(backupPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("agentinstall: creating the backup %s: %w", backupPath, err)
		}
		_, writeErr := backupFile.Write(oldContent)
		if closeErr := backupFile.Close(); writeErr == nil {
			writeErr = closeErr
		}
		if writeErr != nil {
			return "", fmt.Errorf("agentinstall: writing the backup %s: %w", backupPath, writeErr)
		}
		return backupPath, nil
	}
	return "", fmt.Errorf("agentinstall: could not find a free backup name for %s", originalPath)
}

// writeFileAtomically writes content to a temporary file in the destination's
// directory and renames it into place, creating missing parent directories
// with mode 0700. A symbolic link at path is followed.
func writeFileAtomically(path string, content []byte, fileMode fs.FileMode) error {
	destinationPath := path
	if linkInfo, err := os.Lstat(path); err == nil && linkInfo.Mode()&fs.ModeSymlink != 0 {
		resolvedPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("agentinstall: resolving the symbolic link %s: %w", path, err)
		}
		destinationPath = resolvedPath
	}
	destinationDirectory := filepath.Dir(destinationPath)
	if err := os.MkdirAll(destinationDirectory, newDirectoryPermissions); err != nil {
		return fmt.Errorf("agentinstall: creating the directory %s: %w", destinationDirectory, err)
	}
	temporaryFile, err := os.CreateTemp(destinationDirectory, ".pgengram-tmp-*")
	if err != nil {
		return fmt.Errorf("agentinstall: creating a temporary file in %s: %w", destinationDirectory, err)
	}
	temporaryPath := temporaryFile.Name()
	removeTemporaryFile := func() { _ = os.Remove(temporaryPath) }
	if _, err := temporaryFile.Write(content); err != nil {
		_ = temporaryFile.Close()
		removeTemporaryFile()
		return fmt.Errorf("agentinstall: writing %s: %w", temporaryPath, err)
	}
	if err := temporaryFile.Chmod(fileMode); err != nil {
		_ = temporaryFile.Close()
		removeTemporaryFile()
		return fmt.Errorf("agentinstall: setting the mode of %s: %w", temporaryPath, err)
	}
	if err := temporaryFile.Sync(); err != nil {
		_ = temporaryFile.Close()
		removeTemporaryFile()
		return fmt.Errorf("agentinstall: flushing %s: %w", temporaryPath, err)
	}
	if err := temporaryFile.Close(); err != nil {
		removeTemporaryFile()
		return fmt.Errorf("agentinstall: closing %s: %w", temporaryPath, err)
	}
	if err := os.Rename(temporaryPath, destinationPath); err != nil {
		removeTemporaryFile()
		return fmt.Errorf("agentinstall: replacing %s: %w", destinationPath, err)
	}
	return nil
}
