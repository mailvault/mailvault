package mailvault

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func routingClient(t *testing.T, status int, body string) (*Client, *captured) {
	t.Helper()
	srv, got := recordingServer(t, status, body)
	c, err := New(srv.URL, WithAPIKey("k"), WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	return c, got
}

const domainBody = `{
	"id":"d1","domain":"example.com","status":"pending","verified_at":null,
	"created_at":"2026-09-07T10:00:00Z",
	"dns":{"txt_name":"_mailvault.example.com","txt_value":"mailvault-verify=abc"}
}`

func TestAddDomain(t *testing.T) {
	c, got := routingClient(t, http.StatusCreated, domainBody)

	d, err := c.AddDomain(context.Background(), "example.com")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, got.method)
	assert.Equal(t, "/v1/domains", got.path)
	assert.JSONEq(t, `{"domain":"example.com"}`, got.body)
	assert.Equal(t, "d1", d.ID)
	assert.Equal(t, "example.com", d.Domain)
	assert.Equal(t, StatusPending, d.Status)
	assert.Nil(t, d.VerifiedAt)
	assert.Equal(t, "_mailvault.example.com", d.DNS.TXTName)
	assert.Equal(t, "mailvault-verify=abc", d.DNS.TXTValue)
}

func TestListDomains(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, "["+domainBody+"]")

	ds, err := c.ListDomains(context.Background())
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, got.method)
	assert.Equal(t, "/v1/domains", got.path)
	require.Len(t, ds, 1)
	assert.Equal(t, "example.com", ds[0].Domain)
}

func TestGetDomain(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, domainBody)

	_, err := c.GetDomain(context.Background(), "d1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, got.method)
	assert.Equal(t, "/v1/domains/d1", got.path)
}

func TestVerifyDomain(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, domainBody)

	_, err := c.VerifyDomain(context.Background(), "d1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, got.method)
	assert.Equal(t, "/v1/domains/d1/verify", got.path)
	assert.Empty(t, got.body, "verify takes no request body")
}

func TestVerifyDomain_FailureIsItsOwnCode(t *testing.T) {
	c, _ := routingClient(t, http.StatusUnprocessableEntity,
		`{"error":"verification_failed","message":"the verification TXT record was not found"}`)

	_, err := c.VerifyDomain(context.Background(), "d1")
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, CodeVerificationFailed, apiErr.Code)
}

func TestDeleteDomain(t *testing.T) {
	c, got := routingClient(t, http.StatusNoContent, "")

	require.NoError(t, c.DeleteDomain(context.Background(), "d1"))
	assert.Equal(t, http.MethodDelete, got.method)
	assert.Equal(t, "/v1/domains/d1", got.path)
}

const addressBody = `{
	"id":"a1","domain_id":"d1","domain":"example.com","local_part":"hi",
	"destinations":["you@gmail.com"],"enabled":true,
	"created_at":"2026-09-07T10:00:00Z","updated_at":"2026-09-07T10:00:00Z"
}`

func TestAddAddress_Alias(t *testing.T) {
	c, got := routingClient(t, http.StatusCreated, addressBody)

	local := "hi"
	a, err := c.AddAddress(context.Background(), "d1", &local, []string{"you@gmail.com"}, nil, "")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, got.method)
	assert.Equal(t, "/v1/addresses", got.path)
	assert.JSONEq(t, `{"domain_id":"d1","local_part":"hi","destinations":["you@gmail.com"],"endpoint_ids":null,"inbox_id":null}`, got.body)
	assert.True(t, a.Enabled)
}

// TestAddAddress_CatchAllSendsExplicitNull is load-bearing: the API reads a
// null local_part as "catch-all", so the field must be present and null, not
// omitted.
func TestAddAddress_CatchAllSendsExplicitNull(t *testing.T) {
	c, got := routingClient(t, http.StatusCreated, addressBody)

	_, err := c.AddAddress(context.Background(), "d1", nil, []string{"you@gmail.com"}, nil, "")
	require.NoError(t, err)
	assert.JSONEq(t, `{"domain_id":"d1","local_part":null,"destinations":["you@gmail.com"],"endpoint_ids":null,"inbox_id":null}`, got.body)
	assert.Contains(t, got.body, `"local_part":null`)
}

