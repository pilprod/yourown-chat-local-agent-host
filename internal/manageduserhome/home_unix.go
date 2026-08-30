//go:build darwin || linux

// Package manageduserhome resolves the current operating-system user's real
// home directory without trusting the ambient HOME environment.
package manageduserhome

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Current returns the verified home directory recorded for the process's
// effective operating-system user. It fails closed on identity, symlink,
// ownership, type, or writable-ancestry ambiguity.
func Current() (string, error) {
	return resolve(user.Current)
}

func resolve(lookup func() (*user.User, error)) (string, error) {
	if lookup == nil {
		return "", fmt.Errorf("current OS user lookup is unavailable")
	}
	account, err := lookup()
	if err != nil {
		return "", fmt.Errorf("resolve current OS user for managed Claude Keychain: %w", err)
	}
	if account == nil {
		return "", fmt.Errorf("resolve current OS user for managed Claude Keychain: lookup returned no account")
	}
	if account.Uid != strconv.Itoa(os.Geteuid()) {
		return "", fmt.Errorf("current OS user identity does not match the effective process user")
	}
	home := account.HomeDir
	if strings.TrimSpace(home) == "" || !filepath.IsAbs(home) || filepath.Clean(home) != home ||
		home == string(filepath.Separator) || strings.ContainsRune(home, '\x00') {
		return "", fmt.Errorf("current OS user home must be an absolute normalized non-root path")
	}
	linkInfo, err := os.Lstat(home)
	if err != nil {
		return "", fmt.Errorf("inspect current OS user home: %w", err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("current OS user home must not be a symbolic link")
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil || filepath.Clean(resolved) != home {
		return "", fmt.Errorf("current OS user home must not traverse symbolic links")
	}
	info, err := os.Stat(home)
	if err != nil {
		return "", fmt.Errorf("inspect current OS user home: %w", err)
	}
	if !info.IsDir() || !ownedByUID(info, uint32(os.Geteuid())) || info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("current OS user home has unsafe type, ownership, or permissions")
	}
	for current := filepath.Dir(home); ; current = filepath.Dir(current) {
		parent, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("inspect current OS user home ancestry: %w", err)
		}
		if parent.Mode()&os.ModeSymlink != 0 || !parent.IsDir() || !ownedByCurrentUserOrRoot(parent) ||
			(parent.Mode().Perm()&0o022 != 0 && parent.Mode()&os.ModeSticky == 0) {
			return "", fmt.Errorf("current OS user home ancestry has unsafe type, ownership, or permissions")
		}
		next := filepath.Dir(current)
		if next == current {
			break
		}
	}
	return home, nil
}

func ownedByUID(info os.FileInfo, uid uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uid
}

func ownedByCurrentUserOrRoot(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == uint32(os.Geteuid()) || stat.Uid == 0)
}
