package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEndToEnd_TextPostgresCannotStoreIsTheCallersError sends, to every
// route, the two things Postgres refuses to read as text: a NUL, and bytes
// that are not UTF-8. Neither can name a row or be stored in one, so each is
// the caller's mistake and is answered the way its harmless counterpart is:
// an id that is not a UUID is 404, a name or address that is not valid is
// 400. None of them is the server's fault, and a 5xx would say it was, be
// retried by a careful client, and page an operator for a typo.
//
// The whole stack is real because the refusal comes from Postgres itself.
func TestEndToEnd_TextPostgresCannotStoreIsTheCallersError(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	cfg := webhookE2EConfig(dsn)
	cfg.Role = roleAPI
	cfg.InternalToken = testInternalToken
	d, logs := startDaemon(t, cfg)
	base := "http://" + d.httpLn.Addr().String()

	call := func(method, path, key, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(got)
	}
	create := func(path, key, body string) string {
		t.Helper()
		status, got := call(http.MethodPost, path, key, body)
		require.Equal(t, http.StatusCreated, status, "%s: %s", path, got)
		var out struct {
			ID     string `json:"id"`
			APIKey string `json:"api_key"`
			User   struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		require.NoError(t, json.Unmarshal([]byte(got), &out))
		if out.APIKey != "" {
			return out.APIKey + " " + out.User.ID
		}
		return out.ID
	}

	identity, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	recipient := identity.Recipient().String()

	key, userID, _ := strings.Cut(create("/v1/register", "", `{"email":"owner@example.test"}`), " ")
	domainID := create("/v1/domains", key, `{"domain":"example.test"}`)
	addressID := create("/v1/addresses", key,
		`{"domain_id":"`+domainID+`","local_part":"hi","destinations":["a@x.test"]}`)
	// An address the server can reach, so that an endpoint's URL passes its
	// own check and a probe is refused for the field it varies. The
	// development settings of webhookE2EConfig allow http on loopback.
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hook.Close)
	hookURL := hook.URL + "/in"
	var endpointID string
	require.NoError(t, pool.QueryRow(t.Context(),
		`INSERT INTO endpoints (user_id, name, url, age_recipient, encrypt, format, state, verify_token, verified_at)
		 VALUES ($1, 'prod', $2, $3, true, 'json', 'verified', 'seeded-token', now())
		 RETURNING id::text`, userID, hookURL, recipient).Scan(&endpointID))

	// says is a fragment of the message a 400 must carry: a request refused
	// for some other reason than the one it was sent to test proves nothing.
	type probe struct {
		method, path, key, body string
		want                    int
		says                    string
	}
	var probes []probe

	endpointBody := func(name, url, ageRecipient, format string) string {
		body := `{"url":"` + url + `","age_recipient":"` + ageRecipient + `","encrypt":true,"format":"` + format + `"`
		if name != "" {
			body += `,"name":"` + name + `"`
		}
		return body + "}"
	}
	// Ids in the path and the query. %FF is a byte that is not UTF-8; the
	// last one is a UUID but for a NUL in place of its final digit.
	for _, id := range []string{"%00", "a%00b", "%FF", "00000000-0000-0000-0000-00000000000%00"} {
		for _, p := range []probe{
			{method: http.MethodDelete, path: "/v1/keys/" + id},
			{method: http.MethodGet, path: "/v1/domains/" + id},
			{method: http.MethodDelete, path: "/v1/domains/" + id},
			{method: http.MethodPost, path: "/v1/domains/" + id + "/verify"},
			{method: http.MethodGet, path: "/v1/addresses/" + id},
			{method: http.MethodPut, path: "/v1/addresses/" + id, body: `{"destinations":["a@x.test"],"enabled":true}`},
			{method: http.MethodDelete, path: "/v1/addresses/" + id},
			{method: http.MethodGet, path: "/v1/addresses?domain=" + id},
			{method: http.MethodGet, path: "/v1/endpoints/" + id},
			{method: http.MethodPatch, path: "/v1/endpoints/" + id, body: endpointBody("", hookURL, recipient, "json")},
			{method: http.MethodDelete, path: "/v1/endpoints/" + id},
			{method: http.MethodPost, path: "/v1/endpoints/" + id + "/verify"},
			{method: http.MethodGet, path: "/v1/inboxes/" + id},
			{method: http.MethodDelete, path: "/v1/inboxes/" + id},
			{method: http.MethodGet, path: "/v1/inboxes/" + id + "/messages"},
		} {
			p.key, p.want = key, http.StatusNotFound
			probes = append(probes, p)
		}
		probes = append(probes, probe{
			method: http.MethodGet, key: testInternalToken, want: http.StatusBadRequest, says: "local_part",
			path: "/internal/v1/resolve?domain=example.test&local_part=" + id,
		})
	}

	// Fields of a body. JSON cannot carry a byte that is not UTF-8, so here
	// it is the NUL alone, by itself and inside an otherwise ordinary value.
	const hex64 = "abababababababababababababababababababababababababababababababab"
	for _, nul := range []string{`\u0000`, `a\u0000b`} {
		address := func(fields string) string { return `{"domain_id":"` + domainID + `",` + fields + `}` }
		const bad = http.StatusBadRequest
		probes = append(probes,
			// Names and addresses: not valid, 400.
			probe{http.MethodPost, "/v1/register", "", `{"email":"x` + nul + `@example.test"}`, bad, "email"},
			probe{http.MethodPost, "/v1/keys", key, `{"name":"` + nul + `"}`, bad, "name must be"},
			probe{http.MethodPost, "/v1/domains", key, `{"domain":"ex` + nul + `.test"}`, bad, "domain"},
			probe{http.MethodPost, "/v1/addresses", key,
				address(`"local_part":"z` + nul + `","destinations":["a@x.test"]`), bad, "local part"},
			probe{http.MethodPost, "/v1/addresses", key,
				address(`"local_part":"b","destinations":["a` + nul + `@x.test"]`), bad, "destination"},
			probe{http.MethodPut, "/v1/addresses/" + addressID, key,
				`{"destinations":["a` + nul + `@x.test"],"enabled":true}`, bad, "destination"},
			probe{http.MethodPost, "/v1/endpoints", key, endpointBody("n"+nul, hookURL, recipient, "json"), bad, "name must be"},
			probe{http.MethodPost, "/v1/endpoints", key, endpointBody("other", hookURL+nul, recipient, "json"), bad, "url must be"},
			probe{http.MethodPost, "/v1/endpoints", key, endpointBody("other", hookURL, nul, "json"), bad, "age_recipient"},
			probe{http.MethodPost, "/v1/endpoints", key, endpointBody("other", hookURL, recipient, nul), bad, "format must be"},
			probe{http.MethodPatch, "/v1/endpoints/" + endpointID, key, endpointBody("", hookURL+nul, recipient, "json"), bad, "url must be"},
			probe{http.MethodPatch, "/v1/endpoints/" + endpointID, key, endpointBody("", hookURL, nul, "json"), bad, "age_recipient"},
			probe{http.MethodPatch, "/v1/endpoints/" + endpointID, key, endpointBody("", hookURL, recipient, nul), bad, "format must be"},
			probe{http.MethodPost, "/v1/inboxes", key,
				`{"name":"n` + nul + `","age_recipient":"` + recipient + `"}`, bad, "name must be"},
			probe{http.MethodPost, "/v1/inboxes", key,
				`{"name":"other","age_recipient":"` + nul + `"}`, bad, "age_recipient"},

			// Ids of other resources: they name nothing, 404, as "not-a-uuid" is.
			probe{http.MethodPost, "/v1/addresses", key,
				`{"domain_id":"` + nul + `","local_part":"a","destinations":["a@x.test"]}`, http.StatusNotFound, ""},
			probe{http.MethodPost, "/v1/addresses", key,
				address(`"local_part":"c","endpoint_ids":["` + nul + `"]`), http.StatusNotFound, ""},
			probe{http.MethodPost, "/v1/addresses", key,
				address(`"local_part":"d","inbox_id":"` + nul + `"`), http.StatusNotFound, ""},
			probe{http.MethodPut, "/v1/addresses/" + addressID, key,
				`{"destinations":["a@x.test"],"endpoint_ids":["` + nul + `"],"enabled":true}`, http.StatusNotFound, ""},
			probe{http.MethodPut, "/v1/addresses/" + addressID, key,
				`{"destinations":["a@x.test"],"inbox_id":"` + nul + `","enabled":true}`, http.StatusNotFound, ""},

			// The routes the smtp role calls.
			probe{http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
				`{"endpoint_id":"` + nul + `","ok":true}`, http.StatusNotFound, ""},
			probe{http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
				`{"endpoint_id":"` + nul + `","ok":false,"reason":"timeout"}`, http.StatusNotFound, ""},
			probe{http.MethodPost, "/internal/v1/inbox-messages", testInternalToken,
				`{"inbox_id":"` + nul + `","recipient":"a@x.test","received_at":"2026-01-02T03:04:05Z","idempotency_key":"` + hex64 + `","ciphertext":"YWdlLWVuY3J5cHRpb24ub3JnL3YxCg=="}`,
				http.StatusNotFound, ""},
		)
	}

	for _, p := range probes {
		status, body := call(p.method, p.path, p.key, p.body)
		if assert.Equal(t, p.want, status, "%s %s %s\nresponse: %s", p.method, p.path, p.body, body) && p.says != "" {
			assert.Contains(t, body, p.says, "%s %s %s was refused, but not for the field under test", p.method, p.path, p.body)
		}
	}

	// The control for the endpoint probes above: the body they vary is one
	// the server accepts, so each of them was refused for its NUL.
	status, body := call(http.MethodPatch, "/v1/endpoints/"+endpointID, key, endpointBody("", hookURL, recipient, "raw"))
	require.Equal(t, http.StatusOK, status, body)

	// A delivery failure whose reason holds a NUL is still a delivery
	// failure of a real endpoint, and has to be recorded: answering 404
	// would tell the smtp role the endpoint is gone.
	status, body = call(http.MethodPost, "/internal/v1/endpoint-health", testInternalToken,
		`{"endpoint_id":"`+endpointID+`","version":2,"ok":false,"reason":"connection re\u0000set"}`)
	assert.Equal(t, http.StatusNoContent, status, body)
	var failures int
	var lastError string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT consecutive_failures, last_error FROM endpoints WHERE id = $1`, endpointID).Scan(&failures, &lastError))
	assert.Equal(t, 1, failures)
	assert.Contains(t, lastError, "connection re")
	assert.Contains(t, lastError, "set")

	// Nothing above reached Postgres as text it had to refuse.
	assert.NotContains(t, logs(), "22021")
	assert.NotContains(t, logs(), "invalid byte sequence")

	// And nothing was written by a refused request.
	var addresses, keys, endpoints int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT (SELECT count(*) FROM addresses), (SELECT count(*) FROM api_keys), (SELECT count(*) FROM endpoints)`,
	).Scan(&addresses, &keys, &endpoints))
	assert.Equal(t, 1, addresses)
	assert.Equal(t, 1, keys)
	assert.Equal(t, 1, endpoints)
}
