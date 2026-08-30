//go:build darwin || linux

package managedprepare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const privateDirectoryMode = uint32(0o700)

type directoryIdentity struct {
	device uint64
	inode  uint64
}

type directoryMetadata struct {
	identity directoryIdentity
	mode     uint32
	uid      uint32
}

type preparedDirectory struct {
	spec     directorySpec
	identity directoryIdentity
}

type unixDirectoryPreparer struct {
	rootFD int
	uid    uint32
	hooks  filesystemHooks
}

func prepareDirectories(ctx context.Context, specs []directorySpec, hooks filesystemHooks) error {
	rootFD, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open managed prepare filesystem root: %w", err)
	}
	defer unix.Close(rootFD)

	preparer := unixDirectoryPreparer{rootFD: rootFD, uid: uint32(os.Geteuid()), hooks: hooks}
	rootMetadata, err := metadataForFD(rootFD)
	if err != nil {
		return fmt.Errorf("inspect managed prepare filesystem root: %w", err)
	}
	if err := preparer.validateAncestor(rootMetadata); err != nil {
		return fmt.Errorf("validate managed prepare filesystem root: %w", err)
	}

	prepared := make([]preparedDirectory, 0, len(specs))
	identities := make(map[directoryIdentity]string, len(specs))
	for _, spec := range specs {
		if err := ctx.Err(); err != nil {
			return err
		}
		metadata, err := preparer.ensureDirectory(spec)
		if err != nil {
			return fmt.Errorf("prepare %s: %w", spec.label, err)
		}
		if err := recordDirectoryIdentity(identities, spec, metadata.identity); err != nil {
			return err
		}
		prepared = append(prepared, preparedDirectory{spec: spec, identity: metadata.identity})
	}

	if hooks.beforeVerification != nil {
		if err := hooks.beforeVerification(); err != nil {
			return fmt.Errorf("managed prepare verification hook: %w", err)
		}
	}
	for _, expected := range prepared {
		if err := ctx.Err(); err != nil {
			return err
		}
		metadata, err := preparer.openExistingDirectory(expected.spec)
		if err != nil {
			return fmt.Errorf("revalidate %s: %w", expected.spec.label, err)
		}
		if metadata.identity != expected.identity {
			return fmt.Errorf("revalidate %s: directory identity changed during managed prepare", expected.spec.label)
		}
	}
	return nil
}

func recordDirectoryIdentity(identities map[directoryIdentity]string, spec directorySpec, identity directoryIdentity) error {
	if otherPath, duplicate := identities[identity]; duplicate && otherPath != spec.path {
		return fmt.Errorf("prepare %s: distinct owner paths resolve to the same directory identity", spec.label)
	}
	identities[identity] = spec.path
	return nil
}

func (preparer unixDirectoryPreparer) ensureDirectory(spec directorySpec) (directoryMetadata, error) {
	return preparer.walk(spec, true)
}

func (preparer unixDirectoryPreparer) openExistingDirectory(spec directorySpec) (directoryMetadata, error) {
	return preparer.walk(spec, false)
}

func (preparer unixDirectoryPreparer) walk(spec directorySpec, create bool) (directoryMetadata, error) {
	components, err := absolutePathComponents(spec.path)
	if err != nil {
		return directoryMetadata{}, err
	}
	currentFD, err := unix.Dup(preparer.rootFD)
	if err != nil {
		return directoryMetadata{}, fmt.Errorf("duplicate filesystem root descriptor: %w", err)
	}
	unix.CloseOnExec(currentFD)
	defer func() {
		_ = unix.Close(currentFD)
	}()

	currentPath := string(filepath.Separator)
	var metadata directoryMetadata
	for index, component := range components {
		last := index == len(components)-1
		childPath := filepath.Join(currentPath, component)
		childFD, err := preparer.openChildDirectory(currentFD, component, childPath, create)
		if err != nil {
			return directoryMetadata{}, err
		}
		metadata, err = metadataForFD(childFD)
		if err != nil {
			unix.Close(childFD)
			return directoryMetadata{}, fmt.Errorf("inspect directory component %q: %w", component, err)
		}
		if last {
			err = preparer.validateTarget(metadata, spec.kind)
		} else {
			err = preparer.validateAncestor(metadata)
		}
		if err != nil {
			unix.Close(childFD)
			return directoryMetadata{}, fmt.Errorf("directory component %q is unsafe: %w", component, err)
		}
		if preparer.hooks.afterDirectoryOpen != nil {
			if err := preparer.hooks.afterDirectoryOpen(childPath); err != nil {
				unix.Close(childFD)
				return directoryMetadata{}, err
			}
		}
		unix.Close(currentFD)
		currentFD = childFD
		currentPath = childPath
	}
	return metadata, nil
}

