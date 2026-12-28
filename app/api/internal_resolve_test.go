package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/mailvault/mailvault/domain/forward"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- internal resolve endpoint -----------------------------------------------

const testInternalToken = "internal-secret-token-0123456789"

func TestInternalResolve_NotMountedWithoutToken(t *testing.T) {
	// Config{} leaves InternalToken empty. A non-nil resolver is present
	// (newTestServer always wires one in), so the token is the only thing
	// missing, and that alone must be enough to keep /internal/* unmounted.
	ts := newTestServer(t, Config{})

	status, body := ts.do(t, http.MethodGet, "/internal/v1/resolve?domain=example.test&local_part=hello", "", nil)

	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "not_found", body["error"])
	assert.NotEmpty(t, body["message"])
}

func TestInternalResolve_NotMountedWithoutResolver(t *testing.T) {
	// A token is configured but the resolver is a literal nil: a caller that
	// builds the API without a resolver is in exactly this state, and the
	// route must stay unmounted rather than panic on a nil resolver at
	// request time.
	ts := newTestServerNoResolver(t, Config{InternalToken: testInternalToken})

	status, body := ts.do(t, http.MethodGet, "/internal/v1/resolve?domain=example.test&local_part=hello", "", nil)

	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "not_found", body["error"])
}

func TestInternalResolve_TokenGate(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.resolver.set("hello", "example.test", forward.Route{
		AddressID:    "addr-1",
		Destinations: []string{"dest@elsewhere.test"},
	})
	accountKey := ts.registerUser(t, "a@b.test")

	const path = "/internal/v1/resolve?domain=example.test&local_part=hello"

	var bodies [][]byte
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"missing", ""},
		{"wrong", "not-the-internal-token"},
		{"account api key", accountKey},
	} {
		status, raw := ts.raw(t, http.MethodGet, path, tc.token, nil)
		assert.Equal(t, http.StatusUnauthorized, status, tc.name)

		var body map[string]any
		require.NoError(t, json.Unmarshal(raw, &body), "%s: body %s", tc.name, raw)
		assert.Equal(t, "unauthorized", body["error"], tc.name)
		bodies = append(bodies, raw)
	}

	for i, b := range bodies {
		assert.Equal(t, string(bodies[0]), string(b), "401 body differs from case %d", i)
	}

	// Same constants as the account path: the body must be byte-identical to
	// the 401 an unauthenticated /v1/me call produces, not merely the same
	// error code.
	_, accountPath401 := ts.raw(t, http.MethodGet, "/v1/me", "", nil)
	assert.Equal(t, string(accountPath401), string(bodies[0]),
		"internal-route 401 body must match the account path's byte-for-byte")
}

func TestInternalResolve_Success(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.resolver.set("hello", "example.test", forward.Route{
		AddressID:    "addr-1",
		Destinations: []string{"dest1@elsewhere.test", "dest2@elsewhere.test"},
		ViaCatchAll:  true,
	})

	status, body := ts.do(t, http.MethodGet,
		"/internal/v1/resolve?domain=example.test&local_part=hello", testInternalToken, nil)

	require.Equal(t, http.StatusOK, status, "body: %v", body)
	assert.Equal(t, "addr-1", body["address_id"])
	assert.Equal(t, []any{"dest1@elsewhere.test", "dest2@elsewhere.test"}, body["destinations"])
	assert.Equal(t, true, body["via_catch_all"])

	_, hasRecipient := body["recipient"]
	assert.False(t, hasRecipient, "response must not carry a recipient key: %v", body)
}

func TestInternalResolve_SentinelMapping(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})

	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"domain not found", forward.ErrDomainNotFound, http.StatusNotFound, "domain_not_found"},
		{"domain not verified", forward.ErrDomainNotVerified, http.StatusForbidden, "domain_not_verified"},
		{"domain contested", forward.ErrDomainContested, http.StatusConflict, "domain_contested"},
		{"recipient not found", forward.ErrRecipientNotFound, http.StatusNotFound, "recipient_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A local part unique to this subtest: the fake resolver is
			// shared across subtests, and an unset key already defaults to
			// ErrRecipientNotFound, which would make the other two cases
			// pass by accident if they collided on one key.
			localPart := "user-" + tc.code
			ts.resolver.set(localPart, "example.test", tc.err)

			status, body := ts.do(t, http.MethodGet,
				"/internal/v1/resolve?domain=example.test&local_part="+localPart, testInternalToken, nil)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.code, body["error"])
			assert.NotEmpty(t, body["message"])
		})
	}
}

