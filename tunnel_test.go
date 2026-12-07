package main

import (
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rancher/remotedialer"
)

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func startTestTunnel(t *testing.T) (token string, registration http.Header, relay *remotedialer.Server) {
	file := filepath.Join(t.TempDir(), "doc.md")
	mustWrite(t, file, "# Tunnel doc\n")
	prevStore, prevPort, prevRelay := globalShareStore, *port, relayURL
	t.Cleanup(func() { globalShareStore, *port, relayURL = prevStore, prevPort, prevRelay })
	globalShareStore = newShareStore()
	token = globalShareStore.create(file, time.Hour).Token

	mainServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(mainServer.Close)
	*port = mainServer.Listener.Addr().(*net.TCPAddr).Port

	registrations := make(chan http.Header, 1)
	relay = remotedialer.New(func(r *http.Request) (string, bool, error) {
		registrations <- r.Header.Clone()
		return r.Header.Get("X-Token"), true, nil
	}, remotedialer.DefaultErrorWriter)
	relayServer := httptest.NewServer(relay)
	t.Cleanup(relayServer.Close)
	relayURL = "ws" + strings.TrimPrefix(relayServer.URL, "http")

	if err := globalShareStore.startTunnelForToken(token); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { globalShareStore.revoke(token) })
	select {
	case registration = <-registrations:
	case <-time.After(5 * time.Second):
		t.Fatal("tunnel never registered with the relay")
	}
	waitFor(t, "the relay's tunnel session", func() bool { return relay.HasSession(token) })
	return token, registration, relay
}

func TestTunnelReachesOnlyItsShare(t *testing.T) {
	token, reg, relay := startTestTunnel(t)
	if secret, err := hex.DecodeString(reg.Get("X-Tunnel-Secret")); err != nil || len(secret) != 32 {
		t.Errorf("X-Tunnel-Secret = %q, want 32 random bytes in hex", reg.Get("X-Tunnel-Secret"))
	}

	client := &http.Client{
		Transport:     &http.Transport{DialContext: relay.Dialer(token)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	send := func(method, url string) (int, string) {
		req, _ := http.NewRequest(method, url, strings.NewReader("{}"))
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	shareHost := "http://localhost:" + reg.Get("X-Port")

	status, body := send(http.MethodGet, shareHost+"/s/"+token)
	if status != http.StatusOK || !strings.Contains(body, "Tunnel doc") {
		t.Fatalf("shared view through tunnel: %d %.200q", status, body)
	}
	if strings.Contains(body, "new EventSource") {
		t.Error("shared view through tunnel opens /events; the request was not marked as a tunnel request")
	}

	blocked := []struct{ method, path string }{
		{http.MethodGet, "/raw/doc.md"},
		{http.MethodGet, "/transcript"},
		{http.MethodGet, "/memory"},
		{http.MethodPost, "/save"},
		{http.MethodGet, "/s/" + strings.Repeat("0", 32)},
	}
	for _, b := range blocked {
		if status, _ := send(b.method, shareHost+b.path); status != http.StatusNotFound && status != http.StatusForbidden {
			t.Errorf("%s %s through tunnel: status %d, want 404 or 403", b.method, b.path, status)
		}
	}
	if status, _ := send(http.MethodGet, fmt.Sprintf("http://localhost:%d/raw/doc.md", *port)); status != 0 {
		t.Errorf("tunnel dialled the main port: status %d", status)
	}

	globalShareStore.revoke(token)
	waitFor(t, "the share listener to close after revoke", func() bool {
		conn, err := net.Dial("tcp", "127.0.0.1:"+reg.Get("X-Port"))
		if err == nil {
			conn.Close()
		}
		return err != nil
	})
}
