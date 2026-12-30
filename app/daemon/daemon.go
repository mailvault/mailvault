package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/guilhermebr/gox/pkg/health"
	"github.com/guilhermebr/gox/pkg/lifecycle"
	goxlog "github.com/guilhermebr/gox/pkg/log"
	"github.com/guilhermebr/gox/postgres/pgpool"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/app/api"
	"github.com/mailvault/mailvault/app/smtpd"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/mailvault/mailvault/domain/verify"
	"github.com/mailvault/mailvault/gateways/depositor"
	posterhttp "github.com/mailvault/mailvault/gateways/poster/http"
	relaysmtp "github.com/mailvault/mailvault/gateways/relay/smtp"
	"github.com/mailvault/mailvault/gateways/repository/pg"
	resolverapi "github.com/mailvault/mailvault/gateways/resolver/api"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/mailvault/mailvault/internal/egress"
	"github.com/mailvault/mailvault/internal/websign"
)

// unconfiguredRelay refuses every send. It exists so a development daemon
// without RELAY_ADDRESS starts, binds, and 451s inbound mail visibly instead
// of failing at startup — Config.Validate already makes an empty
// RELAY_ADDRESS a startup error in every environment other than
// development, so this can never be what production runs on.
type unconfiguredRelay struct{}

func (unconfiguredRelay) Send(context.Context, string, []string, string, []byte) ([]forward.Outcome, error) {
	return nil, errors.New("relay not configured")
}

// inboxExpiryInterval is how often mail past INBOX_RETENTION is deleted, and
// so how long a message can outlive it.
const inboxExpiryInterval = 5 * time.Minute

// Build metadata injected at link time via ldflags.
var (
	BuildCommit = "undefined"
	BuildTime   = "undefined"
)

// dnsResolver builds the *net.Resolver the verification pipeline queries.
//
// *net.Resolver satisfies verify.Resolver with no adapter (pinned by a
// compile-time assertion in domain/verify/resolver.go), so this returns one
// directly rather than wrapping it. addr selects a specific DNS server;
// empty (the default, VERIFY_DNS_RESOLVER unset) leaves Dial nil, which
// makes *net.Resolver fall back to the system resolver exactly as it does
// everywhere else in this codebase.
func dnsResolver(addr string) *net.Resolver {
	if addr == "" {
		return &net.Resolver{StrictErrors: true}
	}
	return &net.Resolver{
		StrictErrors: true,
		PreferGo:     true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
}

// newRouter builds the daemon's HTTP handler for the roles that serve the
// API: the operational /healthz endpoint the daemon itself owns, plus the
// management REST API mounted at root.
//
// services names what the API is built on, and api.Services says which of
// them may be absent. In short: Resolver and EndpointHealth are what a split
// deployment's smtp role reaches over /internal/v1/*, mounted only when
// cfg.InternalToken is set too, so an all-role daemon with no token keeps
// exactly the surface it had before roles existed; Endpoints and Inboxes
// mount /v1/endpoints* and /v1/inboxes* only when present, so a deployment
// with no webhook signing key gets no surface for creating an endpoint it
// could not then deliver to. Each must be left unset or hold a live value,
// never a nil pointer of a concrete type: the mount guards are interface-nil
// checks, and a typed nil would pass them and then panic on first use.
//
// signingKeys is the public half of the webhook signing key, published
// unauthenticated at /.well-known/mailvault-webhook-keys. Empty serves an
// empty key list, which means no receiver can verify a signature, so it must
// be wired wherever endpoints are.
func newRouter(cfg Config, services api.Services, signingKeys []api.SigningKey, log *slog.Logger) http.Handler {
	var policy http.HandlerFunc
	// The MTA-STS policy, when this deployment publishes one. Config.Validate
	// has already rejected an invalid MTA_STS_MX by the time run reaches
	// here, so the error branch only guards a Config built in code that
	// skipped it — which gets no policy rather than a malformed one.
	if mxs, err := cfg.mtaSTSMXPatterns(); err != nil {
		log.Error("MTA_STS_MX is invalid, not publishing an MTA-STS policy", "error", err)
	} else if len(mxs) > 0 {
		policy = mtaSTSHandler(mtaSTSPolicy(cfg.mtaSTSMode(), mxs, cfg.MTASTSMaxAge))
	}
	management := api.NewRouter(api.Config{
		RegistrationToken: cfg.RegistrationToken,
		InternalToken:     cfg.InternalToken,
		// Derived from MTA_STS_MX rather than its own setting: see
		// Config.mxHost. Empty when none is declared, which omits the MX from
		// the DNS instructions instead of guessing one.
		MXHost: cfg.mxHost(),
		// The verifying half of WEBHOOK_SIGNING_KEY, or nothing when this
		// deployment configured none — in which case /v1/endpoints is
		// unmounted too (see services.Endpoints), so there is no way to
		// create an endpoint whose signature nobody could verify.
		SigningKeys: signingKeys,
		// Sizes the internal deposit route's body limit, which must admit
		// every message the inbox use case would accept.
		InboxMaxMessageBytes: cfg.InboxMaxMessageBytes,
	}, services, log)
	return operationalHandler(policy, management)
}

// healthOnlyHandler is the smtp role's entire HTTP surface. That role holds
// no database and no accounts, so there is nothing for the management API to
// serve; mounting it anyway would put an account surface — registration, key
// creation — on the one process deliberately exposed to the internet. Every
// other path 404s, which is also what tells an operator's probe apart from a
// misdirected API client: a 401 would mean the routes are there.
func healthOnlyHandler() http.Handler {
	return operationalHandler(nil, http.NotFoundHandler())
}

// Dispatch exact operational paths before the API can apply its JSON errors.
func operationalHandler(policy http.HandlerFunc, fallback http.Handler) http.Handler {
	// Liveness stays independent of database and relay availability on every role.
	live := health.NewRegistry().LivenessSummaryHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var serve http.HandlerFunc
		switch r.URL.EscapedPath() {
		case "/healthz":
			serve = live.ServeHTTP
		case mtaSTSPath:
			serve = policy
		}
		if serve == nil {
			fallback.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		serve(w, r)
	})
}

