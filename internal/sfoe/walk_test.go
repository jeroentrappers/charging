package sfoe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type arrival struct {
	at   time.Time // when the server received it
	json string
}

// statusServer selects by arrival time, as the real endpoint does.
func statusServer(t *testing.T, recs []arrival) *Feed {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/locations") {
			w.Header().Set("X-Total-Count", "1")
			fmt.Fprint(w, `{"data":[{"id":"1","party_id":"P","evses":[{"uid":"late","connectors":[{"id":"1"}]}]}]}`)
			return
		}
		from, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("date_from"))
		if err != nil {
			t.Error(err)
		}
		var out []string
		for _, a := range recs {
			if !a.at.Before(from) && len(out) < statusLimit {
				out = append(out, a.json)
			}
		}
		fmt.Fprint(w, `{"data":[`+strings.Join(out, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, srv.Client())
}

func lateStatus(t *testing.T, f *Feed) string {
	t.Helper()
	conns, err := f.Availability(context.Background(), "ch")
	if err != nil || len(conns) != 1 {
		t.Fatalf("conns = %+v, err = %v", conns, err)
	}
	return conns[0].EVSEStatus
}

// One operator clock running ahead must not make the walk skip what arrived
// between now and then, nor pin that EVSE's status.
func TestStatusWalk_FutureTimestamp(t *testing.T) {
	base := time.Now().UTC().Add(-time.Hour)
	var recs []arrival
	for i := 0; i < statusLimit; i++ {
		at := base.Add(time.Duration(i) * time.Millisecond)
		stamp, uid := at, fmt.Sprint("u", i)
		if i == 7 {
			stamp, uid = at.AddDate(1, 0, 0), "late"
		}
		recs = append(recs, arrival{at, statusRecJSON("P", uid, "AVAILABLE", stamp.Format(time.RFC3339Nano))})
	}
	at := base.Add(10 * time.Minute)
	recs = append(recs, arrival{at, statusRecJSON("P", "u1", "CHARGING", at.Format(time.RFC3339))})
	f := statusServer(t, recs)
	lateStatus(t, f)
	if got := f.status["P|u1"].Status; got != "CHARGING" {
		t.Errorf("record after the future one = %q, want CHARGING", got)
	}
	if rec := f.status["P|late"]; rec.LastUpdated.After(time.Now()) {
		t.Errorf("future timestamp kept: %v", rec.LastUpdated)
	}
}

// A full page of old timestamps (an operator resending) is stepped over.
func TestStatusWalk_PageWithoutProgress(t *testing.T) {
	now := time.Now().UTC()
	var recs []arrival
	for i := 0; i < statusLimit; i++ {
		recs = append(recs, arrival{now.Add(-119 * time.Second), statusRecJSON("P", fmt.Sprint("u", i), "AVAILABLE", "2024-01-01T00:00:00")})
	}
	recs = append(recs, arrival{now.Add(-30 * time.Second), statusRecJSON("P", "late", "AVAILABLE", now.Add(-30*time.Second).Format(time.RFC3339))})
	f := statusServer(t, recs)
	f.bootstrap, f.since = true, now
	if got := lateStatus(t, f); got != "AVAILABLE" {
		t.Errorf("record after the resent page = %q, want AVAILABLE", got)
	}
}

func TestFetchAll_EmptyPageBeforeTotalIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "3")
		if r.URL.Query().Get("offset") != "0" {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"1"}]}`)
	}))
	defer srv.Close()
	if _, err := New(srv.URL, srv.Client()).Availability(context.Background(), "ch"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v, want ErrUnexpectedEOF", err)
	}
}
