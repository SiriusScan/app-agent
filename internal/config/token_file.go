package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ReadTokenFile returns the token stored at path. A missing or blank file is
// not an error and returns "".
func ReadTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read agent token file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// WriteTokenFile stores the token at path with mode 0600. It replaces the file
// in one step, so a crash never leaves half a token behind.
func WriteTokenFile(path, token string) error {
	if path == "" {
		return errors.New("no agent token file configured")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create token dir: %w", err)
	}
	err := replaceFile(dir, path, token+"\n")
	if err == nil {
		return nil
	}
	// A token file that is itself a container mount cannot be replaced, only
	// written to. Losing the token would lock the agent out after a restart.
	if info, statErr := os.Stat(path); statErr != nil || !info.Mode().IsRegular() {
		return err
	}
	if chmodErr := os.Chmod(path, 0600); chmodErr != nil {
		return fmt.Errorf("protect agent token file: %w", chmodErr)
	}
	return os.WriteFile(path, []byte(token+"\n"), 0600)
}

func replaceFile(dir, path, content string) error {
	// CreateTemp creates the file with mode 0600.
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary token file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(content)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write temporary token file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace agent token file: %w", err)
	}
	return nil
}
