package reversehttps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	minTokenBytes = 32
	maxTokenBytes = 4096
)

// TokenSource returns the connector Bearer token. Implementations may rotate
// the token between calls. Returned tokens are used only in the Authorization
// header and are never put in protocol bodies or error messages.
type TokenSource interface {
	Token(context.Context) (string, error)
}

// TokenSourceFunc adapts a function to TokenSource.
type TokenSourceFunc func(context.Context) (string, error)

// Token calls source.
func (source TokenSourceFunc) Token(ctx context.Context) (string, error) {
	return source(ctx)
}

// FileTokenSource reads a connector token from an owner-only regular file for
// every request, allowing atomic token-file rotation without restarting the
// connector. Symbolic links are rejected.
type FileTokenSource struct {
	path string
}

// NewFileTokenSource validates path immediately and returns a rotating file
// token source. The file must be regular and inaccessible to group and others.
func NewFileTokenSource(path string) (*FileTokenSource, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("token file path is required")
	}
	source := &FileTokenSource{path: path}
	if _, err := source.read(); err != nil {
		return nil, err
	}
	return source, nil
}

// Token implements TokenSource.
func (source *FileTokenSource) Token(context.Context) (string, error) {
	if source == nil {
		return "", errors.New("token source is unavailable")
	}
	return source.read()
}

func (source *FileTokenSource) read() (string, error) {
	info, err := os.Lstat(source.path)
	if err != nil {
		return "", errors.New("token file is unavailable")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errors.New("token file must be a regular file, not a symbolic link")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("token file permissions must deny group and other access")
	}
	if info.Size() > maxTokenBytes+2 {
		return "", errors.New("token file is too large")
	}

	file, err := os.Open(source.path)
	if err != nil {
		return "", errors.New("token file is unavailable")
	}
	defer file.Close()

	openedInfo, err := file.Stat()
	if err != nil {
		return "", errors.New("token file metadata is unavailable")
	}
	if !os.SameFile(info, openedInfo) || !openedInfo.Mode().IsRegular() || openedInfo.Mode().Perm()&0o077 != 0 {
		return "", errors.New("token file changed during validation")
	}
	currentInfo, err := os.Lstat(source.path)
	if err != nil || currentInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, currentInfo) {
		return "", errors.New("token file changed during validation")
	}

	contents, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+3))
	if err != nil {
		return "", errors.New("token file cannot be read")
	}
	if len(contents) > maxTokenBytes+2 {
		return "", errors.New("token file is too large")
	}
	token := strings.TrimSuffix(string(contents), "\n")
	token = strings.TrimSuffix(token, "\r")
	if err := validateToken(token); err != nil {
		return "", err
	}
	return token, nil
}

func validateToken(token string) error {
	if len(token) < minTokenBytes || len(token) > maxTokenBytes {
		return fmt.Errorf("connector token must contain %d-%d bytes", minTokenBytes, maxTokenBytes)
	}
	padding := false
	for _, character := range []byte(token) {
		if character == '=' {
			padding = true
			continue
		}
		if padding || !isTokenCharacter(character) {
			return errors.New("connector token contains characters not allowed in a Bearer token")
		}
	}
	return nil
}

func isTokenCharacter(character byte) bool {
	return character >= 'a' && character <= 'z' ||
		character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9' ||
		strings.ContainsRune("-._~+/", rune(character))
}
