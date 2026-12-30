// Package api is the management REST API: registration, API keys, domains
// and the addresses that forward mail. It speaks JSON over HTTP and nothing
// else — every decision about what is valid, what already exists and what a
// user owns belongs to domain/account and domain/routing, and this package's
// only job is to translate those outcomes into status codes and one stable
// error envelope.
//
// The Accounts and Routing interfaces below are declared here, at the
// consumer, rather than exported from the domain packages, mirroring
// app/smtpd's Deliverer: *account.UseCase and *routing.UseCase satisfy them
// structurally with no adapter, and the handler tests run against fakes with
// no database in sight.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/guilhermebr/gox/pkg/httpserver"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/routing"
)

// maxBodyBytes caps a request body. Every body this API accepts is a small
// object; 64 KiB is far above the largest legitimate one (ten destination
// addresses) and far below anything worth buffering from a hostile client.
const maxBodyBytes = 64 << 10

// Config is the API's deployment-specific behaviour.
type Config struct {
	// RegistrationToken, when non-empty, is required in the
	// X-Registration-Token header on POST /v1/register. Empty leaves
	// registration open.
	RegistrationToken string

	// InternalToken, when non-empty, is required as a bearer token on
	// /internal/v1/*. Empty — the default — leaves every /internal/* path
	// unmounted: see NewRouter. Whoever holds it can write ciphertext into
	// any inbox: see depositInbox for what a leaked one allows.
	InternalToken string

	// MXHost is the hostname this deployment receives mail on, echoed back in
	// a domain's DNS instructions so a client can tell the owner where to
	// point their MX record. A client cannot work this out for itself: the
	// API's own address says nothing about where mail is accepted.
	//
	// Empty omits the field. That is the honest answer for a deployment that
	// has not declared an MX, and far better than a guess — a wrong MX record
	// silently black-holes every message sent to the domain.
	MXHost string

	// SigningKeys are the published Ed25519 verification keys served at
	// GET /.well-known/mailvault-webhook-keys: an id, an alg and a base64
	// public key, never anything that could sign. This is inert published
	// data rather than a collaborator, which is why it lives on Config
	// instead of being threaded into NewRouter as another parameter.
	SigningKeys []SigningKey

	// InboxMaxMessageBytes is the largest ciphertext an inbox accepts. It
	// sizes the internal deposit route's body limit; the limit itself is the
	// inbox use case's to enforce. 0 means 8 MiB.
	InboxMaxMessageBytes int64
}

// Accounts is the slice of the account use case this API needs.
type Accounts interface {
	Register(ctx context.Context, email string) (account.User, string, error)
	Authenticate(ctx context.Context, key string) (account.User, account.APIKey, error)
	TouchKey(ctx context.Context, keyID string) error
	CreateKey(ctx context.Context, userID, name string) (account.APIKey, string, error)
	ListKeys(ctx context.Context, userID string, q account.KeyQuery) ([]account.APIKey, error)
	RevokeKey(ctx context.Context, userID, keyID string, force bool) error
}

// Routing is the slice of the routing use case this API needs.
type Routing interface {
	AddDomain(ctx context.Context, userID, name string) (routing.Domain, error)
	ListDomains(ctx context.Context, userID string, q routing.DomainQuery) ([]routing.Domain, error)
	GetDomain(ctx context.Context, userID, id string) (routing.Domain, error)
	DeleteDomain(ctx context.Context, userID, id string) error
	VerifyDomain(ctx context.Context, userID, id string) (routing.Domain, error)

	AddAddress(ctx context.Context, userID, domainID string, localPart *string, destinations, endpointIDs []string, inboxID *string) (routing.Address, error)
	ListAddresses(ctx context.Context, userID string, q routing.AddressQuery) ([]routing.Address, error)
	GetAddress(ctx context.Context, userID, id string) (routing.Address, error)
	UpdateAddress(ctx context.Context, userID, id string, c routing.AddressChange) (routing.Address, error)
	DeleteAddress(ctx context.Context, userID, id string) error
}

// EndpointService is the slice of the endpoint use case this API needs,
// declared here for the same reason Accounts and Routing are:
// *endpoint.UseCase satisfies it structurally, with no adapter, and the
// handler tests run against a fake with no database in sight.
type EndpointService interface {
	Add(ctx context.Context, userID string, in endpoint.Input) (endpoint.Endpoint, error)
	List(ctx context.Context, userID string, q endpoint.Query) ([]endpoint.Endpoint, error)
	Get(ctx context.Context, userID, id string) (endpoint.Endpoint, error)
	GetByName(ctx context.Context, userID, name string) (endpoint.Endpoint, error)
	Update(ctx context.Context, userID, id string, in endpoint.Input, ifVersion int64) (endpoint.Endpoint, error)
	Verify(ctx context.Context, userID, id string) (endpoint.Endpoint, error)
	Delete(ctx context.Context, userID, id string) error
}

