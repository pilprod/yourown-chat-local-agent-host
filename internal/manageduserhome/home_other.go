//go:build !darwin && !linux

// Package manageduserhome resolves the current operating-system user's real
// home directory without trusting the ambient HOME environment.
package manageduserhome

import "fmt"

// Current fails closed until the target has a reviewed identity and ownership
// implementation. Callers currently use this only for Darwin Claude runtimes.
func Current() (string, error) {
	return "", fmt.Errorf("verified current OS user home is unavailable on this platform")
}
