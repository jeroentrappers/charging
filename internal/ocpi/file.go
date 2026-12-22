package ocpi

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/appmire/charging/internal/httperr"
)

// StatusError is an HTTP answer other than 200.
type StatusError struct {
	Code int
	Body string // the start of the body
}

func (e *StatusError) Error() string { return fmt.Sprintf("http %d: %s", e.Code, e.Body) }

// maxFileBytes bounds the (decompressed) size of a static file.
const maxFileBytes = 1 << 30

// FetchArray retrieves an OCPI module published as a static JSON file. Some NAP
// publishers (e.g. Road) expose a bare top-level array rather than the paginated
// {data:[...]} envelope, so this accepts either form. token is optional.
func FetchArray[T any](ctx context.Context, url, token string) ([]T, error) {
	var out []T
	err := StreamArray(ctx, url, token, func(v T) { out = append(out, v) })
	if err != nil {
		return nil, err
	}
	return out, nil
}

// StreamArray is FetchArray handing over one record at a time, so that neither
// the file nor the decoded list is ever held in memory (NL DOT-NL is ~150 MB of
// JSON, read every few minutes). Records already handed over must be discarded
// when it returns an error.
func StreamArray[T any](ctx context.Context, url, token string, each func(T)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return httperr.Redact(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Token "+token)
	}
	req.Header.Set("Accept", "application/json")

	// The timeout includes the decoding, which runs while the body arrives.
	resp, err := (&http.Client{Timeout: 300 * time.Second}).Do(req)
	if err != nil {
		return httperr.Redact(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return &StatusError{Code: resp.StatusCode, Body: snippet(head)}
	}
	// Transparently decompress gzip-published files (e.g. NL DOT-NL .json.gz),
	// detected by the gzip magic bytes rather than the URL/headers.
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	var r io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("gunzip: %w", err)
		}
		defer zr.Close()
		r = zr
	}
	return httperr.Redact(decodeArray(io.LimitReader(r, maxFileBytes), each))
}

// decodeArray reads a bare JSON array, or the "data" array of an envelope. The
// document must be complete: a truncated one is an error.
func decodeArray[T any](r io.Reader, each func(T)) error {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("decode: %w", unexpectedEOF(err))
	}
	switch tok {
	case json.Delim('['):
		if err := decodeElements(dec, each); err != nil {
			return fmt.Errorf("decode array: %w", unexpectedEOF(err))
		}
	case json.Delim('{'):
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return fmt.Errorf("decode envelope: %w", unexpectedEOF(err))
			}
			if key == "data" {
				var open json.Token
				if open, err = dec.Token(); err == nil && open == json.Delim('[') {
					err = decodeElements(dec, each)
				} else if err == nil && open != nil { // null is an empty list
					err = fmt.Errorf("data is not an array")
				}
			} else {
				var skip json.RawMessage
				err = dec.Decode(&skip)
			}
			if err != nil {
				return fmt.Errorf("decode envelope: %w", unexpectedEOF(err))
			}
		}
		if _, err := dec.Token(); err != nil {
			return fmt.Errorf("decode envelope: %w", unexpectedEOF(err))
		}
	default:
		return fmt.Errorf("decode: neither an array nor an object")
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("data after the end of the document")
		}
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// decodeElements reads array elements up to and including the closing bracket.
func decodeElements[T any](dec *json.Decoder, each func(T)) error {
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		v, err := Unmarshal[T](raw)
		if err != nil {
			return err
		}
		each(v)
	}
	_, err := dec.Token()
	return err
}

func unexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
