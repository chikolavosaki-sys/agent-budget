// Command fakellm is a tiny fake OpenAI-compatible LLM server for demos and
// manual testing. It needs no API key, no GPU and no internet.
//
// It answers POST /v1/chat/completions with a fixed reply and a "usage" object
// where tokens are estimated as (characters / 4), which is roughly how real
// English text tokenizes.
//
// With "stream": true it sends the reply word by word as Server-Sent Events,
// and, if stream_options.include_usage is true, a final chunk with the usage.
//
// Like a real model it obeys max_completion_tokens (or max_tokens): a longer
// reply is cut and finish_reason becomes "length".
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

type chatRequest struct {
	Model               string `json:"model"`
	Stream              bool   `json:"stream"`
	MaxTokens           int    `json:"max_tokens"`
	MaxCompletionTokens int    `json:"max_completion_tokens"`
	StreamOptions       struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Messages []struct {
		Content string `json:"content"`
	} `json:"messages"`
}

func main() {
	addr := ":9090"
	if v := os.Getenv("LISTEN_ADDR"); v != "" {
		addr = v
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", handleChat)

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	slog.Info("fake LLM listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// maxFakeDelay caps X-Fake-Delay, so a demo request cannot hang for ever.
const maxFakeDelay = time.Minute

func handleChat(w http.ResponseWriter, r *http.Request) {
	// X-Fake-Delay (for example "20s") makes this answer slow, to test the
	// timeouts of everything in front of us (proxy, gateway). Demo only.
	if d, err := time.ParseDuration(r.Header.Get("X-Fake-Delay")); err == nil && d > 0 {
		select {
		case <-time.After(min(d, maxFakeDelay)):
		case <-r.Context().Done():
			return
		}
	}
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":{"message":"invalid JSON"}}`, http.StatusBadRequest)
		return
	}
	promptChars := 0
	for _, m := range req.Messages {
		promptChars += len(m.Content)
	}
	answer, finish := cut("Hello from fakellm! This is a pretend answer.", req.maxTokens())
	in, out := max(1, promptChars/4), max(1, len(answer)/4)
	usage := map[string]int{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}

	if req.Stream {
		streamAnswer(w, req, answer, finish, usage)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-fake",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": answer},
			"finish_reason": finish,
		}},
		"usage": usage,
	})
}

// maxTokens is the answer cap the request asked for; 0 = none.
// max_completion_tokens wins over max_tokens, as with Ollama.
func (r chatRequest) maxTokens() int {
	if r.MaxCompletionTokens > 0 {
		return r.MaxCompletionTokens
	}
	return max(r.MaxTokens, 0)
}

// cut shortens answer to about limit tokens (4 characters each) and returns
// the finish reason: "length" when it was cut, "stop" otherwise.
func cut(answer string, limit int) (string, string) {
	if limit <= 0 || len(answer) <= limit*4 {
		return answer, "stop"
	}
	return answer[:limit*4], "length"
}

// streamAnswer sends the answer one word at a time, like a real LLM typing.
func streamAnswer(w http.ResponseWriter, req chatRequest, answer, finish string, usage map[string]int) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	send := func(chunk map[string]any) {
		chunk["id"], chunk["object"], chunk["model"] = "chatcmpl-fake", "chat.completion.chunk", req.Model
		b, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	words := strings.SplitAfter(answer, " ")
	for i, word := range words {
		choice := map[string]any{"index": 0, "delta": map[string]string{"content": word}}
		if i == len(words)-1 {
			choice["finish_reason"] = finish
		}
		chunk := map[string]any{"choices": []map[string]any{choice}}
		if req.StreamOptions.IncludeUsage {
			chunk["usage"] = nil
		}
		send(chunk)
		time.Sleep(150 * time.Millisecond)
	}
	if req.StreamOptions.IncludeUsage {
		send(map[string]any{"choices": []any{}, "usage": usage})
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}
