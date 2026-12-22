package ingest

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/appmire/charging/internal/httperr"
)

// fetchRetryDelays is how long to wait before each retry of a failed feed
// fetch. Variable so tests can shorten it.
var fetchRetryDelays = []time.Duration{20 * time.Second, 90 * time.Second}

// transientFetch reports whether a feed fetch failed in a way that is worth
// retrying shortly: the publisher was briefly unavailable or rate-limited us,
// or the download was cut off. Measured over a week: MOBI.E answered 500 or a
// truncated XML on 17% of polls, DOT-NL's gzip was cut short 11 times, and
// EnergyVision's HTTP/2 server sent GOAWAY 32 times — each a lost pass that a
// retry a minute later would have saved.
func transientFetch(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errPartialSnapshot) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"unexpected EOF", "GOAWAY", "connection reset", "timeout", "TLS handshake", "EOF"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return transientStatus.MatchString(msg)
}

// transientStatus matches the "http NNN" the fetchers put in their errors, for
// 408, 425, 429 and every 5xx.
var transientStatus = regexp.MustCompile(`\bhttp (408|425|429|5\d\d)\b`)

// withFetchRetry runs fetch, retrying transient failures after
// fetchRetryDelays. It stops early when ctx is cancelled. The result is the
// last attempt's.
func withFetchRetry[T any](ctx context.Context, e *Engine, cpoID, kind string, fetch func() (T, error)) (T, error) {
	v, err := fetch()
	for i, d := range fetchRetryDelays {
		if !transientFetch(err) {
			break
		}
		e.Log.Warn("feed fetch failed, retrying", "cpo", cpoID, "kind", kind, "attempt", i+2, "in", d, "err", httperr.Redact(err))
		select {
		case <-ctx.Done():
			return v, err
		case <-time.After(d):
		}
		v, err = fetch()
	}
	return v, err
}
