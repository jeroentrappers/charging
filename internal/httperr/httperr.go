// Package httperr keeps request URLs out of error messages. Some feeds carry
// their credential in the URL (a ?token= parameter, or a path segment), and
// net/http puts the whole URL in the error of every failed request, from where
// it reaches the logs, ingest_run.error and the public status page.
package httperr

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Redact returns err with a message that names no more of a URL than its scheme
// and host. The message of a *url.Error is reduced to that of the error it
// wraps ("context deadline exceeded", "unexpected EOF", ...); any other URL in
// the text loses its path, query and user info. errors.Is and errors.As keep
// working on the result. An error that needs no change, nil included, is
// returned as is.
func Redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	red := bareURL.ReplaceAllString(stripURLErrors(err, msg), "$1$2/…")
	if red == msg {
		return err
	}
	return &redacted{msg: red, err: err}
}

// bareURL matches a URL that says more than its host: 1 = scheme, 2 = host.
var bareURL = regexp.MustCompile(`(https?://)(?:[^/\s"'@]*@)?([^/\s"'?#@]+)[/?#][^\s"']*`)

// stripURLErrors replaces, in msg, the text of every *url.Error in err's tree
// by the text of its cause.
func stripURLErrors(err error, msg string) string {
	if ue, ok := err.(*url.Error); ok && ue.Err != nil {
		msg = strings.ReplaceAll(msg, ue.Error(), ue.Err.Error())
	}
	switch x := err.(type) {
	case interface{ Unwrap() error }:
		if in := x.Unwrap(); in != nil {
			return stripURLErrors(in, msg)
		}
	case interface{ Unwrap() []error }:
		for _, in := range x.Unwrap() {
			msg = stripURLErrors(in, msg)
		}
	}
	return msg
}

type redacted struct {
	msg string
	err error
}

func (r *redacted) Error() string { return r.msg }

// Is and As look through to the original error. There is no Unwrap: walking the
// chain and printing a link of it would show the URL again.
func (r *redacted) Is(target error) bool { return errors.Is(r.err, target) }
func (r *redacted) As(target any) bool   { return errors.As(r.err, target) }
