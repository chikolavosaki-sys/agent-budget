package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCut(t *testing.T) {
	const answer = "Hello from fakellm! This is a pretend answer." // 45 characters, 11 tokens
	tests := []struct {
		name       string
		req        chatRequest
		wantLen    int
		wantFinish string
	}{
		{name: "no cap", req: chatRequest{}, wantLen: 45, wantFinish: "stop"},
		{name: "cap above the answer", req: chatRequest{MaxTokens: 100}, wantLen: 45, wantFinish: "stop"},
		{name: "max_tokens cuts", req: chatRequest{MaxTokens: 3}, wantLen: 12, wantFinish: "length"},
		{name: "max_completion_tokens wins", req: chatRequest{MaxTokens: 100, MaxCompletionTokens: 2}, wantLen: 8, wantFinish: "length"},
		{name: "negative is no cap", req: chatRequest{MaxTokens: -1}, wantLen: 45, wantFinish: "stop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, finish := cut(answer, tt.req.maxTokens())
			if len(got) != tt.wantLen || finish != tt.wantFinish {
				t.Errorf("cut = %q (%d chars), %q; want %d chars, %q", got, len(got), finish, tt.wantLen, tt.wantFinish)
			}
		})
	}
}

func TestFakeDelay(t *testing.T) {
	body := `{"model":"m","messages":[{"content":"hi"}]}`
	for _, tt := range []struct {
		header  string
		atLeast time.Duration
	}{
		{"", 0},
		{"not-a-duration", 0},
		{"300ms", 300 * time.Millisecond},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		if tt.header != "" {
			req.Header.Set("X-Fake-Delay", tt.header)
		}
		rec := httptest.NewRecorder()
		start := time.Now()
		handleChat(rec, req)
		took := time.Since(start)
		if rec.Code != http.StatusOK {
			t.Errorf("X-Fake-Delay %q: status %d, want 200", tt.header, rec.Code)
		}
		if took < tt.atLeast || (tt.atLeast == 0 && took > 200*time.Millisecond) {
			t.Errorf("X-Fake-Delay %q: took %s, want about %s", tt.header, took, tt.atLeast)
		}
	}
}
