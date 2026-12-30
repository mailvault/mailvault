package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRoutingContract(t *testing.T) {
	handler := NewRouter(Config{}, Services{}, slog.Default())
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{"GET", "/v1/me", 401, "unauthorized"},
		{"HEAD", "/v1/me", 405, "method_not_allowed"},
		{"OPTIONS", "/v1/me", 405, "method_not_allowed"},
		{"POST", "/v1/me", 405, "method_not_allowed"},
		{"GET", "/v1/me/", 404, "not_found"},
		{"GET", "/v1//me", 404, "not_found"},
		{"GET", "/v1/./me", 404, "not_found"},
		{"GET", "/v1/x/../me", 404, "not_found"},
		{"GET", "/v1/domains/abc%2Fdef", 401, "unauthorized"},
		{"GET", "/v1/domains/abc/verify", 405, "method_not_allowed"},
		{"POST", "/v1/domains/abc/verify", 401, "unauthorized"},
		{"GET", "/v1/inboxes", 404, "not_found"},
		{"POST", "/v1/endpoints", 404, "not_found"},
		{"GET", "/internal/v1/resolve", 404, "not_found"},
		{"HEAD", "/.well-known/mailvault-webhook-keys", 405, "method_not_allowed"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			assert.Equal(t, tc.status, w.Code)
			assert.Empty(t, w.Header().Get("Location"))
			assert.Empty(t, w.Header().Get("Allow"))
			assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
			assert.Contains(t, w.Body.String(), `"error":"`+tc.code+`"`)
		})
	}
}

func BenchmarkRouting(b *testing.B) {
	handler := NewRouter(Config{}, Services{}, slog.Default())
	for _, path := range []string{"/.well-known/mailvault-webhook-keys", "/v1/domains/abc", "/nonexistent"} {
		b.Run(path, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			b.ReportAllocs()
			for b.Loop() {
				handler.ServeHTTP(httptest.NewRecorder(), req)
			}
		})
	}
}
