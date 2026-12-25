package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSlowRequestBodyTimesOut: a client that sends its headers and then only
// part of its body (slowloris) gets 408 once BodyReadTimeout passes, and the
// provider is never called.
func TestSlowRequestBodyTimesOut(t *testing.T) {
	var called atomic.Bool
	proxyURL, _ := newTestProxyWithOptions(t, func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		_, _ = io.WriteString(w, fakeAnswer)
	}, Options{BodyReadTimeout: 200 * time.Millisecond})

	conn, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Promise 1000 bytes of body, send 9, then go quiet.
	start := time.Now()
	_, err = io.WriteString(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: proxy\r\n"+
		"Content-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"model\":")
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to a slow body (want 408): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Errorf("status = %d, want 408", resp.StatusCode)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("answered after %s, want about 200ms", took)
	}
	if called.Load() {
		t.Error("the provider was called for a request whose body never arrived")
	}
}

// TestLongCallOutlivesBodyReadTimeout: the body deadline ends once the body is
// read. A provider that takes longer than BodyReadTimeout to answer still
// gets through (a deadline left in place would cancel the call).
func TestLongCallOutlivesBodyReadTimeout(t *testing.T) {
	proxyURL, _ := newTestProxyWithOptions(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(600 * time.Millisecond) // 6× the body timeout
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fakeAnswer)
	}, Options{BodyReadTimeout: 100 * time.Millisecond})

	status, body := postChat(t, proxyURL, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", status, body)
	}
}
