// Package secrets loads and stores credentials. The controller owns GitHub
// credentials; they live in permission-restricted files (0600, directory
// 0700) or environment variables, never in the YAML configuration.
package secrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrNotFound means no credential was found in any configured source.
var ErrNotFound = errors.New("credential not found")

// ErrInsecure is returned when a secret file is readable by other users.
var ErrInsecure = errors.New("secret file permissions are too open")

// Load returns the secret from env (if set and non-empty) or from file. Files
// readable by group/other are rejected on Unix: tell the user to chmod 600.
func Load(envName, file string) (string, error) {
	if envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			return v, nil
		}
	}

	if file == "" {
		return "", ErrNotFound
	}

	fi, err := os.Stat(file)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotFound
	}

	if err != nil {
		return "", err
	}

	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%w: %s is %v; run `chmod 600 %s`", ErrInsecure, file, fi.Mode().Perm(), file)
	}

	b, err := os.ReadFile(file) //nolint:gosec // operator-configured path
	if err != nil {
		return "", err
	}

	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", ErrNotFound
	}

	return v, nil
}

// Save writes a secret to file with 0600 permissions in a 0700 directory,
// replacing any existing file atomically.
func Save(file, value string) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".secret-*")
	if err != nil {
		return err
	}

	defer os.Remove(tmp.Name()) //nolint:errcheck // best-effort cleanup of the temp file

	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()

		return err
	}

	if _, err := tmp.WriteString(value + "\n"); err != nil {
		_ = tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), file)
}