// inboxSizeWarning uses the conservative ciphertext budget in docs/inbox.md.
// The 32 MiB client response also has to hold base64 expansion and metadata.
func inboxSizeWarning(cfg Config) (string, bool) {
	if cfg.InboxMaxMessageBytes <= 24_000_000 {
		return "", false
	}
	return "INBOX_MAX_MESSAGE_BYTES exceeds 24000000. Large messages may exceed the 32 MiB response limit of the CLI and Go client. See docs/inbox.md.", true
}

// requireTLSWarning reports whether cfg leaves TLS enforcement inert, and
// the message build should warn with when it does. It is the development
// half of the rule Config.Validate enforces outside development: requiring
// TLS on a listener that offers none cannot be honoured, and since that is
// the shipped default pair, a development daemon has to start anyway — but
// not silently, or an operator would believe plaintext is being refused when
// it is not. Pure and side-effect free, like registrationWarning above, so
// both branches are testable without capturing a logger.
func requireTLSWarning(cfg Config) (msg string, ok bool) {
	if cfg.requireTLSWithoutTLS() && cfg.Environment == "development" {
		return "SMTP_REQUIRE_TLS is set but SMTP_TLS_MODE is off: plaintext mail is accepted, " +
			"TLS enforcement is inert (development only)", true
	}
	return "", false
}

// smtpConnectionCapWarning reports whether cfg's two SMTP connection caps
// contradict each other, and the message build should warn with when they
// do. With both enabled, a per-IP cap that is not lower than the global one
// is never the limit a source reaches first: one source can fill the global
// cap by itself, which is the starvation the per-IP cap exists to prevent.
// It is a warning rather than a Validate error because the daemon still
// runs correctly within both limits, and because zero, which disables
// either cap, has to stay a legitimate setting. Pure and side-effect free,
// like the warnings around it.
func smtpConnectionCapWarning(cfg Config) (msg string, ok bool) {
	if !cfg.roleServesSMTP() {
		return "", false
	}
	global, perIP := cfg.SMTPMaxConcurrentConnections, cfg.SMTPMaxConnectionsPerIP
	if global > 0 && perIP > 0 && perIP >= global {
		return fmt.Sprintf("SMTP_MAX_CONNECTIONS_PER_IP (%d) is not lower than SMTP_MAX_CONCURRENT_CONNECTIONS (%d): "+
			"a single source can hold every connection and keep all other senders out", perIP, global), true
	}
	return "", false
}

