package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestQueryDeadline(t *testing.T) {
	var got map[string]bool = map[string]bool{}
	h := queryDeadline(time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, ok := r.Context().Deadline()
		got[r.Method+" "+r.URL.Path] = ok
	}))
	cases := map[string]bool{
		"GET /chargers/along-route": true,
		"GET /chargers":             true,
		"GET /chargers/42/live":     true,
		"POST /chargers/42/reports": false,
		"GET /export/index.json":    false,
		"GET /chargersx":            false,
	}
	for k := range cases {
		var m, p string
		for i := range k {
			if k[i] == ' ' {
				m, p = k[:i], k[i+1:]
				break
			}
		}
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(m, p, nil))
	}
	for k, want := range cases {
		if got[k] != want {
			t.Errorf("%s: deadline=%v, want %v", k, got[k], want)
		}
	}
}
