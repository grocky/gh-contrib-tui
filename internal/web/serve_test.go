package web_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/grocky/gh-contrib-tui/internal/web"
)

func TestListenAndServe_ServesUntilCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ready := make(chan string, 1)
	done := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hello") })
	go func() { done <- web.ListenAndServe(ctx, "127.0.0.1:0", handler, func(url string) { ready <- url }) }()

	var url string
	select {
	case url = <-ready:
	case err := <-done:
		t.Fatalf("ListenAndServe returned before it was ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("ListenAndServe never reported ready")
	}
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("ready URL = %q, want a loopback http URL", url)
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "hello" {
		t.Errorf("GET %s = %q, want hello", url, body)
	}

	// A request naming some other host is refused, whatever port it reached.
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	req.Host = "rebound.example.com"
	res, err = http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("GET with foreign host: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("foreign host = %d, want %d", res.StatusCode, http.StatusMisdirectedRequest)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("ListenAndServe after cancel = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ListenAndServe did not stop when cancelled")
	}
}