func TestNamedAddressInputs(t *testing.T) {
	c, got := routingClient(t, http.StatusCreated, addressBody)
	_, err := c.CreateAddress(t.Context(), AddAddressInput{
		DomainID: "d1", LocalPart: new("hi"), Destinations: []string{"you@example.org"},
		EndpointIDs: []string{"e1"}, InboxID: "i1",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"domain_id":"d1","local_part":"hi","destinations":["you@example.org"],"endpoint_ids":["e1"],"inbox_id":"i1"}`, got.body)

	_, err = c.ReplaceAddress(t.Context(), "a1", UpdateAddressInput{
		Destinations: []string{"other@example.org"}, EndpointIDs: []string{"e2"},
	}, IfAddressVersion(7))
	require.NoError(t, err)
	assert.Equal(t, "/v1/addresses/a1", got.path)
	assert.JSONEq(t, `{"destinations":["other@example.org"],"endpoint_ids":["e2"],"inbox_id":null,"enabled":false,"version":7}`, got.body)
}

func TestGetAddress(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, addressBody)

	_, err := c.GetAddress(context.Background(), "a1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, got.method)
	assert.Equal(t, "/v1/addresses/a1", got.path)
}

// TestUpdateAddress_AlwaysSendsEnabled is load-bearing: the API rejects a PUT
// whose body omits enabled, because a PUT replaces the alias wholesale and a
// missing flag would silently disable it.
func TestUpdateAddress_AlwaysSendsEnabled(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, addressBody)

	_, err := c.UpdateAddress(context.Background(), "a1", []string{"you@gmail.com"}, nil, "", false)
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, got.method)
	assert.Equal(t, "/v1/addresses/a1", got.path)
	assert.JSONEq(t, `{"destinations":["you@gmail.com"],"endpoint_ids":null,"inbox_id":null,"enabled":false}`, got.body)
}

// TestUpdateAddress_SendsTheVersionTheEditWasBasedOn pins the conditional
// form. The test above pins the other half: with no option the body carries
// no version at all, which is what a server that predates the field needs.
func TestUpdateAddress_SendsTheVersionTheEditWasBasedOn(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, addressBody)

	_, err := c.UpdateAddress(context.Background(), "a1", []string{"you@gmail.com"}, nil, "", true, IfAddressVersion(7))
	require.NoError(t, err)
	assert.JSONEq(t, `{"destinations":["you@gmail.com"],"endpoint_ids":null,"inbox_id":null,"enabled":true,"version":7}`, got.body)
}

func TestUpdateAddress_ReportsAVersionConflictByItsCode(t *testing.T) {
	c, _ := routingClient(t, http.StatusConflict,
		`{"error":"conflict","message":"the address was changed since it was read: read it again and retry"}`)

	_, err := c.UpdateAddress(context.Background(), "a1", []string{"you@gmail.com"}, nil, "", true, IfAddressVersion(7))
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, CodeConflict, apiErr.Code)
	assert.Equal(t, http.StatusConflict, apiErr.StatusCode)
}

func TestDeleteAddress(t *testing.T) {
	c, got := routingClient(t, http.StatusNoContent, "")

	require.NoError(t, c.DeleteAddress(context.Background(), "a1"))
	assert.Equal(t, http.MethodDelete, got.method)
	assert.Equal(t, "/v1/addresses/a1", got.path)
}

// TestRoutingMethods_EscapeIDsIntoOneSegment asserts on the escaped path, not
// r.URL.Path: Go decodes %2F back into a literal "/" while parsing the
// request, so r.URL.Path looks the same whether or not the id was escaped.
func TestRoutingMethods_EscapeIDsIntoOneSegment(t *testing.T) {
	c, got := routingClient(t, http.StatusNoContent, "")

	require.NoError(t, c.DeleteAddress(context.Background(), "../domains/d1"))
	assert.Equal(t, "/v1/addresses/..%2Fdomains%2Fd1", got.escapedPath,
		"the id must travel as one percent-encoded segment, not as a traversal")
}
