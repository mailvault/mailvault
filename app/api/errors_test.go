package api

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnknownRouteIs404JSON(t *testing.T) {
	ts := newTestServer(t, Config{})

	status, body := ts.do(t, http.MethodGet, "/v1/nope", "", nil)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "not_found", body["error"])
	assert.NotEmpty(t, body["message"])

	// A method mismatch gets the same envelope as an unknown route.
	status, body = ts.do(t, http.MethodGet, "/v1/register", "", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, status)
	assert.Equal(t, "method_not_allowed", body["error"])
	assert.NotEmpty(t, body["message"])
}

func TestMalformedJSONIs400(t *testing.T) {
	ts := newTestServer(t, Config{})

	status, body := ts.do(t, http.MethodPost, "/v1/register", "", `{"email":`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "validation", body["error"])

	// Unknown fields are rejected too, so a typo is never silently ignored.
	status, body = ts.do(t, http.MethodPost, "/v1/register", "", `{"email":"a@b.test","emial":"x"}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "validation", body["error"])
}

func TestPanicYieldsJSON500(t *testing.T) {
	ts := newTestServer(t, Config{})
	ts.accounts.setPanic()

	status, body := ts.do(t, http.MethodPost, "/v1/register", "", map[string]any{"email": "a@b.test"})

	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Equal(t, "internal", body["error"])
	assert.NotEmpty(t, body["message"])
	assert.NotContains(t, body["message"], "boom", "a panic value must never reach the client")
}

func TestUnknownErrorIs500Internal(t *testing.T) {
	ts := newTestServer(t, Config{})
	ts.accounts.setRegisterErr(errors.New("pg: connection refused to db-primary"))

	status, body := ts.do(t, http.MethodPost, "/v1/register", "", map[string]any{"email": "a@b.test"})

	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Equal(t, "internal", body["error"])
	msg, _ := body["message"].(string)
	assert.NotContains(t, msg, "db-primary", "internal error text must never be echoed")
}
