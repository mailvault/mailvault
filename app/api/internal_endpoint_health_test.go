package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- internal endpoint-health endpoint ---------------------------------------

func TestInternalEndpointHealth_NotMountedWithoutToken(t *testing.T) {
	// Config{} leaves InternalToken empty. A non-nil health recorder is
	// present (newTestServer always wires one in), so the token is the only
	// thing missing, and that alone must be enough to keep the route
	// unmounted.
	ts := newTestServer(t, Config{})

	status, body := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", "",
		map[string]any{"endpoint_id": "ep-1", "ok": true})

	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "not_found", body["error"])
}

func TestInternalEndpointHealth_NotMountedWithoutRecorder(t *testing.T) {
	// A token is configured but the recorder is a literal nil: a deployment
	// that has not wired one up must get no health route at all, the same
	// way an absent resolver leaves /internal/v1/resolve unmounted.
	ts := newTestServerNoHealthRecorder(t, Config{InternalToken: testInternalToken})

	status, body := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
		map[string]any{"endpoint_id": "ep-1", "ok": true})

	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "not_found", body["error"])
}

func TestInternalEndpointHealth_TokenGate(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"missing", ""},
		{"wrong", "not-the-internal-token"},
	} {
		status, body := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", tc.token,
			map[string]any{"endpoint_id": "ep-1", "ok": true})
		assert.Equal(t, http.StatusUnauthorized, status, tc.name)
		assert.Equal(t, "unauthorized", body["error"], tc.name)
	}
	assert.Equal(t, 0, ts.health.count(), "an unauthorized request must never reach the recorder")
}

// TestInternalEndpointHealth_RecordsAnOutcome pins the pass-through: what the
// smtp role posts must reach the recorder with the same id, ok and reason,
// unmodified.
func TestInternalEndpointHealth_RecordsAnOutcome(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})

	status, _ := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
		map[string]any{"endpoint_id": "ep-1", "version": 7, "ok": false, "reason": "endpoint replied 500"})
	assert.Equal(t, http.StatusNoContent, status)

	calls := ts.health.callsFor("ep-1")
	require.Len(t, calls, 1)
	assert.Equal(t, int64(7), calls[0].Version)
	assert.False(t, calls[0].OK)
	assert.Equal(t, "endpoint replied 500", calls[0].Reason)
}

func TestInternalEndpointHealth_MissingEndpointIDIs400(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})

	status, body := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
		map[string]any{"ok": true})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "validation", body["error"])
	assert.Equal(t, 0, ts.health.count(), "a request rejected for validation must never reach the recorder")
}

// TestInternalEndpointHealth_UnknownEndpointIs404 pins the one sentinel this
// handler maps specially: an endpoint deleted between resolve and delivery
// is a 404, not a 500 that would make the smtp role retry forever.
func TestInternalEndpointHealth_UnknownEndpointIs404(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.health.setErr(endpoint.ErrNotFound)

	status, body := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
		map[string]any{"endpoint_id": "ep-1", "ok": true})
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "not_found", body["error"])
}

// TestInternalEndpointHealth_UnmappedErrorIs500 proves an infrastructure
// failure the recorder returns falls through to the generic 500, exactly
// like every other unmapped error in this package.
func TestInternalEndpointHealth_UnmappedErrorIs500(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.health.setErr(errors.New("pg: connection refused to db-primary"))

	status, body := ts.do(t, http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
		map[string]any{"endpoint_id": "ep-1", "ok": true})
	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Equal(t, "internal", body["error"])
	msg, _ := body["message"].(string)
	assert.NotContains(t, msg, "db-primary", "internal error text must never be echoed")
}

// TestInternalResolve_NeverLogsTheAddress uses one distinctive domain and
// local part throughout — both are attacker-supplied strings straight from
// RCPT TO on the SMTP side — and checks the captured log after a not-found
// outcome and again after a success. Neither may ever appear: not the raw
// query parameters, not embedded in a wrapped error, nowhere.
func TestInternalResolve_NeverLogsTheAddress(t *testing.T) {
	const domain = "wormhole-domain-zz.test"
	const localPart = "zeppelin-mailbox-zz"

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	accounts := newFakeAccounts()
	routes := newFakeRouting()
	resolver := newFakeResolver()
	srv := httptest.NewServer(NewRouter(Config{InternalToken: testInternalToken}, Services{Accounts: accounts, Routing: routes, Resolver: resolver, EndpointHealth: newFakeHealthRecorder(), Endpoints: newEndpoints()}, log))
	defer srv.Close()

	get := func(t *testing.T) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			srv.URL+"/internal/v1/resolve?domain="+domain+"&local_part="+localPart, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+testInternalToken)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode
	}

	status := get(t)
	require.Equal(t, http.StatusNotFound, status)
	require.NotEmpty(t, buf.String(), "the not-found outcome must still be logged (by code only)")
	assert.NotContains(t, buf.String(), domain)
	assert.NotContains(t, buf.String(), localPart)

	buf.Reset()
	resolver.set(localPart, domain, forward.Route{
		AddressID:    "addr-1",
		Destinations: []string{"dest@elsewhere.test"},
	})

	status = get(t)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, buf.String(), "the success outcome must still be logged (by code only)")
	assert.NotContains(t, buf.String(), domain)
	assert.NotContains(t, buf.String(), localPart)
}

// TestDomains_DNSCarriesTheMXHostWhenConfigured pins the field the CLI needs
// to tell a user where to point their mail. Proving ownership with the TXT
// record is only half of setting a domain up; without the MX nothing is
// delivered, and the client cannot derive the MX from the API's own URL.
func TestDomains_DNSCarriesTheMXHostWhenConfigured(t *testing.T) {
	ts := newTestServer(t, Config{MXHost: "mx.example.net"})
	key := ts.registerUser(t, "a@b.test")

	status, body := ts.do(t, http.MethodPost, "/v1/domains", key, map[string]any{"domain": "example.com"})
	require.Equal(t, http.StatusCreated, status)

	dns, ok := body["dns"].(map[string]any)
	require.True(t, ok, "dns missing: %v", body)
	assert.Equal(t, "mx.example.net", dns["mx_host"])

	// Every view that renders a domain carries it, not just creation: a user
	// who comes back later with `domain show` still needs the answer.
	id := body["id"].(string)
	status, got := ts.do(t, http.MethodGet, "/v1/domains/"+id, key, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, body["dns"], got["dns"])

	status, verified := ts.do(t, http.MethodPost, "/v1/domains/"+id+"/verify", key, nil)
	require.Equal(t, http.StatusOK, status)
	verifiedDNS, ok := verified["dns"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "mx.example.net", verifiedDNS["mx_host"],
		"verification is exactly when the MX becomes the next thing to do")
}

// TestDomains_DNSOmitsTheMXHostWhenNotConfigured is the safety half: a
// deployment that has not declared an MX must advertise none. Inventing one
// would silently black-hole a domain's mail, which is worse than saying
// nothing at all.
func TestDomains_DNSOmitsTheMXHostWhenNotConfigured(t *testing.T) {
	ts := newTestServer(t, Config{})
	key := ts.registerUser(t, "a@b.test")

	status, body := ts.do(t, http.MethodPost, "/v1/domains", key, map[string]any{"domain": "example.com"})
	require.Equal(t, http.StatusCreated, status)

	dns, ok := body["dns"].(map[string]any)
	require.True(t, ok, "dns missing: %v", body)
	assert.Empty(t, dns["mx_host"], "no MX configured must render as empty, never a guess")
}