// handler carries the collaborators every route needs. It exists so the
// handlers can stay methods with a two-argument signature instead of
// closures over four values.
type handler struct {
	accounts               Accounts
	routing                Routing
	resolver               forward.Repository
	endpointHealthRecorder EndpointHealthRecorder
	endpoints              EndpointService
	inboxes                InboxService
	mxHost                 string
	signingKeys            []SigningKey
	depositBodyLimit       int64
	log                    *slog.Logger
}

// Services are the collaborators the API is built on, by name: several are
// optional and a route exists only where its own is present, which a
// position in an argument list could not say.
//
// Accounts and Routing serve the account and address routes. Each of the
// others may be left nil, and a nil one means its routes are not mounted:
// see NewRouter. Leave a field unset rather than assigning it a nil pointer
// of a concrete type, which is not a nil interface and would mount routes
// that panic.
type Services struct {
	Accounts Accounts
	Routing  Routing
	// Resolver answers /internal/v1/resolve.
	Resolver forward.Repository
	// EndpointHealth records what /internal/v1/endpoint-health reports.
	EndpointHealth EndpointHealthRecorder
	// Endpoints serves /v1/endpoints.
	Endpoints EndpointService
	// Inboxes serves /v1/inboxes and /internal/v1/inbox-messages.
	Inboxes InboxService
}

