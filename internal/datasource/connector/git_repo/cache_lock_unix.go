//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package git_repo

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

// A directory lock covers the quota calculation, publication and the borrowed tree.
func lockRoot(ctx context.Context, root string) (*os.File, error) {
	if err := checkRoot(root); err != nil {
		return nil, err
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			dir.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	dir.Close()
	return nil, ctx.Err()
}