// registrationWarning reports whether cfg leaves account registration open
// on a deployment that is not a development one, and the message build
// should warn with when it does. Config.validateRegistration has already
// refused one left open by a forgotten token, so this is the operator's own
// choice, said back at every start. A role that serves no API has no
// registration to leave open. Pure and side-effect free so it can be tested
// directly without capturing a logger.
func registrationWarning(cfg Config) (msg string, ok bool) {
	if cfg.roleServesAPI() && cfg.Environment != "development" && cfg.RegistrationOpen {
		return "REGISTRATION_OPEN is set: anyone who can reach the API can register an account on this host", true
	}
	return "", false
}

// signingKeys is the published key set derived from the one signer this
// process holds, or nil when it holds none. Deriving it here rather than
// letting a caller assemble it is what guarantees the key published at
// /.well-known/mailvault-webhook-keys is the public half of the key that
// actually signs: the id and the public key both come off the same Signer,
// so they cannot drift apart within a process. (Across processes they still
// can — that is what WEBHOOK_SIGNING_KEY's "same value on api and smtp" rule
// is for, and nothing at runtime can check it.)
func signingKeys(signer *websign.Signer) []api.SigningKey {
	if signer == nil {
		return nil
	}
	return []api.SigningKey{{
		ID:        signer.KeyID(),
		Alg:       "ed25519",
		PublicKey: signer.PublicKeyBase64(),
	}}
}

// webhookWarnings reports every webhook setting that weakens a defence,
// with the message build should warn with for each. Both of these are
// development-only settings that Validate either refuses outright
// (WEBHOOK_ALLOW_PRIVATE) or tolerates everywhere (WEBHOOK_ALLOW_INSECURE),
// and both are the kind of thing that gets set once for a local test and
// then inherited by an environment nobody re-reads. Pure and side-effect
// free, like requireTLSWarning and registrationWarning, so both branches are
// testable without capturing a logger.
//
// Each message names its own setting, because "endpoint screening is off" is
// not something an operator can act on and "WEBHOOK_ALLOW_PRIVATE is set" is.
func webhookWarnings(cfg Config) []string {
	var out []string
	if cfg.WebhookAllowInsecure {
		out = append(out, "WEBHOOK_ALLOW_INSECURE is set: http:// endpoints are permitted, "+
			"so encrypted mail may be posted over a plaintext connection (development only)")
	}
	if cfg.WebhookAllowPrivate {
		out = append(out, "WEBHOOK_ALLOW_PRIVATE is set: endpoint address screening is disabled, "+
			"so an endpoint URL may reach loopback, private and link-local addresses (development only)")
	}
	return out
}

