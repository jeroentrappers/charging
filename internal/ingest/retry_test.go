package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestTransientFetch(t *testing.T) {
	yes := []error{
		errors.New("afir status pt-mobie: http 500"),
		errors.New("full pass indigo: datex http 429"),
		errors.New("datex http 502"),
		fmt.Errorf("gunzip read: %w", io.ErrUnexpectedEOF),
		errors.New("parse afir status: decode afir status: XML syntax error on line 39000: unexpected EOF"),
		errors.New("http2: server sent GOAWAY and closed the connection"),
	}
	no := []error{
		nil,
		errors.New("http 404"),
		errors.New("http 401: unauthorized"),
		errors.New("decode: invalid character 'x'"),
		context.Canceled,
		errors.New("http 5000 widgets"),
	}
	for _, err := range yes {
		if !transientFetch(err) {
			t.Errorf("transientFetch(%v) = false, want true", err)
		}
	}
	for _, err := range no {
		if transientFetch(err) {
			t.Errorf("transientFetch(%v) = true, want false", err)
		}
	}
}

func TestWithFetchRetry(t *testing.T) {
	old := fetchRetryDelays
	fetchRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { fetchRetryDelays = old }()
	e := &Engine{Log: slog.New(slog.DiscardHandler)}

	calls := 0
	v, err := withFetchRetry(context.Background(), e, "x", "price", func() (int, error) {
		calls++
		if calls < 3 {
			return 0, errors.New("http 503")
		}
		return 42, nil
	})
	if err != nil || v != 42 || calls != 3 {
		t.Fatalf("got (%v, %v) after %d calls, want (42, nil) after 3", v, err, calls)
	}

	calls = 0
	_, err = withFetchRetry(context.Background(), e, "x", "price", func() (int, error) {
		calls++
		return 0, errors.New("http 404")
	})
	if err == nil || calls != 1 {
		t.Fatalf("a permanent error was retried: %d calls", calls)
	}
}