// NewRouter builds the API. Beyond /v1 it mounts exactly one more thing at
// the root: the unauthenticated /.well-known/mailvault-webhook-keys key
// discovery route (see below). Everything operational — /healthz and any
// other liveness surface — stays the daemon's, not this package's.
//
// /internal/v1/* is the split-deployment surface the smtp role calls
// instead of holding database credentials of its own: resolve (a recipient
// lookup), endpoint-health (a delivery outcome report) and inbox-messages (an
// encrypted message to store) are each mounted only when both
// cfg.InternalToken and their own collaborator (Resolver, EndpointHealth and
// Inboxes respectively) are non-empty/non-nil. A deployment that configures
// no collaborator gets no internal surface at all: the paths 404 through the
// same envelope as any other unknown route, rather than existing but refusing
// every token, or existing and panicking on a nil collaborator. The routes are gated independently, so a
// deployment can wire one without the others.
//
// /v1/endpoints is gated the same way, on Endpoints alone: it needs no
// separate token because it sits inside the same bearer-key group as every
// other /v1/* route, so a deployment that has not wired endpoint delivery
// simply gets no surface for configuring it.
//
// /v1/inboxes is gated in the same way, on Inboxes alone.
func NewRouter(cfg Config, s Services, log *slog.Logger) http.Handler {
	h := &handler{
		accounts:               s.Accounts,
		routing:                s.Routing,
		resolver:               s.Resolver,
		endpointHealthRecorder: s.EndpointHealth,
		endpoints:              s.Endpoints,
		inboxes:                s.Inboxes,
		mxHost:                 cfg.MXHost,
		signingKeys:            cfg.SigningKeys,
		depositBodyLimit:       depositBodyLimit(cfg.InboxMaxMessageBytes),
		log:                    log,
	}

	mux := httpserver.NewMux()
	// Each path has a method-independent fallback so even rejected requests
	// use our JSON envelope. An explicit HEAD overrides ServeMux's GET alias.
	paths := make(map[string]bool)
	handle := func(method, path string, handler http.Handler) {
		if !paths[path] {
			mux.HandleFunc(path, methodNotAllowed)
			paths[path] = true
		}
		if method == http.MethodGet {
			mux.HandleFunc("HEAD "+path, methodNotAllowed)
		}
		mux.Handle(method+" "+path, handler)
	}
	mux.HandleFunc("/", noEndpoint)
	handle("POST", "/v1/register", registrationGate(cfg.RegistrationToken)(http.HandlerFunc(h.register)))
	handle("GET", "/.well-known/mailvault-webhook-keys", http.HandlerFunc(h.webhookKeys))

	auth := requireAuth(s.Accounts, log)
	protected := func(method, path string, fn http.HandlerFunc) {
		handle(method, path, auth(fn))
	}
	protected("GET", "/v1/me", h.me)
	protected("GET", "/v1/keys", h.listKeys)
	protected("POST", "/v1/keys", h.createKey)
	protected("DELETE", "/v1/keys/{id}", h.revokeKey)
	protected("GET", "/v1/domains", h.listDomains)
	protected("POST", "/v1/domains", h.addDomain)
	protected("GET", "/v1/domains/{id}", h.getDomain)
	protected("DELETE", "/v1/domains/{id}", h.deleteDomain)
	protected("POST", "/v1/domains/{id}/verify", h.verifyDomain)
	protected("GET", "/v1/addresses", h.listAddresses)
	protected("POST", "/v1/addresses", h.addAddress)
	protected("GET", "/v1/addresses/{id}", h.getAddress)
	protected("PUT", "/v1/addresses/{id}", h.updateAddress)
	protected("DELETE", "/v1/addresses/{id}", h.deleteAddress)

	if s.Endpoints != nil {
		protected("POST", "/v1/endpoints", h.createEndpoint)
		protected("POST", "/v1/endpoints/{$}", h.createEndpoint)
		protected("GET", "/v1/endpoints", h.listEndpoints)
		protected("GET", "/v1/endpoints/{$}", h.listEndpoints)
		protected("GET", "/v1/endpoints/{id}", h.getEndpoint)
		protected("PATCH", "/v1/endpoints/{id}", h.updateEndpoint)
		protected("DELETE", "/v1/endpoints/{id}", h.deleteEndpoint)
		protected("POST", "/v1/endpoints/{id}/verify", h.verifyEndpoint)
	}

	if s.Inboxes != nil {
		protected("POST", "/v1/inboxes", h.createInbox)
		protected("POST", "/v1/inboxes/{$}", h.createInbox)
		protected("GET", "/v1/inboxes", h.listInboxes)
		protected("GET", "/v1/inboxes/{$}", h.listInboxes)
		protected("GET", "/v1/inboxes/{id}", h.getInbox)
		protected("DELETE", "/v1/inboxes/{id}", h.deleteInbox)
		protected("GET", "/v1/inboxes/{id}/messages", h.listMessages)
		protected("GET", "/v1/inboxes/{id}/messages/{seq}", h.getMessage)
		protected("DELETE", "/v1/inboxes/{id}/messages/{seq}", h.deleteMessage)
	}

	if cfg.InternalToken != "" {
		internal := requireInternalToken(cfg.InternalToken)
		if s.Resolver != nil {
			handle("GET", "/internal/v1/resolve", internal(http.HandlerFunc(h.resolve)))
		}
		if s.EndpointHealth != nil {
			handle("POST", "/internal/v1/endpoint-health", internal(http.HandlerFunc(h.endpointHealth)))
		}
		if s.Inboxes != nil {
			handle("POST", "/internal/v1/inbox-messages", internal(http.HandlerFunc(h.depositInbox)))
		}
	}
	return recoverer(log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ServeMux redirects unclean paths. API clients must receive the original
		// 404 instead of being sent to a different endpoint.
		path := r.URL.EscapedPath()
		if strings.Contains(path, "//") || strings.Contains(path+"/", "/./") || strings.Contains(path+"/", "/../") {
			noEndpoint(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

func noEndpoint(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, codeNotFound, "no such endpoint")
}

func methodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "that method is not allowed on this endpoint")
}

// fail writes the response for err. Only an unmapped error is logged: the
// mapped ones are the API working as designed, and logging them would bury
// the failures that matter under a user's typos.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := mapError(err)
	if status == http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "unhandled error serving request",
			"path", r.URL.Path, "error", err)
	}
	writeError(w, status, code, msg)
}

// user returns the authenticated user. Every route that calls it sits behind
// requireAuth, so the miss is impossible; it is handled rather than asserted
// because a routing mistake should be a 401, not a panic.
func (h *handler) user(w http.ResponseWriter, r *http.Request) (account.User, bool) {
	u, ok := UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, codeUnauthorized, msgUnauthorized)
		return account.User{}, false
	}
	return u, true
}

// decode reads a JSON request body into dst. Unknown fields are rejected so
// a misspelled key is a visible 400 rather than a silently ignored setting,
// and the body is capped before a byte of it is buffered.
func (h *handler) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, codeValidation,
			"request body must be a JSON object with only the documented fields")
		return false
	}
	return true
}