// deps are the constructed collaborators Run needs. Splitting construction
// from the run loop lets tests inject already-bound listeners, which removes
// the bind-close-rebind race an address-based test would have.
type deps struct {
	log     *slog.Logger
	pool    *pgxpool.Pool
	httpLn  net.Listener
	smtpLn  net.Listener
	smtpSrv *smtpd.Server
	// smtpCfg is the exact smtpd.Config smtpSrv was built from, kept here
	// purely so a test can assert smtpCfg.Verifier is non-nil after build —
	// i.e. that build actually wires a real anti-spam pipeline into
	// production, not just that the values Config.verifyConfig/dnsResolver
	// project in isolation look right. Without this, the single line that
	// turns verification on in production (m.cfg.Verifier =
	// verify.New(...), in buildMail) would have no test that failed if it
	// were deleted.
	smtpCfg smtpd.Config
	// relay is the forward.Relay build wired into the forwarding use case,
	// kept for exactly the same reason as smtpCfg above: without it, deleting
	// the "relaysmtp.New(cfg.relayConfig(), log)" line and leaving every
	// deployment on unconfiguredRelay — a daemon that binds, reports healthy
	// and 451s all mail — would fail no test.
	relay forward.Relay
	// resolver is the forward.Repository the SMTP side resolves recipients
	// through, and the one thing about a role that is otherwise invisible
	// from the outside: an all-role daemon must hold the in-process pg
	// repository and a smtp-role pod the HTTP client, and a build that
	// mixed them up would either put database credentials on the
	// internet-facing pod or send the single-binary deployment's every
	// RCPT TO out over HTTP to itself. Both still serve mail, so only the
	// dynamic type here tells them apart. Nil in the api role.
	resolver forward.Repository
	// poster is the forward.Poster build wired into the forwarding use case,
	// kept for exactly the same reason smtpCfg and relay are: a nil poster
	// is legal (it is what a development daemon with no WEBHOOK_SIGNING_KEY
	// gets), so deleting the wiring would leave every deployment silently
	// unable to deliver to endpoints — a permanent failure for any address
	// that has one — and fail no test. Nil in the api role, which binds no
	// mail port and delivers nothing.
	poster forward.Poster
	// endpoints is the endpoint use case wired into the API, and the
	// signing keys it publishes. Both are nil/empty unless this role serves
	// the API and holds a signing key; kept here because a nil either way
	// is silent — /v1/endpoints simply 404s and the well-known route serves
	// an empty list, on a daemon that otherwise looks correct.
	endpoints   api.EndpointService
	signingKeys []api.SigningKey
	// inboxes is the inbox use case, whose expiry job and held waits run
	// manages. Nil in the smtp role, which has no database.
	inboxes *inbox.UseCase
	// routes is the domain use case, for the same reason: run starts the
	// job that looks at verified domains' records again. Nil in the smtp
	// role.
	routes *routing.UseCase
	// depositor is the forward.Depositor build wired into the forwarding use
	// case, kept for the same reason poster is: without it, mail to an
	// address with an inbox bounces. Nil in the api role.
	depositor forward.Depositor
	// handler is the daemon's HTTP handler, built by newRouter. run serves
	// it directly rather than calling newRouter itself, so a test that
	// constructs deps by hand controls exactly what HTTP surface is live.
	handler http.Handler
}

// Run starts the daemon and blocks until ctx is cancelled or a server fails.
// A cancelled context triggers a graceful shutdown bounded by
// cfg.ShutdownTimeout.
func Run(ctx context.Context, cfg Config) error {
	d, err := build(ctx, cfg)
	if err != nil {
		return err
	}
	if d.pool != nil {
		defer d.pool.Close()
	}
	return run(ctx, cfg, d)
}