func TestInternalResolve_NormalisesAndValidates(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.resolver.set("hello", "example.test", forward.Route{
		AddressID:    "addr-1",
		Destinations: []string{"dest@elsewhere.test"},
	})

	t.Run("mixed case normalises the same as already-normalised input", func(t *testing.T) {
		status, body := ts.do(t, http.MethodGet,
			"/internal/v1/resolve?domain=Example.TEST&local_part=Hello", testInternalToken, nil)
		require.Equal(t, http.StatusOK, status, "body: %v", body)
		assert.Equal(t, "addr-1", body["address_id"])
	})

	t.Run("missing local_part is 400 validation", func(t *testing.T) {
		status, body := ts.do(t, http.MethodGet,
			"/internal/v1/resolve?domain=example.test", testInternalToken, nil)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "validation", body["error"])
	})

	t.Run("missing domain is 400 validation", func(t *testing.T) {
		status, body := ts.do(t, http.MethodGet,
			"/internal/v1/resolve?local_part=hello", testInternalToken, nil)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "validation", body["error"])
	})

	t.Run("unnormalisable domain is 400 validation", func(t *testing.T) {
		status, body := ts.do(t, http.MethodGet,
			"/internal/v1/resolve?domain=exa..mple&local_part=hello", testInternalToken, nil)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "validation", body["error"])
	})
}

func TestInternalResolve_InternalTokenIsRejectedOnPublicRoutes(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})

	status, body := ts.do(t, http.MethodGet, "/v1/me", testInternalToken, nil)

	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, "unauthorized", body["error"])
}

// TestInternalResolve_IncludesVerifiedEndpointsAndOmitsVerifyToken pins the
// wire shape of an endpoint: resolve must carry an endpoint's public key,
// URL, format and id — everything a POST needs — and nothing a compromised
// smtp pod could use to re-verify an endpoint or enumerate a user's estate.
// forward.Endpoint has no field for the verification token at all, so the
// raw-body assertion below is a belt-and-braces pin against that ever
// changing, not a check on today's json tags alone.
func TestInternalResolve_IncludesVerifiedEndpointsAndOmitsVerifyToken(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.resolver.set("hello", "example.test", forward.Route{
		AddressID: "addr-1",
		Endpoints: []forward.Endpoint{{
			ID:           "ep-1",
			Version:      7,
			URL:          "https://hooks.test/m",
			AgeRecipient: "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p",
			Format:       "json",
			Encrypt:      true,
		}},
	})

	status, raw := ts.raw(t, http.MethodGet,
		"/internal/v1/resolve?domain=example.test&local_part=hello", testInternalToken, nil)
	require.Equal(t, http.StatusOK, status, "body: %s", raw)

	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	endpoints, ok := body["endpoints"].([]any)
	require.True(t, ok, "endpoints missing or wrong shape: %v", body)
	require.Len(t, endpoints, 1)

	ep, ok := endpoints[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "ep-1", ep["id"])
	assert.Equal(t, float64(7), ep["version"])
	assert.Equal(t, "https://hooks.test/m", ep["url"])
	assert.Equal(t, "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p", ep["age_recipient"])
	assert.Equal(t, "json", ep["format"])
	assert.Equal(t, true, ep["encrypt"])

	// The verification token is never on the wire.
	assert.NotContains(t, string(raw), "verify_token")
}

// TestInternalResolve_OmitsEndpointsWhenRouteHasNone proves an address with
// no endpoints renders "endpoints" as an empty list rather than omitting the
// key or rendering null — resolverapi.Client's decode must not have to
// special-case an absent field.
func TestInternalResolve_OmitsEndpointsWhenRouteHasNone(t *testing.T) {
	ts := newTestServer(t, Config{InternalToken: testInternalToken})
	ts.resolver.set("hello", "example.test", forward.Route{
		AddressID:    "addr-1",
		Destinations: []string{"dest@elsewhere.test"},
	})

	status, body := ts.do(t, http.MethodGet,
		"/internal/v1/resolve?domain=example.test&local_part=hello", testInternalToken, nil)
	require.Equal(t, http.StatusOK, status, "body: %v", body)
	assert.Equal(t, []any{}, body["endpoints"])
}
