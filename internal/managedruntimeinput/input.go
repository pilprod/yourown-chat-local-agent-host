// Package managedruntimeinput reads the fixed, owner-written files mounted
// into a managed Docker runtime. Cluster declarative JSON and the local
// transport nonce must never be persisted in Docker Config.Env.
package managedruntimeinput

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
)

const (
	ContainerDirectory = "/run/yourown-chat"
	// ContainerSecretDirectory is a dedicated writable bind mount containing
	// only the one-shot transport token. The runtime removes the file before it
	// starts accepting A2A work or launches a provider child.
	ContainerSecretDirectory = "/run/yourown-chat-secret"
	ConfigFileName           = "config.json"
	AgentCardFileName        = "agent-card.json"
	ActivationFileName       = "activation"
	TransportFileName        = "transport-token"

	maximumConfigBytes    = 96 << 10
	maximumAgentCardBytes = 64 << 10
)

var (
	activationPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	ErrInput          = errors.New("managed runtime mounted input is invalid")
)

// Input is the exact mounted launch payload. TransportToken is local lifecycle
// state and must not be logged, serialized, or inherited by provider children.
type Input struct {
	ConfigJSON     []byte
	AgentCardJSON  []byte
	Activation     string
	TransportToken string
}

// ReadContainer reads the fixed in-container contract.
func ReadContainer() (Input, error) {
	return ConsumeDirectories(ContainerDirectory, ContainerSecretDirectory)
}

// ReadDirectory reads the contract from an explicit absolute directory. It is
// exported for controller-side verification and isolated tests; production
// child runtimes use ReadContainer.
func ReadDirectory(directory string) (Input, error) {
	return readDirectories(directory, directory, false)
}

// ConsumeDirectories reads immutable declarative files from directory and a
// one-shot token from secretDirectory. The token file must be removed before
// the caller can construct a provider adapter or start serving requests.
func ConsumeDirectories(directory, secretDirectory string) (Input, error) {
	return readDirectories(directory, secretDirectory, true)
}

func readDirectories(directory, secretDirectory string, consumeToken bool) (Input, error) {
	if err := validateDirectory(directory, false); err != nil || validateDirectory(secretDirectory, consumeToken) != nil {
		return Input{}, ErrInput
	}
	config, err := readExactFile(filepath.Join(directory, ConfigFileName), maximumConfigBytes)
	if err != nil {
		return Input{}, ErrInput
	}
	card, err := readExactFile(filepath.Join(directory, AgentCardFileName), maximumAgentCardBytes)
	if err != nil {
		return Input{}, ErrInput
	}
	activation, err := readExactFile(filepath.Join(directory, ActivationFileName), 71)
	if err != nil || !activationPattern.Match(activation) {
		return Input{}, ErrInput
	}
	tokenPath := filepath.Join(secretDirectory, TransportFileName)
	token, err := readExactFile(tokenPath, 64)
	if err != nil || managedtransport.ValidateToken(string(token)) != nil {
		return Input{}, ErrInput
	}
	if consumeToken {
		if err := os.Remove(tokenPath); err != nil {
			zeroBytes(token)
			return Input{}, ErrInput
		}
		if _, err := os.Lstat(tokenPath); !errors.Is(err, os.ErrNotExist) {
			zeroBytes(token)
			return Input{}, ErrInput
		}
	}
	tokenValue := string(token)
	zeroBytes(token)
	return Input{
		ConfigJSON: config, AgentCardJSON: card, Activation: string(activation), TransportToken: tokenValue,
	}, nil
}

func validateDirectory(directory string, requireOwnerWritable bool) error {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return ErrInput
	}
	info, err := os.Lstat(directory)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return ErrInput
	}
	if requireOwnerWritable && info.Mode().Perm()&0o200 == 0 {
		return ErrInput
	}
	return nil
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func readExactFile(path string, maximum int64) ([]byte, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil || pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() || pathInfo.Mode().Perm()&0o077 != 0 || pathInfo.Size() <= 0 || pathInfo.Size() > maximum {
		return nil, ErrInput
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ErrInput
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !os.SameFile(pathInfo, openedInfo) {
		return nil, ErrInput
	}
	content, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil || int64(len(content)) > maximum || len(content) == 0 {
		return nil, ErrInput
	}
	after, err := file.Stat()
	if err != nil || openedInfo.Size() != after.Size() || !openedInfo.ModTime().Equal(after.ModTime()) {
		return nil, ErrInput
	}
	return bytes.Clone(content), nil
}

// Format prevents mounted declarative content and transport authority from
// entering generic diagnostics.
func (Input) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed runtime mounted input [content redacted]")
}

// MarshalJSON blocks accidental serialization of the transport token and
// declarative payload by generic diagnostics or state persistence.
func (Input) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed runtime mounted input cannot be serialized")
}