// build constructs everything Run needs, failing fast on any misconfiguration.
//
// What it constructs depends on ROLE. Everything database-shaped
// hangs off roleServesAPI and everything mail-shaped off roleServesSMTP, so
// the api role never touches app/smtpd or the relay and the smtp role never
// names a pool, a migration or a pg repository — that absence is the whole
// point of the split, not an optimisation. The all role takes both branches
// and is byte-for-byte what this function did before roles existed.
func build(ctx context.Context, cfg Config) (deps, error) {
	log, err := cfg.logger()
	if err != nil {
		return deps{}, fmt.Errorf("creating logger: %w", err)
	}
	slog.SetDefault(log)
	log = log.With(
		slog.String("environment", cfg.Environment),
		slog.String("role", cfg.role()),
		slog.String("build_commit", BuildCommit),
		slog.String("build_time", BuildTime),
	)

	// What the endpoint and inbox use cases are each built with below. Both
	// fail closed without one: every key would be refused, which is at least
	// loud.
	validateRecipient := func(s string) error {
		_, err := agecrypt.ParseRecipient(s)
		return err
	}

	if msg, ok := inboxSizeWarning(cfg); ok {
		log.Warn(msg)
	}
	for _, msg := range webhookWarnings(cfg) {
		log.Warn(msg)
	}

	// The SSRF screen. Built on every role: the smtp role screens each
	// delivery, and the api role screens a URL at `endpoint add` before it
	// is ever stored. Config.Validate has already proven the deny list
	// parses, so a failure here is a Config built in code that skipped it.
	guard, err := egress.New(cfg.egressConfig())
	if err != nil {
		return deps{}, fmt.Errorf("building webhook egress guard: %w", err)
	}

	// The signer is what makes endpoint delivery possible at all, and an
	// absent key is a legal development posture (Config.Validate requires
	// one outside development on any role that delivers). With no signer
	// there is no poster and no endpoints use case, so /v1/endpoints stays
	// unmounted and no endpoint can be created — rather than endpoints
	// existing that this process would then fail to deliver to.
	var signer *websign.Signer
	if cfg.WebhookSigningKey != "" {
		signer, err = websign.NewSigner(cfg.WebhookSigningKey, cfg.WebhookSigningKeyID)
		if err != nil {
			return deps{}, fmt.Errorf("building webhook signer: %w", err)
		}
	} else {
		log.Warn("WEBHOOK_SIGNING_KEY is empty: endpoint delivery is not configured, " +
			"/v1/endpoints is unmounted and no webhook signature can be verified (development only)")
	}

	// Everything built on the database, for the roles that have one. Nil on
	// the smtp role, which is what every use of it below is guarded on.
	var db *store
	if cfg.roleServesAPI() {
		db, err = buildStore(ctx, cfg, validateRecipient, log)
		if err != nil {
			return deps{}, err
		}
	}

	// fail closes whatever has already been built and returns err. Only the
	// pool needs it: nothing else built below this point holds an operating
	// system resource until the listeners, which handle their own cleanup at
	// the one place either can fail.
	fail := func(err error) (deps, error) {
		if db != nil {
			db.pool.Close()
		}
		return deps{}, err
	}

	// Recipient resolution, built before the poster because the poster's
	// health Recorder depends on which of the two shapes this role got.
	var (
		resolver forward.Repository
		// resolverClient is the same client under a concrete type, non-nil
		// on the smtp role only. It implements both ResolveRecipient and
		// RecordOutcome, which is what lets a pod with no database
		// credentials report endpoint health back over the internal API.
		resolverClient *resolverapi.Client
	)
	if cfg.roleServesSMTP() {
		if cfg.roleServesAPI() {
			// Both halves in one process: resolve against the database
			// directly. This is the same repository the api role hands to
			// /internal/v1/resolve, so the two deployments can never
			// disagree about what a recipient resolves to. db is non-nil
			// here — roleServesAPI is what built it.
			resolver = db.forward
		} else {
			// No database credentials in this process at all: the recipient
			// lookup is an HTTP call to the api role. A failure
			// here is a startup error, not a degraded daemon.
			resolverClient, err = resolverapi.New(cfg.resolverConfig(), log)
			if err != nil {
				return fail(err)
			}
			resolver = resolverClient
		}
	}

	// The poster is both forward.Poster (delivery) and endpoint.Challenger
	// (the verification handshake), so one is built for every role that does
	// either — which, once a signer exists, is every role.
	//
	// Its Recorder is the one piece that differs by role, and it is the
	// whole reason the split works: a role that owns the database writes
	// health straight to it, and the smtp role — which deliberately holds no
	// database credentials — reports outcomes back over the same internal
	// HTTP surface it already resolves recipients through. Wiring the wrong
	// one is invisible: delivery still works, health silently stops being
	// recorded.
	var (
		poster    *posterhttp.Poster
		delivery  forward.Poster      // a literal nil unless poster was built
		endpoints api.EndpointService // ditto; a typed nil would mount the routes and panic
	)
	if signer != nil {
		// Never a typed nil: posterhttp.Recorder is checked for interface
		// nil, and a nil *pg.EndpointHealth would pass that and panic.
		var recorder posterhttp.Recorder
		switch {
		case db != nil:
			// all and api: straight to the database this process owns.
			recorder = pg.NewEndpointHealth(db.endpointRepo)
		case resolverClient != nil:
			// smtp: back over /internal/v1/endpoint-health, the same client
			// and the same token recipient resolution already uses.
			recorder = resolverClient
		}

		poster, err = posterhttp.New(posterhttp.Config{
			Guard:    guard,
			Signer:   signer,
			MaxBytes: cfg.WebhookMaxBytes,
			Log:      log,
			Recorder: recorder,
		})
		if err != nil {
			return fail(fmt.Errorf("building webhook poster: %w", err))
		}
		delivery = poster

		if db != nil {
			endpoints = endpoint.New(db.endpointRepo, poster, guard, validateRecipient, log)
		}
	}

	if msg, ok := registrationWarning(cfg); ok {
		log.Warn(msg)
	}

	// The SMTP half, for the roles that have one. Its zero value is what the
	// api role keeps: no server, no listener, nothing to deliver through.
	var smtp mail
	if cfg.roleServesSMTP() {
		// The depositor encrypts here, in the process that received the
		// message. Only its sink differs by role: the inbox use case where
		// the database is, and otherwise the api role over the internal API.
		var sink depositor.Sink
		if db != nil {
			sink = db.inboxes
		} else {
			sink = resolverClient
		}

		smtp, err = buildMail(cfg, resolver, delivery, sink, log)
		if err != nil {
			return fail(err)
		}
	}

	// Every role serves HTTP, if only so /healthz can answer a liveness
	// probe: the smtp role's listener carries nothing else.
	var handler http.Handler
	if cfg.roleServesAPI() {
		handler = newRouter(cfg, api.Services{
			Accounts: db.accounts,
			Routing:  db.routes,
			Resolver: db.forward,
			// *pg.EndpointRepository satisfies api.EndpointHealthRecorder
			// directly — no adapter needed here; the pg.EndpointHealth adapter
			// exists only for gateways/poster/http's narrower, clockless
			// Recorder shape.
			EndpointHealth: db.endpointRepo,
			Endpoints:      endpoints,
			Inboxes:        db.inboxes,
		}, signingKeys(signer), log)
	} else {
		handler = healthOnlyHandler()
	}

	httpLn, err := net.Listen("tcp", cfg.HTTPAddress)
	if err != nil {
		if smtp.ln != nil {
			_ = smtp.ln.Close()
		}
		return fail(fmt.Errorf("listening on %s: %w", cfg.HTTPAddress, err))
	}

	d := deps{
		log: log, httpLn: httpLn, smtpLn: smtp.ln,
		smtpSrv: smtp.srv, smtpCfg: smtp.cfg, relay: smtp.relay,
		resolver: resolver, poster: delivery,
		endpoints: endpoints, signingKeys: signingKeys(signer),
		depositor: smtp.deposit,
		handler:   handler,
	}
	if db != nil {
		d.pool, d.inboxes, d.routes = db.pool, db.inboxes, db.routes
	}
	return d, nil
}

