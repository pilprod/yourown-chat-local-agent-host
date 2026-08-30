//go:build !darwin && !linux

package managedprepare

import (
	"context"
	"fmt"
	"runtime"
)

func prepareDirectories(context.Context, []directorySpec, filesystemHooks) error {
	return fmt.Errorf("managed prepare secure directory creation is unsupported on %s", runtime.GOOS)
}
