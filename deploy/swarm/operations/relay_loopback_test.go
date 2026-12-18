package operations

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestObserverLoopbackRelayActuallyDropsAndRecoversConnections(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "fixture") }))
	defer s.Close()
	relay, err := NewLoopbackRelay(strings.TrimPrefix(s.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	call := func() error {
		r, err := client.Get("http://" + relay.Address())
		if err != nil {
			return err
		}
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		if err == nil && string(data) != "fixture" {
			t.Fatal("relay changed bytes")
		}
		return err
	}
	if call() != nil {
		t.Fatal("healthy relay failed")
	}
	relay.SetAvailable(false)
	if call() == nil {
		t.Fatal("cut path still worked")
	}
	direct, err := client.Get(s.URL)
	if err != nil {
		t.Fatal("target was changed")
	}
	direct.Body.Close()
	relay.SetAvailable(true)
	if call() != nil {
		t.Fatal("recovery failed")
	}
}
func TestObserverLoopbackRelayRefusesForeignNetworkOrDNS(t *testing.T) {
	for _, target := range []string{"example.com:80", "0.0.0.0:3000", "192.0.2.1:3000", "127.0.0.1:0", "127.0.0.1:65536", "unix:///var/run/docker.sock"} {
		if r, err := NewLoopbackRelay(target); err == nil {
			r.Close()
			t.Fatal("unsafe target accepted")
		}
	}
}
