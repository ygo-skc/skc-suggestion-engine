package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDecodedPathRoutingMiddleware(t *testing.T) {
	router := chi.NewRouter()
	router.Use(decodedPathRoutingMiddleware)

	var got string
	router.Route("/api/v1/suggestions", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Get("/archetype/{archetypeName}", func(res http.ResponseWriter, req *http.Request) {
				got = chi.URLParam(req, "archetypeName")
			})
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/suggestions/archetype/Ancient%20Gear%20%26%20Friends", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got != "Ancient Gear & Friends" {
		t.Fatalf("expected decoded param, got %q", got)
	}
}

// serveWithAPIKey runs a request carrying apiKey through verifyAPIKeyMiddleware with serverAPIKey set
// to "expected-key" and slog's default logger captured.
func serveWithAPIKey(t *testing.T, apiKey string) (rec *httptest.ResponseRecorder, nextCalled bool, logs *bytes.Buffer) {
	t.Helper()
	logs = &bytes.Buffer{}
	prevLogger, prevKey := slog.Default(), serverAPIKey
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	serverAPIKey = "expected-key"
	t.Cleanup(func() { slog.SetDefault(prevLogger); serverAPIKey = prevKey })

	handler := verifyAPIKeyMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { nextCalled = true }))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/suggestions/traffic-analysis", nil)
	req.Header.Set("API-Key", apiKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, nextCalled, logs
}

// Rejections must log through a request-scoped logger (not bare slog) so they carry the flow,
// trace ID, and any request attributes added by upstream middleware.
func TestVerifyAPIKeyMiddlewareLogsRejectionWithRequestLogger(t *testing.T) {
	rec, nextCalled, logs := serveWithAPIKey(t, "wrong-key")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if nextCalled {
		t.Fatal("next handler must not run for a rejected key")
	}
	var entry map[string]any
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
		t.Fatalf("expected one JSON log line, got %q: %v", logs.String(), err)
	}
	if entry["app.flow"] != apiKeyVerificationOp {
		t.Fatalf("expected app.flow %q, got %v", apiKeyVerificationOp, entry["app.flow"])
	}
	if entry["trace_id"] == nil {
		t.Fatal("expected a trace_id from the request-scoped logger")
	}
}

func TestVerifyAPIKeyMiddlewarePassesValidKeyWithoutLogging(t *testing.T) {
	rec, nextCalled, logs := serveWithAPIKey(t, "expected-key")

	if rec.Code != http.StatusOK || !nextCalled {
		t.Fatalf("expected next handler to run with 200, got code %d, nextCalled %v", rec.Code, nextCalled)
	}
	if logs.Len() != 0 {
		t.Fatalf("expected no logs for a valid key, got %q", logs.String())
	}
}
