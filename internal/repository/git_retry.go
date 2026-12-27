package repository

import (
	"context"
	"errors"
	"io"
	"net/url"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/wnarutou/gitrieve/internal/ui"
)

const gitEOFRetries = 3

var errCloneCleanup = errors.New("failed clone cleanup")

func isGitEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func retryableGitEOF(err error) bool {
	if preventsGitEOFRetry(err) {
		return false
	}
	if isGitEOF(err) {
		return true
	}
	// go-git v5.16 wraps failures from http.Client.Do in an UnexpectedError
	// without Unwrap. Inspect only the typed HTTP error, not its printed text
	// or other UnexpectedError payloads such as HTTP status errors.
	var unexpected *plumbing.UnexpectedError
	if !errors.As(err, &unexpected) || unexpected == nil {
		return false
	}
	request, ok := unexpected.Err.(*url.Error)
	return ok && request != nil && isGitEOF(request) && !preventsGitEOFRetry(request)
}

// Joined errors can include an EOF alongside a local recovery failure.
// Neither a retry nor another transport is safe until that failure is resolved.
func preventsGitEOFRetry(err error) bool {
	return errors.Is(err, errCloneCleanup) || errors.Is(err, errManagedIndexRecovery) ||
		errors.Is(err, errManagedWorktreeRecovery) || errors.Is(err, errPackCleanup) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		gitAccountError(err) || errors.Is(err, transport.ErrEmptyRemoteRepository)
}

func retryGitEOF(ctx context.Context, operation string, run func() error) error {
	return retryGitEOFUntil(ctx, operation, run, nil)
}

func retryGitEOFUntil(ctx context.Context, operation string, run func() error, stop func() bool) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryableGitEOF(err) || (stop != nil && stop()) || attempt == gitEOFRetries {
			return err
		}
		delay := time.Second << attempt
		// Do not include the raw error/URL, which could contain credentials.
		ui.Printf("Git %s interrupted by EOF; retry %d/%d in %s", operation, attempt+1, gitEOFRetries, delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
