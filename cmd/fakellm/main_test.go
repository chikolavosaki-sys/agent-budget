package main

import "testing"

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
