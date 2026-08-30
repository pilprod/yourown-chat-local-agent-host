//go:build !darwin && !linux

package managedproviderlogin

import "os"

// Managed provider login fails closed until the target exposes a reviewed file
// ownership implementation.
func fileOwnedByCurrentUser(os.FileInfo) bool { return false }
func fileOwnedByTrustedUser(os.FileInfo) bool { return false }

func fileLinkCountOne(os.FileInfo) bool { return false }
