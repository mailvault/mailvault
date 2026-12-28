package mailvault

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_AcceptsAndRejectsBaseURLs(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		opts    []Option
		wantErr string // empty means the URL must be accepted
	}{
		{name: "https is always fine", url: "https://mail.example.com"},
		{name: "https with a path prefix", url: "https://example.com/api"},
		{name: "http to localhost", url: "http://localhost:3000"},
		{name: "http to 127.0.0.1", url: "http://127.0.0.1:3000"},
		{name: "http to ::1", url: "http://[::1]:3000"},
		{name: "http to a remote host is refused", url: "http://mail.example.com", wantErr: "plain http"},
		{name: "http to a remote host with the opt-out", url: "http://mail.example.com", opts: []Option{WithInsecureHTTP()}},
		{name: "an unknown scheme", url: "ftp://mail.example.com", wantErr: "scheme"},
		{name: "no host", url: "https://", wantErr: "host"},
		{name: "a query string", url: "https://example.com?x=1", wantErr: "query string"},
		{name: "a fragment", url: "https://example.com#x", wantErr: "query string"},
		//nolint:gosec // G101: a fabricated userinfo string is the point of this case
		{name: "userinfo", url: "https://user:pass@example.com", wantErr: "username or password"},
		{name: "a bare username", url: "https://user@example.com", wantErr: "username or password"},
		{name: "unparseable", url: "://nope", wantErr: "parsing base url"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := New(tt.url, tt.opts...)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, c)
		})
	}
}

// The refusal is addressed to whoever is writing Go against this package:
// it names the option that lifts it, and not a flag of the command-line
// client, which a program importing the package does not have.
func TestNew_ThePlainHTTPRefusalSpeaksToAGoCaller(t *testing.T) {
	for _, url := range []string{"http://mail.example.com", "http://10.0.0.7:3000", "http://mailvault.internal/api"} {
		_, err := New(url, WithAPIKey("k"))

		require.Error(t, err, url)
		require.ErrorIs(t, err, ErrPlainHTTP, "a caller can tell this refusal from a malformed URL")
		msg := err.Error()
		assert.Contains(t, msg, "plain http")
		assert.Contains(t, msg, "https", "what to do instead comes first")
		assert.Contains(t, msg, "WithInsecureHTTP", "the way out a Go program has")
		assert.Contains(t, msg, "already protected", "and when that way out is the right one")
		assert.NotContains(t, msg, "--", "no command-line flag: this is a library")
	}

	// Every other refusal of a base URL is a different error.
	for _, url := range []string{"ftp://mail.example.com", "https://", "https://user:pass@example.com", "://nope"} { //nolint:gosec // G101: a made-up userinfo string
		_, err := New(url)
		require.Error(t, err, url)
		assert.NotErrorIs(t, err, ErrPlainHTTP, url)
	}
}

func TestNew_TrimsTheTrailingSlash(t *testing.T) {
	withSlash, err := New("https://example.com/api/")
	require.NoError(t, err)
	withoutSlash, err := New("https://example.com/api")
	require.NoError(t, err)
	assert.Equal(t, withoutSlash.baseURL, withSlash.baseURL)
}

// newTestClient points a client at srv with a key set.
func newTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(srv.URL, WithAPIKey(testKey), WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	return c
}

const testKey = "mv_secret_key_value"

func TestDo_SendsTheDocumentedRequest(t *testing.T) {
	var gotAuth, gotAccept, gotUA, gotCT, gotQuery, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotUA = r.Header.Get("User-Agent")
		gotCT = r.Header.Get("Content-Type")
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	var out struct {
		OK bool `json:"ok"`
	}
	err := c.do(context.Background(), request{
		method: http.MethodPost,
		path:   "/v1/things",
		query:  url.Values{"domain": []string{"abc"}},
		body:   map[string]string{"name": "x"},
	}, &out)

	require.NoError(t, err)
	assert.True(t, out.OK)
	assert.Equal(t, "Bearer "+testKey, gotAuth)
	assert.Equal(t, "application/json", gotAccept)
	assert.Equal(t, "application/json", gotCT)
	assert.Equal(t, defaultUserAgent, gotUA)
	assert.Equal(t, "domain=abc", gotQuery)
	assert.JSONEq(t, `{"name":"x"}`, gotBody)
}

func TestDo_WithoutAKeyFailsBeforeSending(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	defer srv.Close()

	c, err := New(srv.URL, WithHTTPClient(srv.Client()))
	require.NoError(t, err)

	err = c.do(context.Background(), request{method: http.MethodGet, path: "/v1/me"}, nil)
	require.ErrorIs(t, err, ErrNoAPIKey)
	assert.False(t, called, "no request should reach the server")
}

func TestDo_NoAuthRequestOmitsTheHeader(t *testing.T) {
	var hadAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hadAuth = r.Header["Authorization"]
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL, WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	require.NoError(t, c.do(context.Background(), request{
		method: http.MethodPost, path: "/v1/register", noAuth: true, body: map[string]string{},
	}, nil))
	assert.False(t, hadAuth)
}

