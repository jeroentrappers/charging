package httperr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestRedactRequestError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()
	for name, u := range map[string]string{
		"path token":  srv.URL + "/export/pool/SECRET",
		"query token": srv.URL + "/feed?token=SECRET",
	} {
		_, err := (&http.Client{Timeout: 20 * time.Millisecond}).Get(u)
		if err == nil || !strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("%s: precondition: %v", name, err)
		}
		got := Redact(fmt.Errorf("feed x: %w", err))
		if strings.Contains(got.Error(), "SECRET") {
			t.Errorf("%s: token still in %q", name, got)
		}
		if !strings.HasPrefix(got.Error(), "feed x: ") || !strings.Contains(got.Error(), "deadline exceeded") {
			t.Errorf("%s: cause lost: %q", name, got)
		}
		if !errors.Is(got, context.DeadlineExceeded) {
			t.Errorf("%s: errors.Is(DeadlineExceeded) lost", name)
		}
		var ue *url.Error
		if !errors.As(got, &ue) {
			t.Errorf("%s: errors.As lost", name)
		}
	}
}

func TestRedactKeepsRetryTexts(t *testing.T) {
	for _, cause := range []error{io.ErrUnexpectedEOF, io.EOF, errors.New("read: connection reset by peer"), errors.New("i/o timeout")} {
		got := Redact(fmt.Errorf("a: %w", &url.Error{Op: "Get", URL: "https://h/SECRET", Err: cause}))
		if got.Error() != "a: "+cause.Error() || !errors.Is(got, cause) {
			t.Errorf("got %q", got)
		}
	}
}

func TestRedactText(t *testing.T) {
	cases := map[string]string{
		"no link on https://h.example/a/SECRET?x=1 today": "no link on https://h.example/… today",
		`Get "https://u:SECRET@h.example/a": refused`:     `Get "https://h.example/…": refused`,
		"http 503: busy":            "http 503: busy",
		"see https://h.example now": "see https://h.example now",
	}
	for in, want := range cases {
		if got := Redact(errors.New(in)).Error(); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
	joined := Redact(errors.Join(errors.New("one"), &url.Error{Op: "Get", URL: "x://SECRET", Err: io.EOF}))
	if joined.Error() != "one\nEOF" {
		t.Errorf("joined = %q", joined)
	}
	if Redact(nil) != nil {
		t.Error("Redact(nil) != nil")
	}
	plain := errors.New("http 500")
	if Redact(plain) != plain {
		t.Error("an error without a URL must be returned unchanged")
	}
}
