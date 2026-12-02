package spotifydefault

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Barben360/spotify-tools/app/services/logger"
	"go.uber.org/zap"
)

// retryPolicy bounds the retries of a single Spotify call on transient
// failures: network errors and timeouts, 429 and 5xx answers.
type retryPolicy struct {
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration
	// A 429 asking to wait longer than this is not retried: the next run
	// will try again.
	maxRetryAfter time.Duration
}

var defaultRetryPolicy = retryPolicy{
	maxAttempts:   5,
	baseDelay:     time.Second,
	maxDelay:      30 * time.Second,
	maxRetryAfter: 2 * time.Minute,
}

// callKind says whether repeating a call after an ambiguous failure (no
// answer, or a 5xx: Spotify may have applied it) is harmless.
type callKind int

const (
	// idempotent calls (reads, replacing a value, moving an item) are
	// retried on every transient failure.
	idempotent callKind = iota
	// nonIdempotent calls (appending items) are retried only on 429, which
	// Spotify answers without applying the call: a retry after a timeout
	// could add the items twice. The next run adds what is missing.
	nonIdempotent
)

// retryDelay tells whether the failed attempt number attempt (from 1) is
// worth retrying, and after how long.
func (p retryPolicy) retryDelay(ctx context.Context, kind callKind, attempt int, resp *http.Response, err error) (time.Duration, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	if isNetworkError(err) {
		// Connection refused or reset, DNS failure, timeout, body cut short.
		return p.backoff(attempt), kind == idempotent
	}
	if resp == nil {
		// Anything else without an answer is a local bug: not retried.
		return 0, false
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		if d, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
			if d > p.maxRetryAfter {
				return 0, false
			}
			return d, true
		}
		return p.backoff(attempt), true
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return p.backoff(attempt), kind == idempotent
	}
	return 0, false
}

func isNetworkError(err error) bool {
	var urlErr *url.Error
	var netErr net.Error
	return errors.As(err, &urlErr) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
}

// backoff doubles from baseDelay up to maxDelay, with jitter on the upper half
// so that retries do not land in lockstep.
func (p retryPolicy) backoff(attempt int) time.Duration {
	d := p.baseDelay
	for i := 1; i < attempt && d < p.maxDelay; i++ {
		d *= 2
	}
	d = min(d, p.maxDelay)
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + rand.N(half+1)
}

// parseRetryAfter reads a Retry-After header in seconds (the form Spotify
// sends).
func parseRetryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs < 0 {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// doWithRetry runs call until it succeeds, fails for good or the policy gives
// up. call must build a new request each time.
func (s *Spotify) doWithRetry(ctx context.Context, kind callKind, call func(ctx context.Context) (*http.Response, error)) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := call(ctx)
		if err == nil {
			return resp, nil
		}
		if attempt >= s.retry.maxAttempts {
			return resp, err
		}
		delay, ok := s.retry.retryDelay(ctx, kind, attempt, resp, err)
		if !ok {
			return resp, err
		}
		logger.FromContext(ctx).Warn("transient Spotify error, retrying",
			zap.Int("attempt", attempt),
			zap.Int("max_attempts", s.retry.maxAttempts),
			zap.Duration("delay", delay),
			zap.Error(err),
		)
		if sleepErr := s.sleep(ctx, delay); sleepErr != nil {
			return resp, err
		}
	}
}