func TestDo_MapsEveryStableErrorCode(t *testing.T) {
	tests := []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, CodeValidation},
		{http.StatusUnauthorized, CodeUnauthorized},
		{http.StatusForbidden, CodeForbidden},
		{http.StatusNotFound, CodeNotFound},
		{http.StatusMethodNotAllowed, CodeMethodNotAllowed},
		{http.StatusConflict, CodeConflict},
		{http.StatusUnprocessableEntity, CodeVerificationFailed},
		{http.StatusUnprocessableEntity, CodeEndpointNotVerified},
		{http.StatusTooManyRequests, CodeTooManyRequests},
		{http.StatusServiceUnavailable, CodeDNSUnavailable},
		{http.StatusInternalServerError, CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": tt.code, "message": "nope"})
			}))
			defer srv.Close()

			err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, nil)

			var apiErr *Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.status, apiErr.StatusCode)
			assert.Equal(t, tt.code, apiErr.Code)
			assert.Equal(t, "nope", apiErr.Message)
		})
	}
}

func TestDo_NonEnvelopeErrorBodyIsNotEchoed(t *testing.T) {
	const leak = "<html>internal proxy detail</html>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(leak))
	}))
	defer srv.Close()

	err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, nil)

	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Equal(t, CodeInternal, apiErr.Code)
	assert.Equal(t, "unexpected response from the server (status 502)", apiErr.Message)
	assert.NotContains(t, err.Error(), "proxy detail")
}

func TestDo_RedirectIsNotFollowed(t *testing.T) {
	var targetSawAuth bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, targetSawAuth = r.Header["Authorization"]
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()

	err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, nil)

	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusFound, apiErr.StatusCode)
	assert.False(t, targetSawAuth, "the api key must not be replayed at a redirect target")
}

func TestDo_OversizedBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("a", maxResponseBytes) + `"}`))
	}))
	defer srv.Close()

	var out map[string]string
	err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, &out)

	// A server that answers with 2 MiB has failed, so this takes the same
	// shape - and therefore the same retryable exit code - as any other
	// server-side failure.
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, CodeInternal, apiErr.Code)
	assert.Contains(t, apiErr.Message, "exceeds the")
	assert.Nil(t, out, "an oversized body must not be decoded into out")
}

// TestDefaultUserAgentCarriesTheVersion pins the default agent: it is
// "mailvault-go/<version>", so a server log says which client called.
func TestDefaultUserAgentCarriesTheVersion(t *testing.T) {
	assert.Equal(t, "mailvault-go/"+SDKVersion(), defaultUserAgent)
	assert.NotEmpty(t, Version)
	assert.Contains(t, defaultUserAgent, "/")
}

func TestSDKVersion(t *testing.T) {
	info := &debug.BuildInfo{Main: debug.Module{Path: "example.org/consumer", Version: "v9.0.0"}}
	assert.Equal(t, "dev", sdkVersion(info))
	dep := &debug.Module{Path: "github.com/mailvault/mailvault", Version: "v0.2.0-rc.1"}
	info.Deps = []*debug.Module{dep}
	assert.Equal(t, dep.Version, sdkVersion(info))
	dep.Replace = &debug.Module{Path: "../local"}
	assert.Equal(t, "dev", sdkVersion(info))
	dep.Replace.Version = "v0.2.1"
	assert.Equal(t, "v0.2.1", sdkVersion(info))
	info.Main = debug.Module{Path: dep.Path, Version: "(devel)"}
	info.Deps = nil
	assert.Equal(t, "dev", sdkVersion(info))
	info.Main.Version = "v0.2.0"
	assert.Equal(t, "v0.2.0", sdkVersion(info))
}

func TestDo_MalformedSuccessBodyDoesNotLookLikeSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	defer srv.Close()

	var out map[string]string
	err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, &out)

	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, CodeInternal, apiErr.Code)
}

func TestDo_NoContentNeedsNoBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	assert.NoError(t, newTestClient(t, srv).do(context.Background(), request{method: http.MethodDelete, path: "/x"}, nil))
}

// TestDo_TheAPIKeyNeverAppearsInAnError is the load-bearing security test for
// this package: an error string reaches logs, terminals and bug reports, and a
// leaked key there is a leaked key.
func TestDo_TheAPIKeyNeverAppearsInAnError(t *testing.T) {
	t.Run("transport failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		c := newTestClient(t, srv)
		srv.Close() // nothing is listening now

		err := c.do(context.Background(), request{method: http.MethodGet, path: "/x"}, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testKey)
	})

	t.Run("rejected credential", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": CodeUnauthorized, "message": "a valid API key is required",
			})
		}))
		defer srv.Close()

		err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testKey)
		assert.NotContains(t, fmt.Sprintf("%+v", err), testKey)
	})

	t.Run("malformed response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte("nonsense"))
		}))
		defer srv.Close()

		err := newTestClient(t, srv).do(context.Background(), request{method: http.MethodGet, path: "/x"}, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testKey)
	})
}