// store is everything built on the database: the pool, and the repositories
// and use cases over it. Only a role that serves the API has one, which is
// what keeps database credentials out of the smtp role.
type store struct {
	pool         *pgxpool.Pool
	forward      *pg.ForwardRepository
	accounts     *account.UseCase
	routes       *routing.UseCase
	endpointRepo *pg.EndpointRepository
	inboxes      *inbox.UseCase
}

// buildStore connects to the database, applies the schema when asked to, and
// builds what sits on it. When it fails it leaves no pool open.
func buildStore(ctx context.Context, cfg Config, validateRecipient func(string) error, log *slog.Logger) (*store, error) {
	pool, err := pgpool.Open(ctx, cfg.DatabaseURL, pgpool.WithPingTimeout(5*time.Second))
	if err != nil {
		return nil, fmt.Errorf("connecting to database: %w", err)
	}

	// Applied here, after the ping proves the database is reachable and
	// before anything binds a port: a schema failure must stop startup, not
	// surface as every query failing on a daemon that already reports
	// healthy. Nothing else in this repo applies migrations, so the README's
	// "build it and run it" is only true because of these lines.
	if cfg.DatabaseMigrate {
		if err := pg.ApplyMigrations(ctx, cfg.DatabaseURL); err != nil {
			pool.Close()
			return nil, fmt.Errorf("applying migrations: %w", err)
		}
		log.Info("database schema applied")
	}

	inboxCfg := cfg.inboxConfig()
	inboxCfg.ValidateRecipient = validateRecipient

	return &store{
		pool:     pool,
		forward:  pg.NewForwardRepository(pool),
		accounts: account.New(pg.NewAccountRepository(pool), log),
		routes: routing.New(pg.NewRoutingRepository(pool), routingResolver(cfg.VerifyDNSResolver), log,
			routing.WithRecheckInterval(cfg.DomainRecheckInterval),
			routing.WithContestWindow(cfg.DomainContestWindow)),
		endpointRepo: pg.NewEndpointRepository(pool),
		inboxes:      inbox.New(pg.NewInboxRepository(pool), inboxCfg, log),
	}, nil
}

