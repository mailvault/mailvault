package mailvault

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"
)

const (
	// defaultTimeout bounds a whole request including reading the body.
	defaultTimeout = 30 * time.Second

	// maxResponseBytes caps what a response may make this client allocate.
	// Every response the API produces, bar a stored message (see
	// request.maxBytes), is a small object or a short list, so 1 MiB is far
	// above any legitimate one and far below anything worth buffering from a
	// server that has been replaced or subverted.
	maxResponseBytes = 1 << 20
)

// Version is the fallback for unstamped builds. Use SDKVersion to read the
// module version embedded in the running program.
const Version = "dev"

var defaultUserAgent = "mailvault-go/" + SDKVersion()

// SDKVersion returns the MailVault module version or "dev" for a local build.
func SDKVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return Version
	}
	return sdkVersion(info)
}

func sdkVersion(info *debug.BuildInfo) string {
	const path = "github.com/mailvault/mailvault"
	// The host application's version belongs to the SDK only when they
	// are built from the same module.
	for _, mod := range append([]*debug.Module{&info.Main}, info.Deps...) {
		if mod.Path != path {
			continue
		}
		if mod.Replace != nil {
			mod = mod.Replace
		}
		if mod.Version != "" && mod.Version != "(devel)" {
			return mod.Version
		}
	}
	return Version
}

// Client talks to one MailVault API.
type Client struct {
	baseURL   string
	apiKey    string
	userAgent string
	http      *http.Client
}

type config struct {
	apiKey       string
	userAgent    string
	httpClient   *http.Client
	insecureHTTP bool
}

// Option configures a Client.
type Option func(*config)

// WithAPIKey sets the bearer credential sent on authenticated requests.
func WithAPIKey(key string) Option { return func(c *config) { c.apiKey = key } }

// WithHTTPClient replaces the default HTTP client wholesale, so a caller
// supplying one owns its timeout and transport. Redirect handling is still
// overridden — see New.
func WithHTTPClient(h *http.Client) Option { return func(c *config) { c.httpClient = h } }

// WithUserAgent overrides the User-Agent header.
func WithUserAgent(ua string) Option { return func(c *config) { c.userAgent = ua } }

// WithInsecureHTTP permits plain http to a host that is not loopback. Use
// https instead wherever you can. This is for a connection that something
// else already protects, such as a tunnel or a private network link you
// trust: without that, the API key travels in the clear to anyone on the
// path, which is why it is never the default. See New.
func WithInsecureHTTP() Option { return func(c *config) { c.insecureHTTP = true } }

// New builds a client for the API at baseURL.
//
// Give it an https URL. Because every authenticated request carries a bearer
// API key, plain http is refused with ErrPlainHTTP unless the host is
// loopback — a key sent in the clear to a remote host is a compromised key,
// and the mistake is invisible at the time it is made. WithInsecureHTTP
// turns the refusal off deliberately, for a connection already protected by
// other means.
func New(baseURL string, opts ...Option) (*Client, error) {
	cfg := config{userAgent: defaultUserAgent}
	for _, o := range opts {
		o(&cfg)
	}

	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parsing base url: %w", err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("base url %q must include a host", baseURL)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("base url %q must not carry a query string or fragment", baseURL)
	}
	if u.User != nil {
		// Credentials in the URL are not how this API authenticates, and a
		// password there would end up in shell history and process listings.
		return nil, fmt.Errorf("base url %q must not carry a username or password", baseURL)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !cfg.insecureHTTP && !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("%w to %q: use https, or WithInsecureHTTP if the connection is already protected", ErrPlainHTTP, u.Host)
		}
	default:
		return nil, fmt.Errorf("base url scheme must be http or https, got %q", u.Scheme)
	}

	// Copy rather than mutate: the caller's client is theirs, and a shared
	// Transport is exactly what a copy keeps.
	var hc http.Client
	if cfg.httpClient != nil {
		hc = *cfg.httpClient
	} else {
		hc.Timeout = defaultTimeout
	}
	// Never follow a redirect. It is either a misconfigured base URL or an
	// attempt to move the request, and following one would replay the
	// Authorization header at a host the caller never named.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{
		baseURL:   strings.TrimSuffix(u.String(), "/"),
		apiKey:    cfg.apiKey,
		userAgent: cfg.userAgent,
		http:      &hc,
	}, nil
}

// isLoopback reports whether host is the local machine. url.URL.Hostname has
// already stripped the brackets from an IPv6 literal.
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// request is one API call. It exists so do keeps a two-argument signature
// instead of growing a parameter per header and query value.
type request struct {
	method string
	path   string
	query  url.Values
	body   any
	header http.Header

	// noAuth omits the Authorization header. Only registration sets it: that
	// is the one route reached before a key exists.
	noAuth bool

	// maxBytes caps this response; 0 means maxResponseBytes.
	maxBytes int64

	// extraTimeout is added to the client's timeout for this request, for
	// one the server is asked to hold open.
	extraTimeout time.Duration

	// respHeader, when set, receives the header of a successful response.
	respHeader *http.Header
}

// do performs req and decodes a success body into out, which may be nil for
// a route that returns no content.
func (c *Client) do(ctx context.Context, req request, out any) error {
	var body io.Reader
	if req.body != nil {
		b, err := json.Marshal(req.body)
		if err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}
		body = bytes.NewReader(b)
	}

	u := c.baseURL + req.path
	if len(req.query) > 0 {
		u += "?" + req.query.Encode()
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.method, u, body)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", c.userAgent)
	if req.body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range req.header {
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}
	if !req.noAuth {
		if c.apiKey == "" {
			return ErrNoAPIKey
		}
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	hc := c.http
	// A zero Timeout is no timeout, and adding to it would impose one.
	if req.extraTimeout > 0 && hc.Timeout > 0 {
		longer := *hc
		longer.Timeout += min(req.extraTimeout, math.MaxInt64-hc.Timeout)
		hc = &longer
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		// err is a *url.Error carrying the request URL. The key travels in a
		// header and never in the URL, so it cannot appear here.
		return fmt.Errorf("calling %s %s: %w", req.method, req.path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Read one byte past the cap so an oversized body is detectable rather
	// than silently truncated into a successful decode.
	// Both failures below are the server's, not the caller's, so they are
	// shaped as *Error with the internal code and take the retryable exit
	// code rather than falling through to "unexpected". Neither echoes any
	// received bytes, for the reason unexpectedResponse gives.
	limit := req.maxBytes
	if limit == 0 {
		limit = maxResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return &Error{
			StatusCode: resp.StatusCode,
			Code:       CodeInternal,
			Message:    fmt.Sprintf("reading response from %s %s: %v", req.method, req.path, err),
		}
	}
	if int64(len(data)) > limit {
		return &Error{
			StatusCode: resp.StatusCode,
			Code:       CodeInternal,
			Message:    fmt.Sprintf("response from %s %s exceeds the %d byte limit", req.method, req.path, limit),
		}
	}

	if resp.StatusCode >= 300 {
		return decodeError(resp.StatusCode, data)
	}
	if req.respHeader != nil {
		*req.respHeader = resp.Header
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return unexpectedResponse(resp.StatusCode)
	}
	return nil
}