func (preparer unixDirectoryPreparer) openChildDirectory(parentFD int, name, path string, create bool) (int, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Openat(parentFD, name, flags, 0)
	if err == nil {
		return fd, nil
	}
	if !create || !errors.Is(err, unix.ENOENT) {
		return -1, diagnoseDirectoryOpen(parentFD, name, err)
	}
	if preparer.hooks.beforeMkdir != nil {
		if err := preparer.hooks.beforeMkdir(path); err != nil {
			return -1, err
		}
	}
	if err := unix.Mkdirat(parentFD, name, privateDirectoryMode); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, fmt.Errorf("create directory component %q: %w", name, err)
	}
	fd, err = unix.Openat(parentFD, name, flags, 0)
	if err != nil {
		return -1, diagnoseDirectoryOpen(parentFD, name, err)
	}
	return fd, nil
}

func absolutePathComponents(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		path == string(filepath.Separator) || strings.ContainsRune(path, '\x00') {
		return nil, fmt.Errorf("managed prepare path must be absolute, normalized, and non-root")
	}
	components := strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator))
	for _, component := range components {
		if component == "" || component == "." || component == ".." {
			return nil, fmt.Errorf("managed prepare path contains an invalid component")
		}
	}
	return components, nil
}

func metadataForFD(fd int) (directoryMetadata, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return directoryMetadata{}, err
	}
	return directoryMetadata{
		identity: directoryIdentity{device: uint64(stat.Dev), inode: uint64(stat.Ino)},
		mode:     uint32(stat.Mode),
		uid:      stat.Uid,
	}, nil
}

func (preparer unixDirectoryPreparer) validateAncestor(metadata directoryMetadata) error {
	if metadata.mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("must be a directory")
	}
	if metadata.uid != preparer.uid && metadata.uid != 0 {
		return fmt.Errorf("must be owned by the current user or root")
	}
	if metadata.mode&0o022 != 0 && metadata.mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("must not be writable by group or other users without the sticky bit")
	}
	return nil
}

func (preparer unixDirectoryPreparer) validateTarget(metadata directoryMetadata, kind directoryKind) error {
	if metadata.mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("must be a directory")
	}
	if metadata.uid != preparer.uid {
		return fmt.Errorf("must be owned by the current user")
	}
	permissions := metadata.mode & 0o777
	switch kind {
	case directoryPrivate:
		if permissions != privateDirectoryMode {
			return fmt.Errorf("must use mode 0700")
		}
	case directoryWorkspace:
		if permissions&0o700 != 0o700 || permissions&0o022 != 0 {
			return fmt.Errorf("must grant the owner rwx access and must not be writable by group or other users")
		}
	default:
		return fmt.Errorf("has an unsupported permission policy")
	}
	return nil
}

func diagnoseDirectoryOpen(parentFD int, name string, openErr error) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		switch uint32(stat.Mode) & unix.S_IFMT {
		case unix.S_IFLNK:
			return fmt.Errorf("directory component %q must not be a symbolic link", name)
		case unix.S_IFDIR:
			return fmt.Errorf("open directory component %q without following links: %w", name, openErr)
		default:
			return fmt.Errorf("directory component %q must be a directory", name)
		}
	}
	return fmt.Errorf("open directory component %q without following links: %w", name, openErr)
}
