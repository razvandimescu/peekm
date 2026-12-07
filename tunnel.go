package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/rancher/remotedialer"
)

const relayHost = "share.peekm.dev"

var relayURL = "wss://" + relayHost

type tunnelRequestKey struct{}

func serveTunnelShare(ctx context.Context, token string) (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	srv := &http.Server{
		Handler:     tunnelShareHandler(token),
		ReadTimeout: 15 * time.Second,
		IdleTimeout: 60 * time.Second,
	}
	go srv.Serve(ln)
	context.AfterFunc(ctx, func() { srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func tunnelShareHandler(token string) http.Handler {
	mux := http.NewServeMux()
	shared := withRecovery(serveSharedFile)
	mux.HandleFunc("/s/"+token, shared)
	mux.HandleFunc("/s/"+token+"/", shared)
	return withGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tunnelRequestKey{}, true)))
	}))
}

// startTunnel connects to the relay and serves requests through the tunnel.
// Blocks until ctx is cancelled. Uses exponential backoff on reconnect.
func startTunnel(ctx context.Context, token string, localPort int) {
	headers := http.Header{
		"X-Token":         []string{token},
		"X-Port":          []string{fmt.Sprintf("%d", localPort)},
		"X-Tunnel-Secret": []string{randomHex(32)},
	}

	localAddr := fmt.Sprintf("127.0.0.1:%d", localPort)
	backoff := time.Second

	for {
		err := remotedialer.ClientConnect(ctx, relayURL+"/tunnel", headers, nil,
			func(_, addr string) bool {
				return addr == localAddr || addr == fmt.Sprintf("localhost:%d", localPort)
			},
			nil,
		)
		if ctx.Err() != nil {
			return
		}
		log.Printf("Tunnel disconnected: %v, reconnecting in %v...", err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}
