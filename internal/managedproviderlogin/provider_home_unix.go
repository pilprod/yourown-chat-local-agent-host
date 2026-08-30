//go:build darwin || linux

package managedproviderlogin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"golang.org/x/sys/unix"
)

const providerHomeLabel = "managed provider login provider home"

// pinnedProviderHome keeps the exact prepared provider-home inode open from
// before provider startup until every provider process has been quiesced. This
// lets post-login containment operate on the original directory without ever
// trusting a path that the provider may have replaced.
type pinnedProviderHome struct {
	path      string
	directory *os.File
	identity  os.FileInfo
}

func pinProviderHomeForLogin(path string) (*pinnedProviderHome, error) {
	if err := requireNormalizedAbsolute(path, providerHomeLabel); err != nil {
		return nil, err
	}
	if err := validateTrustedParents(filepath.Dir(path), providerHomeLabel); err != nil {
		return nil, err
	}
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect %s before login: %w", providerHomeLabel, err)
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must not be a symbolic link", providerHomeLabel)
	}
	if err := validateOwnerPrivateDirectoryInfo(pathInfo, providerHomeLabel); err != nil {
		return nil, err
	}

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open exact %s before login: %w", providerHomeLabel, err)
	}
	directory := os.NewFile(uintptr(fd), "managed-provider-home")
	if directory == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("open exact %s before login", providerHomeLabel)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = directory.Close()
		}
	}()
	openedInfo, err := directory.Stat()
	if err != nil || !os.SameFile(pathInfo, openedInfo) {
		return nil, fmt.Errorf("%s identity changed before login", providerHomeLabel)
	}
	if err := validateOwnerPrivateDirectoryInfo(openedInfo, providerHomeLabel); err != nil {
		return nil, err
	}
	closeOnError = false
	return &pinnedProviderHome{path: path, directory: directory, identity: openedInfo}, nil
}

func (home *pinnedProviderHome) Close() error {
	if home == nil || home.directory == nil {
		return nil
	}
	return home.directory.Close()
}

// Reseal restores the exact pinned directory to 0700 and validates or creates
// only the fixed empty kagent ownership marker. Provider-owned files are never
// enumerated, opened, read, copied, or rewritten.
func (home *pinnedProviderHome) Reseal(provider materialize.Provider, contract managedruntimecontract.Contract) error {
	if home == nil || home.directory == nil || home.identity == nil {
		return fmt.Errorf("%s identity was not pinned", providerHomeLabel)
	}
	markerName, requiresMarker, err := providerHomeMarker(provider, contract)
	if err != nil {
		return err
	}
	current, err := home.directory.Stat()
	if err != nil || !os.SameFile(home.identity, current) || !current.IsDir() || !fileOwnedByCurrentUser(current) {
		return fmt.Errorf("%s identity, type, or ownership changed during login", providerHomeLabel)
	}
	permissions := current.Mode().Perm()
	tainted := permissions&0o022 != 0 || permissions&0o700 != 0o700 ||
		current.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0

	// The descriptor names the exact pre-login inode. Always contain unsafe
	// widening on that inode, but never accept it as a successful login.
	if err := home.directory.Chmod(0o700); err != nil {
		return fmt.Errorf("restore owner-private provider-home mode: %w", err)
	}
	sealed, err := home.directory.Stat()
	if err != nil || !os.SameFile(home.identity, sealed) {
		return fmt.Errorf("%s identity changed while it was secured", providerHomeLabel)
	}
	if err := validateOwnerPrivateDirectoryInfo(sealed, providerHomeLabel); err != nil {
		return err
	}
	if err := home.verifyPathIdentity(); err != nil {
		return err
	}
	if tainted {
		return fmt.Errorf("%s gained unsafe writable or special permissions during login", providerHomeLabel)
	}
	if !requiresMarker {
		return nil
	}
	if err := home.ensureMarker(markerName); err != nil {
		return err
	}
	return home.verifyPathIdentity()
}

func (home *pinnedProviderHome) verifyPathIdentity() error {
	if err := validateTrustedParents(filepath.Dir(home.path), providerHomeLabel); err != nil {
		return err
	}
	fd, err := unix.Open(home.path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("reopen exact %s after login: %w", providerHomeLabel, err)
	}
	reopened := os.NewFile(uintptr(fd), "managed-provider-home-path")
	if reopened == nil {
		_ = unix.Close(fd)
		return fmt.Errorf("reopen exact %s after login", providerHomeLabel)
	}
	defer reopened.Close()
	info, err := reopened.Stat()
	if err != nil || !os.SameFile(home.identity, info) {
		return fmt.Errorf("%s path identity changed during login", providerHomeLabel)
	}
	if err := validateOwnerPrivateDirectoryInfo(info, providerHomeLabel); err != nil {
		return err
	}
	return nil
}

func (home *pinnedProviderHome) ensureMarker(name string) error {
	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Openat(int(home.directory.Fd()), name, flags, 0o600)
	created := err == nil
	if errors.Is(err, unix.EEXIST) {
		fd, err = unix.Openat(int(home.directory.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	}
	if err != nil {
		return fmt.Errorf("open managed provider-home marker safely: %w", err)
	}
	marker := os.NewFile(uintptr(fd), "managed-provider-home-marker")
	if marker == nil {
		_ = unix.Close(fd)
		return fmt.Errorf("open managed provider-home marker safely")
	}
	if created {
		if err := marker.Chmod(0o600); err != nil {
			_ = marker.Close()
			return fmt.Errorf("protect managed provider-home marker: %w", err)
		}
		if err := marker.Sync(); err != nil {
			_ = marker.Close()
			return fmt.Errorf("sync managed provider-home marker: %w", err)
		}
	}
	info, statErr := marker.Stat()
	if statErr != nil || !validProviderHomeMarker(info) {
		_ = marker.Close()
		return fmt.Errorf("managed provider-home marker must be an unlinked-safe empty owner-only regular file")
	}
	if err := marker.Close(); err != nil {
		return fmt.Errorf("close managed provider-home marker: %w", err)
	}
	return home.verifyMarkerIdentity(name, info)
}

func (home *pinnedProviderHome) verifyMarkerIdentity(name string, expected os.FileInfo) error {
	fd, err := unix.Openat(int(home.directory.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("verify managed provider-home marker identity: %w", err)
	}
	marker := os.NewFile(uintptr(fd), "managed-provider-home-marker-verify")
	if marker == nil {
		_ = unix.Close(fd)
		return fmt.Errorf("verify managed provider-home marker identity")
	}
	defer marker.Close()
	info, err := marker.Stat()
	if err != nil || !os.SameFile(expected, info) || !validProviderHomeMarker(info) {
		return fmt.Errorf("managed provider-home marker identity is unsafe")
	}
	return nil
}

func validProviderHomeMarker(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o600 &&
		fileOwnedByCurrentUser(info) && info.Size() == 0 && fileLinkCountOne(info)
}
