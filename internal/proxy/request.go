package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// maxChoices is the most answers one request may ask for ("n", or "best_of"
// for completions). The OpenAI API allows up to 128; more cannot be reserved.
const maxChoices = 128

// maxAnswerTokens caps the answer size we reserve per choice, so that
// perChoice × choices can never overflow an int64.
const maxAnswerTokens = 1 << 31

// llmRequest is the JSON body of one request, read once by the proxy. The
// proxy may change it (stream usage, answer cap) before it is sent on.
type llmRequest struct {
	raw    []byte                     // the body as the agent sent it
	obj    map[string]json.RawMessage // nil = not a JSON object: forwarded unchanged
	stream bool
}

// parseRequest reads a request body. If it asks for a stream, it turns on
// stream_options.include_usage, so the provider sends the token usage at the
// end of the stream (D-006).
func parseRequest(body []byte) (*llmRequest, error) {
	q := &llmRequest{raw: body}
	if json.Unmarshal(body, &q.obj) != nil || q.obj == nil {
		q.obj = nil
		return q, nil
	}

	if raw, ok := q.obj["stream"]; ok {
		_ = json.Unmarshal(raw, &q.stream) // not a bool → not a stream
	}
	if q.stream {
		opts := map[string]json.RawMessage{}
		if raw, ok := q.obj["stream_options"]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &opts); err != nil {
				return nil, fmt.Errorf("stream_options must be a JSON object: %w", err)
			}
		}
		opts["include_usage"] = json.RawMessage("true")
		var err error
		if q.obj["stream_options"], err = marshalNoEscape(opts); err != nil {
			return nil, err
		}
	}
	return q, nil
}

// encode returns the body to send to the provider. Every JSON object is
// re-encoded, so the provider sees exactly what the proxy inspected.
func (q *llmRequest) encode() ([]byte, error) {
	if q.obj == nil {
		return q.raw, nil
	}
	return marshalNoEscape(q.obj)
}

// inputEstimate guesses the prompt's tokens before the call: the bytes of
// text in "messages", "prompt" or "input", divided by 4 (a rule of thumb for
// English text). The provider's real count replaces it when the reservation
// is settled.
func (q *llmRequest) inputEstimate() int64 {
	var n int64
	for _, field := range []string{"messages", "prompt", "input"} {
		var v any
		if raw, ok := q.obj[field]; ok && json.Unmarshal(raw, &v) == nil {
			n += textBytes(v)
		}
	}
	return (n + 3) / 4 // round up
}

// textBytes adds up the length of every string inside v.
func textBytes(v any) int64 {
	switch v := v.(type) {
	case string:
		return int64(len(v))
	case []any:
		var n int64
		for _, e := range v {
			n += textBytes(e)
		}
		return n
	case map[string]any:
		var n int64
		for _, e := range v {
			n += textBytes(e)
		}
		return n
	default:
		return 0
	}
}

// limitFields are the request fields that cap the answer, per operation; the
// first one is the field the proxy adds when the agent sent none.
var limitFields = map[string][]string{
	"chat":            {"max_completion_tokens", "max_tokens"}, // max_tokens is deprecated for chat
	"text_completion": {"max_tokens"},
}

// askedOutput returns the answer tokens the request asks for per choice, and
// how many choices it wants. A missing, null, zero or negative cap counts as
// not set and becomes defaultMax: some servers read 0 as "no limit", so the
// provider must always get a positive cap. Embeddings and unknown operations
// ask for no answer (perChoice 0).
func (q *llmRequest) askedOutput(op string, defaultMax int64) (perChoice, choices int64, err error) {
	fields, ok := limitFields[op]
	if q.obj == nil || !ok {
		return 0, 1, nil
	}
	choices = 1
	for _, field := range []string{"n", "best_of"} {
		c, err := q.intField(field)
		if err != nil {
			return 0, 0, err
		}
		choices = max(choices, c)
	}
	if choices > maxChoices {
		return 0, 0, fmt.Errorf("at most %d answers per request can be budgeted, got %d", maxChoices, choices)
	}
	for _, field := range fields {
		asked, err := q.intField(field)
		if err != nil {
			return 0, 0, err
		}
		if asked > 0 {
			return min(asked, maxAnswerTokens), choices, nil
		}
	}
	return min(max(defaultMax, 1), maxAnswerTokens), choices, nil
}

// intField reads a whole-number field; missing or null is 0.
func (q *llmRequest) intField(field string) (int64, error) {
	raw, ok := q.obj[field]
	if !ok || string(raw) == "null" {
		return 0, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, errors.New(field + " must be a whole number")
	}
	return n, nil
}

// setMaxOutput writes the granted answer cap into every limit field the agent
// sent; if it sent none, into the operation's main field.
func (q *llmRequest) setMaxOutput(op string, perChoice int64) {
	fields, ok := limitFields[op]
	if q.obj == nil || !ok {
		return
	}
	value := json.RawMessage(fmt.Sprint(perChoice))
	wrote := false
	for _, field := range fields {
		if _, sent := q.obj[field]; sent {
			q.obj[field] = value
			wrote = true
		}
	}
	if !wrote {
		q.obj[fields[0]] = value
	}
}

// marshalNoEscape is json.Marshal without turning <, > and & into \u003c etc.,
// so prompts keep their original characters.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode request body: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
