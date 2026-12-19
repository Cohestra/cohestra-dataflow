package connectors

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func lowerSourceReadLimit(t *testing.T, limit int64) {
	t.Helper()
	previous := maxSourceReadBytes
	maxSourceReadBytes = limit
	t.Cleanup(func() { maxSourceReadBytes = previous })
}

func TestHTTPSourceFailsCleanlyOnAnEndlessResponse(t *testing.T) {
	lowerSourceReadLimit(t, 1<<20)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		chunk := []byte("[" + strings.Repeat(`{"id":1},`, 1024))
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			chunk = []byte(strings.Repeat(`{"id":1},`, 1024))
		}
	}))
	defer ts.Close()
	rt := &Runtime{SafeHTTP: ts.Client(), Sources: map[string]Source{}, Handlers: map[string]Handler{}}
	rt.registerHTTP()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := rt.Sources["http.fetch"](ctx, SourceParams{Config: map[string]interface{}{"url": ts.URL}, Cursor: map[string]interface{}{}})
	var permanentErr *PermanentError
	if !errors.As(err, &permanentErr) || permanentErr.Type != ResponseTooLargeError {
		t.Fatalf("err=%v, want a non-retryable %s", err, ResponseTooLargeError)
	}
	if ctx.Err() != nil {
		t.Fatal("the read only stopped at the test deadline")
	}
}

func TestReadSourceAllowsExactlyTheLimit(t *testing.T) {
	lowerSourceReadLimit(t, 16)
	if data, err := readSource(strings.NewReader(strings.Repeat("a", 16)), "body"); err != nil || len(data) != 16 {
		t.Fatalf("len=%d err=%v", len(data), err)
	}
	if _, err := readSource(strings.NewReader(strings.Repeat("a", 17)), "body"); err == nil {
		t.Fatal("17 bytes passed a 16-byte limit")
	}
}

func TestErrorBodyIsCapped(t *testing.T) {
	if got := errorBody(strings.NewReader(strings.Repeat("x", 1<<20))); len(got) != maxErrorBodyBytes {
		t.Fatalf("error body kept %d bytes, want %d", len(got), maxErrorBodyBytes)
	}
}