// mail is the SMTP half of the daemon: the server, its bound listener, and
// what it delivers through.
type mail struct {
	relay   forward.Relay
	deposit forward.Depositor
	cfg     smtpd.Config
	srv     *smtpd.Server
	ln      net.Listener
}

// buildMail builds the SMTP server and binds its listener.
//
// resolver is how a recipient is looked up and sink is where an inbox's mail
// is stored: both differ by role, and build chooses them. delivery posts to
// endpoints, and is a literal nil when this deployment has no signing key.
// Nil is not benign: forward.Deliver permanently fails any message whose
// recipient has endpoints attached rather than forwarding it and letting the
// customer believe a webhook fired. Config.Validate is what keeps that
// unreachable outside development.
func buildMail(cfg Config, resolver forward.Repository, delivery forward.Poster, sink depositor.Sink, log *slog.Logger) (mail, error) {
	if msg, ok := requireTLSWarning(cfg); ok {
		log.Warn(msg)
	}
	if msg, ok := smtpConnectionCapWarning(cfg); ok {
		log.Warn(msg)
	}

	var m mail
	if cfg.RelayAddress == "" {
		log.Warn("RELAY_ADDRESS is empty: every inbound message will be tempfailed (development only)")
		m.relay = unconfiguredRelay{}
	} else {
		relay, err := relaysmtp.New(cfg.relayConfig(), log)
		if err != nil {
			return mail{}, err
		}
		m.relay = relay
	}

	deposit, err := depositor.New(depositor.Config{
		Sink:            sink,
		MaxMessageBytes: cfg.InboxMaxMessageBytes,
		Log:             log,
	})
	if err != nil {
		return mail{}, fmt.Errorf("building inbox depositor: %w", err)
	}
	m.deposit = deposit

	uc := forward.New(resolver, m.relay, delivery, m.deposit, cfg.forwardConfig(), log)

	m.cfg = cfg.smtpConfig()
	m.cfg.Verifier = verify.New(cfg.verifyConfig(), dnsResolver(cfg.VerifyDNSResolver), log)

	m.srv, err = smtpd.New(m.cfg, uc, log)
	if err != nil {
		return mail{}, err
	}

	// Bind the SMTP listener before HTTP: it is the one that may need to wrap
	// the socket in TLS, and a certificate problem should surface before
	// anything else is running. Going through srv.Listen(), rather than
	// smtpd.Listen(cfg.smtpConfig()) again, guarantees this listener was built
	// from the exact same Config as the server itself — projecting cfg a
	// second time here would be a second, independent chance for the two to
	// diverge.
	m.ln, err = m.srv.Listen()
	if err != nil {
		return mail{}, err
	}
	return m, nil
}

