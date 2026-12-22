package safehttp

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestInternal(t *testing.T) {
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "172.18.0.2": true, "192.168.1.1": true,
		"169.254.169.254": true, "100.64.0.1": true, "0.0.0.0": true, "224.0.0.1": true,
		"255.255.255.255": true, "::1": true, "fd00::1": true, "fe80::1": true,
		"::ffff:127.0.0.1": true, "64:ff9b::7f00:1": true,
		"93.184.216.34": false, "2606:2800:220:1::1": false,
	} {
		if got := Internal(net.ParseIP(ip)); got != want {
			t.Errorf("Internal(%s) = %v, want %v", ip, got, want)
		}
	}
	if !Internal(nil) {
		t.Error("an unparseable address must count as internal")
	}
}

// The check applies to the address dialled, so a public-looking name that
// resolves to an internal address is refused as well.
func TestClientRefusesInternalAddresses(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	for _, u := range []string{srv.URL, "http://localhost:" + port} {
		if _, err := Client(2 * time.Second).Get(u); !errors.Is(err, ErrInternal) {
			t.Errorf("GET %s: err = %v, want ErrInternal", u, err)
		}
	}
	if hit {
		t.Error("the internal server was reached")
	}
}
