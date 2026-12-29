package paths

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

const flockPollInterval = 10 * time.Millisecond

// FlockFile applies how to fd, retrying interrupted syscalls.
func FlockFile(fd, how int) error {
	return flockRetry(nil, syscall.Flock, fd, how)
}

func flockRetry(ctx context.Context, flock func(int, int) error, fd, how int) error {
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		err := flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func flockContended(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

// FlockContext applies how to fd, polling a contended lock until acquired or
// ctx is canceled. An explicit LOCK_NB or a non-cancellable context uses FlockFile.
func FlockContext(ctx context.Context, fd, how int) error {
	if ctx == nil || ctx.Done() == nil || how&syscall.LOCK_NB != 0 {
		return FlockFile(fd, how)
	}
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for {
		err := flockRetry(ctx, syscall.Flock, fd, how|syscall.LOCK_NB)
		if !flockContended(err) {
			return err
		}
		if tick == nil {
			tick = time.NewTicker(flockPollInterval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// OpenLockedFile opens path (creating it with mode 0600) and applies how.
// The caller owns the returned file and releases the lock by closing it.
func OpenLockedFile(path string, flags, how int) (*os.File, error) {
	return OpenLockedFileContext(nil, path, flags, how)
}

// OpenLockedFileContext is OpenLockedFile with a cancellable lock wait.
func OpenLockedFileContext(ctx context.Context, path string, flags, how int) (*os.File, error) {
	f, err := OpenRegularFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	if err := FlockContext(ctx, int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
