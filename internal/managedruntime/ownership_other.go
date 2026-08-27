//go:build !darwin && !linux

package managedruntime

import "os"

// File ownership is not exposed through a uniform os.FileInfo contract on the
// remaining targets, so managed launch fails closed until a platform-specific
// ownership implementation is added.
func directoryOwnedByCurrentUser(os.FileInfo) bool { return false }

func fileOwnedByTrustedUser(os.FileInfo) bool { return false }

func fileOwnedByCurrentUser(os.FileInfo) bool { return false }
