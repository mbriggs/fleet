package ipc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeResp(status int, statusText, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     statusText,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestClientSendJSONSuccessAndErrorPaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c := &Client{
		socketPath:  "/tmp/fake.sock",
		bearerToken: "flt_tok",
		http:        &http.Client{},
	}

	// Happy path POST with JSON request/response and bearer header.
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer flt_tok" {
			t.Fatalf("missing bearer header: %q", r.Header.Get("Authorization"))
		}
		if r.Method == http.MethodPost && r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("missing json content-type: %q", r.Header.Get("Content-Type"))
		}
		return makeResp(200, "200 OK", `{"ok":true}`), nil
	})
	var dst map[string]bool
	if err := c.Post(ctx, "/api/test", map[string]string{"k": "v"}, &dst); err != nil || !dst["ok"] {
		t.Fatalf("Post happy path: dst=%v err=%v", dst, err)
	}
	if err := c.Delete(ctx, "/api/test", nil); err != nil {
		t.Fatalf("Delete nil dst: %v", err)
	}

	// Structured JSON error, plain text error, empty error body.
	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return makeResp(404, "404 Not Found", `{"error":"agent not found","code":"not_found"}`), nil
	})
	if err := c.Get(ctx, "/api/agents/nope", &dst); err == nil || !strings.Contains(err.Error(), "agent not found") {
		t.Fatalf("expected structured error, got %v", err)
	}

	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return makeResp(500, "500 Internal Server Error", "plain boom"), nil
	})
	if err := c.Get(ctx, "/api/err", &dst); err == nil || err.Error() != "plain boom" {
		t.Fatalf("expected plain error, got %v", err)
	}

	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return makeResp(502, "502 Bad Gateway", ""), nil
	})
	if err := c.Get(ctx, "/api/empty-err", &dst); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("expected HTTP status error, got %v", err)
	}

	// Malformed JSON decode error & oversized response rejection.
	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return makeResp(200, "200 OK", "{not json"), nil
	})
	if err := c.Get(ctx, "/api/badjson", &dst); err == nil || !strings.Contains(err.Error(), "decoding JSON") {
		t.Fatalf("expected decode error, got %v", err)
	}

	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return makeResp(200, "200 OK", strings.Repeat("a", maxResponseBytes+2)), nil
	})
	if err := c.Get(ctx, "/api/huge", &dst); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected size cap error, got %v", err)
	}

	// net.OpError yields actionable daemon-not-running message; other transport errors pass through.
	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: errors.New("connection refused")}
	})
	if err := c.Get(ctx, "/api/health", &dst); err == nil || !strings.Contains(err.Error(), "fleet daemon") {
		t.Fatalf("expected daemon connection hint, got %v", err)
	}

	c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("generic transport failure")
	})
	if err := c.Get(ctx, "/api/health", &dst); err == nil || !strings.Contains(err.Error(), "generic transport failure") {
		t.Fatalf("expected generic error, got %v", err)
	}

	// Unmarshalable request body fails cleanly.
	if err := c.Post(ctx, "/api/bad", make(chan int), nil); err == nil {
		t.Fatal("expected marshal error for channel body")
	}
}
