package managed

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxEnrollmentCredentialFileBytes = maxRefreshCredentialBytes + 2

// LoadEnrollmentCredential reads one operator-provisioned, single-use
// enrollment credential from an explicitly selected owner-only file. It does
// not delete, rename, or persist the file: the caller owns the decision to
// remove a consumed token after an unambiguous enrollment outcome.
//
// A single terminal LF or CRLF is accepted for compatibility with common
// secret-file provisioning. All other whitespace remains part of the value
// and therefore fails canonical credential validation.
func LoadEnrollmentCredential(filePath string) (*EphemeralCredential, error) {
	if strings.TrimSpace(filePath) == "" || !filepath.IsAbs(filePath) || filepath.Clean(filePath) != filePath {
		return nil, fmt.Errorf("managed enrollment credential path must be absolute and normalized")
	}
	if strings.ContainsRune(filePath, '\x00') {
		return nil, fmt.Errorf("managed enrollment credential path contains an invalid character")
	}

	pathInfo, err := os.Lstat(filePath)
	if err != nil {
		return nil, fmt.Errorf("inspect managed enrollment credential file: %w", err)
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("managed enrollment credential file must not be a symbolic link")
	}
	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve managed enrollment credential file: %w", err)
	}
	resolved = filepath.Clean(resolved)
	if err := validateEnrollmentCredentialParents(filepath.Dir(resolved)); err != nil {
		return nil, err
	}

	file, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("open managed enrollment credential file: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened managed enrollment credential file: %w", err)
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("managed enrollment credential file must be a regular file")
	}
	if openedInfo.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("managed enrollment credential file must be owner-only")
	}
	if !os.SameFile(pathInfo, openedInfo) {
		return nil, fmt.Errorf("managed enrollment credential file changed while it was opened")
	}
	if openedInfo.Size() > maxEnrollmentCredentialFileBytes {
		return nil, fmt.Errorf("managed enrollment credential file exceeds %d bytes", maxEnrollmentCredentialFileBytes)
	}

	raw, err := io.ReadAll(io.LimitReader(file, maxEnrollmentCredentialFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read managed enrollment credential file: %w", err)
	}
	defer zeroSecret(raw)
	if len(raw) > maxEnrollmentCredentialFileBytes {
		return nil, fmt.Errorf("managed enrollment credential file exceeds %d bytes", maxEnrollmentCredentialFileBytes)
	}
	afterRead, err := file.Stat()
	if err != nil || !os.SameFile(openedInfo, afterRead) || openedInfo.Mode() != afterRead.Mode() || openedInfo.Size() != afterRead.Size() || !openedInfo.ModTime().Equal(afterRead.ModTime()) {
		return nil, fmt.Errorf("managed enrollment credential file changed while it was read")
	}
	pathAfterRead, err := os.Lstat(resolved)
	if err != nil || pathAfterRead.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathAfterRead) || openedInfo.Mode() != pathAfterRead.Mode() || openedInfo.Size() != pathAfterRead.Size() || !openedInfo.ModTime().Equal(pathAfterRead.ModTime()) {
		return nil, fmt.Errorf("managed enrollment credential path changed while it was read")
	}

	credentialBytes, err := enrollmentCredentialPayload(raw)
	if err != nil {
		return nil, err
	}
	credential, err := NewEphemeralCredential(credentialBytes)
	if err != nil {
		return nil, fmt.Errorf("validate managed enrollment credential: %w", err)
	}
	return &credential, nil
}

func enrollmentCredentialPayload(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("managed enrollment credential file is empty")
	}
	if bytes.HasSuffix(raw, []byte("\r\n")) {
		raw = raw[:len(raw)-2]
	} else if raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("managed enrollment credential file is empty")
	}
	if bytes.ContainsAny(raw, "\r\n") {
		return nil, errors.New("managed enrollment credential file must contain exactly one credential")
	}
	return raw, nil
}

func validateEnrollmentCredentialParents(directory string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil {
			return fmt.Errorf("inspect managed enrollment credential parent: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("managed enrollment credential parent must be a directory")
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("managed enrollment credential parent must not be writable by group or other users")
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}