// run serves whichever listeners build created, until ctx is cancelled or
// one of them fails. The api role has no SMTP server or listener at all, so
// every use of either is guarded: serving nil would panic, and shutting down
// a server that was never started would too.
func run(ctx context.Context, cfg Config, d deps) error {
	// No WriteTimeout: see Config.HTTPReadTimeout.
	srv := &http.Server{
		Handler:           d.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.HTTPReadTimeout,
		IdleTimeout:       cfg.HTTPIdleTimeout,
	}

	manager := lifecycle.NewManager(lifecycle.WithLogger(d.log), lifecycle.WithStopTimeout(cfg.ShutdownTimeout))
	// The manager cancels worker contexts together, then drains servers in
	// reverse order with a fresh deadline for each. Run joins them before
	// the caller closes the database pool.
	const (
		workers = iota
		httpStage
		smtpStage
	)
	if d.inboxes != nil {
		srv.RegisterOnShutdown(d.inboxes.Shutdown)
		manager.Add(workers, task{name: "inbox expiry", run: func(ctx context.Context) error {
			d.inboxes.RunExpiry(ctx, inboxExpiryInterval)
			return nil
		}})
	}
	if d.routes != nil {
		manager.Add(workers, task{name: "domain recheck", run: func(ctx context.Context) error {
			d.routes.RunRecheck(ctx, cfg.domainRecheckEvery())
			return nil
		}})
	}
	manager.Add(httpStage, task{name: "http server", run: func(context.Context) error {
		d.log.Info("http server listening", slog.String("addr", d.httpLn.Addr().String()))
		err := srv.Serve(d.httpLn)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}, stop: func(ctx context.Context) error {
		err := srv.Shutdown(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		d.log.Warn("http graceful shutdown timed out, closing connections", slog.String("error", err.Error()))
		if err := srv.Close(); err != nil {
			return fmt.Errorf("force-closing http server: %w", err)
		}
		return nil
	}})
	if d.smtpSrv != nil && d.smtpLn != nil {
		ln := shutdownListener{Listener: d.smtpLn, closeOnce: sync.OnceValue(d.smtpLn.Close)}
		manager.Add(smtpStage, task{name: "smtp server", run: func(context.Context) error {
			return d.smtpSrv.Serve(ln)
		}, stop: func(ctx context.Context) error {
			err := d.smtpSrv.Shutdown(ctx)
			// Shutdown may precede Serve registering its pre-bound listener.
			if closeErr := ln.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				return errors.Join(err, closeErr)
			}
			return err
		}})
	}
	if err := manager.Start(ctx); err != nil {
		return err
	}
	err := manager.Wait(ctx)
	d.log.Info("shutting down")
	return errors.Join(err, manager.Stop(context.WithoutCancel(ctx)))
}

// task adapts work that build has already initialized. Workers exit on
// context cancellation. Servers also need an explicit graceful shutdown.
type task struct {
	name string
	run  func(context.Context) error
	stop func(context.Context) error
}

func (t task) Name() string                  { return t.name }
func (t task) Start(context.Context) error   { return nil }
func (t task) Run(ctx context.Context) error { return t.run(ctx) }
func (t task) Stop(ctx context.Context) error {
	if t.stop != nil {
		return t.stop(ctx)
	}
	return nil
}

// logger keeps the existing fallback for unrecognized levels and formats.
func (cfg Config) logger() (*slog.Logger, error) {
	out := os.Stdout
	if cfg.LoggingStderr {
		out = os.Stderr
	}
	level, format := cfg.LoggingLevel, strings.ToLower(cfg.LoggingType)
	if _, err := goxlog.ParseLevel(level); err != nil {
		level = "info"
		if cfg.Environment == "development" {
			level = "debug"
		}
	}
	if format == "" {
		format = "text"
	}
	if format != "json" && format != "text" {
		format = "json"
		if cfg.Environment == "development" {
			format = "text"
		}
	}
	return goxlog.New(goxlog.Config{Level: level, Format: format}, goxlog.WithWriter(out))
}

// shutdownListener lets either the server or its owner release the socket first.
type shutdownListener struct {
	net.Listener
	closeOnce func() error
}

func (ln shutdownListener) Close() error { return ln.closeOnce() }

// routingResolver must interrupt a pending TXT read when the recheck worker
// stops. DialContext alone stops watching ctx once the socket is connected.
// Keep the resolver's chosen server unless the operator supplied one.
func routingResolver(addr string) *net.Resolver {
	return &net.Resolver{StrictErrors: true, PreferGo: true, Dial: func(ctx context.Context, network, server string) (net.Conn, error) {
		if addr != "" {
			server = addr
		}
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, server)
		if err != nil {
			return nil, err
		}
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		return conn, nil
	}}
}
