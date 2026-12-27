//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package git_repo

import (
	"context"
	"errors"
	"os"
)

func lockRoot(context.Context, string) (*os.File, error) {
	return nil, errors.New("git cache directory locking unavailable")
}
