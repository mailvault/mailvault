// Package daemon wires and runs the MailVault server process, which hosts both
// the HTTP API and the SMTP listener in a single binary.
package daemon

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/ardanlabs/conf/v3"
	_ "github.com/joho/godotenv/autoload"
	"github.com/mailvault/mailvault/app/smtpd"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/domain/verify"
	relaysmtp "github.com/mailvault/mailvault/gateways/relay/smtp"
	resolverapi "github.com/mailvault/mailvault/gateways/resolver/api"
	"github.com/mailvault/mailvault/internal/egress"
	"github.com/mailvault/mailvault/internal/mailaddr"
)

// The three values ROLE accepts. They select which halves of the daemon
// build constructs, so that one binary and one image can be both the API
// app on the PaaS and the database-less SMTP pod beside it.
const (
	// roleAll is the single process that serves everything, which is what
	// this daemon was before the split and what it still defaults to.
	roleAll = "all"
	// roleAPI serves HTTP and owns the database. It binds no mail port.
	roleAPI = "api"
	// roleSMTP serves mail and holds no database credentials at all: it
	// resolves recipients through the api role's internal endpoint.
	roleSMTP = "smtp"
)

// internalTokenMinLength is the floor for INTERNAL_TOKEN. It is the one
// credential between the internal resolve endpoint and anyone who can reach
// the API's port, and it is compared in constant time but never rate
// limited, so its only real defence is length.
const internalTokenMinLength = 32

// Config holds all runtime settings, sourced from the environment.
type Config struct {
	// Args is what the command line holds after its flags: empty to serve,
	// or a command such as CommandIssueKey and its arguments. It is not a
	// setting and has no environment variable.
	Args conf.Args

	Environment     string        `conf:"env:ENVIRONMENT,default:development"`
	LoggingLevel    string        `conf:"env:LOGGING_LEVEL,default:info"`
	LoggingType     string        `conf:"env:LOGGING_TYPE,default:text"`
	LoggingStderr   bool          `conf:"env:LOGGING_STDERR,default:false"`
	HTTPAddress     string        `conf:"env:HTTP_ADDRESS,default:0.0.0.0:3000"`
	ShutdownTimeout time.Duration `conf:"env:SHUTDOWN_TIMEOUT,default:15s"`

	// HTTPReadTimeout bounds reading one request, from its first byte to the
	// end of its body. Without it a client that sends part of a body and
	// stops keeps its connection and the goroutine serving it for as long
	// as it likes, whether or not it is authenticated: the server reads the
	// rest of a body the handler ignored before it sends the answer. The
	// fixed 10s header timeout in run covers the headers only.
	//
	// It does not bound the handler. A listing held open for INBOX_MAX_WAIT
	// is answered however short this is, and a client that hangs up during
	// the wait is still noticed. What it has to cover is the largest body
	// over the slowest link that sends it: a deposit of
	// INBOX_MAX_MESSAGE_BYTES from the smtp role, about 7 MB at the
	// defaults, which 60s allows at anything above roughly 120 kB/s. Raise
	// the two together.
	//
	// There is deliberately no write timeout beside it: net/http counts
	// that one from the end of the request headers, so it would cut a held
	// listing short.
	HTTPReadTimeout time.Duration `conf:"env:HTTP_READ_TIMEOUT,default:60s"`

	// HTTPIdleTimeout is how long a keep-alive connection may sit between
	// requests before the server closes it. Keep it above the idle timeout
	// of whatever holds connections to this server open, or the server
	// closes a connection just as its peer reuses it and the request fails:
	// 120s is above the 90s of a Go client, which is what the smtp role is,
	// and above the 60s common in proxies.
	HTTPIdleTimeout time.Duration `conf:"env:HTTP_IDLE_TIMEOUT,default:120s"`

	// Role is all | api | smtp and selects what build constructs:
	//
	//   all   HTTP (public API, plus /internal/* once INTERNAL_TOKEN is set)
	//         and SMTP, one database pool, recipients resolved in-process.
	//   api   HTTP only. Owns the database and runs the migrations. Binds no
	//         mail port, so every SMTP_* setting is inert.
	//   smtp  SMTP plus a /healthz-only HTTP listener. No database pool, no
	//         migrations; recipients are resolved over HTTP against API_URL,
	//         which is why an internet-facing pod can hold no DATABASE_URL.
	//
	// It defaults to all, which is the behaviour that predates the split: an
	// existing single-binary deployment upgrades into this release, sets
	// nothing, and keeps both halves. Getting it wrong is loud rather than
	// subtle — an api role serves no mail and a smtp role serves no API — so
	// there is no silent-failure mode to guard beyond the value itself.
	Role string `conf:"env:ROLE,default:all"`

	// APIURL is the base address of the api role's HTTP listener, e.g.
	// "http://mailvault-api.example.internal:8888". Read by the
	// smtp role only, where it is required and must be an absolute http or
	// https URL with a host; every other role resolves recipients in-process
	// and ignores it. Point it at the wrong host and every RCPT TO tempfails
	// with 451 — mail is deferred, not lost, but nothing is delivered.
	APIURL string `conf:"env:API_URL"`

	// InternalToken is the shared secret guarding /internal/v1/* — the SMTP
	// role's recipient lookup. It carries no default for the same reason
	// REGISTRATION_TOKEN does not: a baked-in one would be public.
	//
	// The api role mounts the internal routes only when it is set, and the
	// smtp role sends it as a bearer token, so both of them require it; the
	// all role, which never makes the HTTP hop, does not. Whenever it is set
	// it must be at least 32 characters and contain no whitespace —
	// app/api's bearer parser refuses a token containing a space or a tab,
	// which would 401 every resolve call and silently defer all inbound mail
	// on a daemon that otherwise looks healthy.
	InternalToken string `conf:"env:INTERNAL_TOKEN,mask"`

	// ResolveTimeout bounds one internal resolve call made by the smtp role.
	// It must be positive on every role that serves SMTP (all and smtp): a
	// non-positive value hands every session an already-expired deadline
	// regardless of who reads it. The ordering rule — strictly shorter than
	// SMTP_OP_TIMEOUT, which is what the SMTP session bounds the same
	// Resolve with — applies only to the smtp role: the all role resolves
	// recipients in-process through pgForward and never constructs a
	// resolverapi.Client, so this setting has no effect there, and a longer
	// value would only be dead time the smtp role's session never waits out.
	ResolveTimeout time.Duration `conf:"env:RESOLVE_TIMEOUT,default:5s"`

	// DatabaseURL is a libpq/pgx connection string. Required by every role
	// that serves the API; the smtp role never opens a pool and must not be
	// given one: the internet-facing process holds no credentials.
	DatabaseURL string `conf:"env:DATABASE_URL,default:postgres://postgres:postgres@localhost:5432/mailvault?sslmode=disable"`

	// DatabaseMigrate applies the embedded migrations at startup. It defaults
	// true because nothing else in this repo applies them — there is no
	// migrate binary, no Makefile target, no init container — so a false
	// default would make the documented "build and run it" deployment produce
	// a daemon that binds both ports, reports healthy, and fails every query
	// against an empty database. Turn it off only when migrations are run out
	// of band (a deploy step, a DBA, or an application role deliberately
	// denied DDL); with it off and the schema missing, that same silent
	// failure is what you get.
	DatabaseMigrate bool `conf:"env:DATABASE_MIGRATE,default:true"`

	SMTPAddress  string `conf:"env:SMTP_ADDRESS,default:0.0.0.0:25"`
	SMTPHostname string `conf:"env:SMTP_HOSTNAME,default:localhost"`

	// SMTPTLSMode is off | starttls | implicit. It has no default that would
	// silently disable TLS on a production port, but "off" is the correct
	// default for a container behind a TLS-terminating relay, which is how
	// MailVault ships.
	SMTPTLSMode string `conf:"env:SMTP_TLS_MODE,default:off"`
	SMTPTLSCert string `conf:"env:SMTP_TLS_CERT"`
	SMTPTLSKey  string `conf:"env:SMTP_TLS_KEY"`

	// SMTPRequireTLS refuses any MAIL FROM sent in the clear with a 530,
	// read by every role that serves SMTP. It defaults true where the
	// anti-spam thresholds default conservative, and the asymmetry is
	// deliberate: a spam false positive silently loses mail from an innocent
	// sender, while a TLS refusal is loud, permanent, and names its own
	// remedy in the reply. The flag exists for operators who
	// disagree.
	//
	// It combines with SMTPTLSMode rather than overriding it. Requiring TLS
	// on a listener that offers none is a startup error outside development
	// — you cannot require what you do not offer — and in development a
	// warning, because that is exactly the shipped default pair and
	// "go run ./cmd/mailvaultd" has to work. smtpConfig projects the two
	// together so app/smtpd, which has no notion of environment and rejects
	// the combination outright, never sees it.
	SMTPRequireTLS bool `conf:"env:SMTP_REQUIRE_TLS,default:true"`

	SMTPMaxMessageBytes int64 `conf:"env:SMTP_MAX_MESSAGE_BYTES,default:26214400"`
	// SMTPMaxHeaderBytes is the largest header a message may have; a larger
	// one is refused with 552 before it is verified. See
	// smtpd.Config.MaxHeaderBytes for why a header has a limit of its own.
	//
	// The default is Postfix's header_size_limit. The cost it bounds grows
	// with the square of this, a third of a second of one processor at the
	// default and forty at a megabyte, so raise it no further than the mail
	// you receive needs.
	SMTPMaxHeaderBytes int64 `conf:"env:SMTP_MAX_HEADER_BYTES,default:102400"`
	// SMTPMaxHeaderFields is the most fields a header may have, refused the
	// same way. See smtpd.Config.MaxHeaderFields. Mail in ordinary use has
	// some tens of fields, and a few hundred after many hops. With both
	// limits at their defaults the costliest header measured took 1.4
	// seconds of one processor to verify; lowering either lowers that.
	SMTPMaxHeaderFields int           `conf:"env:SMTP_MAX_HEADER_FIELDS,default:1000"`
	SMTPMaxRecipients   int           `conf:"env:SMTP_MAX_RECIPIENTS,default:50"`
	SMTPReadTimeout     time.Duration `conf:"env:SMTP_READ_TIMEOUT,default:60s"`
	SMTPWriteTimeout    time.Duration `conf:"env:SMTP_WRITE_TIMEOUT,default:60s"`

	// SMTPRatePerMinute and SMTPRateBurst are the per-IP connection rate limit.
	// Zero disables it.
	SMTPRatePerMinute int `conf:"env:SMTP_RATE_PER_MINUTE,default:60"`
	SMTPRateBurst     int `conf:"env:SMTP_RATE_BURST,default:20"`

	// SMTPMaxConcurrentConnections is the global concurrency cap: the
	// maximum number of SMTP connections open at once, across all source
	// IPs. Zero disables it. It exists alongside the per-IP rate limit
	// above because that limit bounds admission *rate*, not how long an
	// admitted connection may stay open — see limitedListener in
	// app/smtpd/server.go.
	//
	// The default is 10, sized against memory: worst case, every connection
	// reaches DATA at once with a message of SMTP_MAX_MESSAGE_BYTES (25 MiB
	// by default), and one message in flight is held more than once:
	//
	//   - as read from the connection, and that is all for a message that
	//     is only relayed: the relay is sent this server's fields and then
	//     the message, which are never joined;
	//   - as the body posted to an endpoint, one endpoint at a time. For the
	//     raw format that is the message once more, encrypted or not. For
	//     the JSON format it is a payload that carries the message in
	//     base64, a third longer, and its ciphertext beside it;
	//   - as a payload and its ciphertext for each inbox, but only for a
	//     message within INBOX_MAX_MESSAGE_BYTES (5 MiB by default): a longer
	//     one is refused on its length and costs nothing here.
	//
	// The rspamd check reads the message where it is and adds no copy.
	//
	// Measured (BenchmarkSessions in this package, read in docs/running.md),
	// a message of about the maximum size that is only relayed holds a
	// little over twice its size while its connection is in DATA, about
	// 55 MiB, and one that is posted to an encrypting endpoint between four
	// and five times, about 110 MiB: what is held, and as much again that
	// the collector has not yet given back. Ten connections come to about
	// 0.55 GiB of relayed mail and to about 1.1 GiB with endpoints, and
	// both fit a small (2 GB) host with headroom for the OS. Neither leaves
	// room for Postgres, if it is on the same host; budget that separately
	// and lower this if need be. If SMTP_MAX_MESSAGE_BYTES changes, this is
	// the number to reconsider with it: the bound is the product of the two.
	//
	// What Deliver and an inbox deposit allocate on their own is measured by
	// BenchmarkDeliver in domain/forward and BenchmarkDeposit in
	// gateways/depositor.
	SMTPMaxConcurrentConnections int `conf:"env:SMTP_MAX_CONCURRENT_CONNECTIONS,default:10"`

	// SMTPMaxConnectionsPerIP is the per-IP concurrency cap: the maximum
	// number of connections a single source IP may hold open at once,
	// bucketed the same way as the rate limiter (IPv6 masked to its /64).
	// Zero disables it. Without this, SMTPMaxConcurrentConnections alone is a
	// single shared budget that one IP can exhaust, silently starving every
	// other sender for as long as its connections stay open.
	//
	// That only holds while this is lower than the global cap. The default
	// was 10, equal to it, so the per-IP cap could never be the one reached
	// and a single source could still hold every connection. It is now 4:
	// with 10 in total, one source at its cap leaves six for everyone else,
	// and two sources at their caps still leave two. Four parallel
	// connections is more than a server of this size is normally offered by
	// one sender, and a fifth is not a lost message: it is refused at
	// accept and the sender retries it on a later attempt. The figure is
	// reasoned from the global cap, not measured; if the global cap is
	// raised, raise this in proportion rather than leaving it behind, and
	// keep it below the global cap (build warns when it is not).
	SMTPMaxConnectionsPerIP int `conf:"env:SMTP_MAX_CONNECTIONS_PER_IP,default:4"`

	// SMTPMaxConnectionLifetime is an absolute cap on how long an admitted
	// connection may stay open, applied once at accept. Zero or negative
	// disables it. SMTPReadTimeout/SMTPWriteTimeout bound each read or write,
	// not the connection as a whole, so a peer that stays just inside those
	// windows could otherwise hold a connection — and the concurrency slot it
	// occupies — open indefinitely. 5 minutes is long enough to transfer a
	// full SMTP_MAX_MESSAGE_BYTES message over a slow link, short enough that
	// a slowloris-style connection recycles its slot promptly rather than
	// pinning it for the life of the process.
	SMTPMaxConnectionLifetime time.Duration `conf:"env:SMTP_MAX_CONNECTION_LIFETIME,default:5m"`

	// SMTPOpTimeout bounds each database call made during a session.
	SMTPOpTimeout time.Duration `conf:"env:SMTP_OP_TIMEOUT,default:10s"`

	// SMTPDebug logs the raw protocol dialogue, message bodies included. Never
	// enable it in production.
	SMTPDebug bool `conf:"env:SMTP_DEBUG,default:false"`

	// VerifyEnableSPF, VerifyEnableDKIM, VerifyEnableDMARC and
	// VerifyEnableDNSBL each toggle one check in the anti-spam pipeline
	// (domain/verify). All default on: DefaultConfig's own reasoning
	// (domain/verify/config.go) is that a fresh deployment should start with
	// every check enabled and conservative enforcement, not silently skip
	// verification until an operator opts in.
	VerifyEnableSPF   bool `conf:"env:VERIFY_ENABLE_SPF,default:true"`
	VerifyEnableDKIM  bool `conf:"env:VERIFY_ENABLE_DKIM,default:true"`
	VerifyEnableDMARC bool `conf:"env:VERIFY_ENABLE_DMARC,default:true"`
	VerifyEnableDNSBL bool `conf:"env:VERIFY_ENABLE_DNSBL,default:true"`

	// VerifyDNSBLZones and VerifyDNSBLDomainZones are comma-separated lists
	// of blocklist zones queried for the sending IP and the sender's domain
	// respectively, e.g. "zen.spamhaus.org". Both default empty: which
	// blocklist provider to query is an operator's choice — most, including
	// Spamhaus, restrict free public use for commercial senders — not
	// something this deployment bakes in. With VerifyEnableDNSBL true and no
	// zones configured, the check runs and costs nothing until an operator
	// opts into specific zones.
	VerifyDNSBLZones       string `conf:"env:VERIFY_DNSBL_ZONES"`
	VerifyDNSBLDomainZones string `conf:"env:VERIFY_DNSBL_DOMAIN_ZONES"`

	// VerifyDNSBLRejectAt is how many independent blocklist listings force a
	// reject outright (Decide's rule 1). Must be positive: Decide guards
	// len(nil) >= 0 defensively too, but Config.Validate is where an
	// operator's "0 means disabled" mistake should be caught, before it can
	// make every message match rule 1.
	VerifyDNSBLRejectAt int `conf:"env:VERIFY_DNSBL_REJECT_AT,default:2"`

	// VerifyMaxDKIMSignatures caps signature verifications per message. Must
	// be positive: go-msgauth treats zero as unlimited, and each signature
	// costs a DNS lookup, so an unset cap turns a message carrying hundreds
	// of signatures into hundreds of lookups.
	VerifyMaxDKIMSignatures int `conf:"env:VERIFY_MAX_DKIM_SIGNATURES,default:10"`

	// VerifyQuarantineAt and VerifyRejectAt are the score thresholds Decide
	// falls back to when DMARC publishes no enforcing policy. Both must be
	// in [0, 1], and QuarantineAt must not exceed RejectAt, or a message
	// scoring between them would satisfy neither rule's intended ordering.
	VerifyQuarantineAt float64 `conf:"env:VERIFY_QUARANTINE_AT,default:0.5"`
	VerifyRejectAt     float64 `conf:"env:VERIFY_REJECT_AT,default:0.9"`

	// VerifyRejectOnPolicy enforces a published DMARC p=reject with an actual
	// SMTP reject. Defaults false: a fresh deployment quarantines such mail
	// instead, until an operator has watched real traffic and opts in —
	// the same conservative posture domain/verify.DefaultConfig ships.
	VerifyRejectOnPolicy bool `conf:"env:VERIFY_REJECT_ON_POLICY,default:false"`

	// VerifyTimeout bounds the whole verification pipeline, DNS included.
	VerifyTimeout time.Duration `conf:"env:VERIFY_TIMEOUT,default:10s"`

	// VerifyDNSResolver selects the DNS server the verification pipeline
	// queries. Empty (the default) means the system resolver.
	VerifyDNSResolver string `conf:"env:VERIFY_DNS_RESOLVER"`

	// DomainRecheckInterval is how often the TXT record of a verified domain
	// is looked up again. Nothing is taken from a domain whose record is
	// found missing; it is recorded, shown to its account, and is what lets
	// another account that proves its own record open a contest.
	DomainRecheckInterval time.Duration `conf:"env:DOMAIN_RECHECK_INTERVAL,default:24h"`

	// DomainContestWindow is how long the holder of a contested domain has
	// to publish its record again before the domain passes to the account
	// contesting it. Mail for the domain is deferred for as long as the
	// contest is open, so this should stay below the time sending servers
	// keep retrying, which is commonly four or five days.
	DomainContestWindow time.Duration `conf:"env:DOMAIN_CONTEST_WINDOW,default:72h"`

	// VerifyRspamdURL is the base URL of an rspamd instance (e.g.
	// "http://127.0.0.1:11334"). Empty (the default) disables it entirely:
	// no HTTP client is ever constructed and rspamd is never called, so a
	// fresh single-binary deployment runs on authentication and reputation
	// alone — this is the only switch controlling it, unlike
	// SPF/DKIM/DMARC/DNSBL, which each have their own always-present
	// VerifyEnable* toggle.
	VerifyRspamdURL string `conf:"env:VERIFY_RSPAMD_URL"`

	// VerifyRspamdTimeout bounds only the rspamd HTTP call, separately from
	// and shorter than VerifyTimeout above, so a slow or hung rspamd
	// degrades to "no opinion" instead of consuming the whole verification
	// budget an optional filter has no business spending.
	VerifyRspamdTimeout time.Duration `conf:"env:VERIFY_RSPAMD_TIMEOUT,default:2s"`

	// RelayAddress is the upstream SMTP smart host (host:port) that outbound
	// mail is forwarded through. Required outside development by every role
	// that serves SMTP: with no relay configured, every Deliver call would
	// have nowhere to send accepted mail and every message would bounce or
	// hang. The api role forwards nothing, so it needs none.
	RelayAddress string `conf:"env:RELAY_ADDRESS"`

	// RelayTLSMode is off | starttls | implicit, mirroring SMTPTLSMode's
	// three-state shape. Unlike SMTPTLSMode, this defaults to "starttls":
	// this is an outbound connection to an operator-chosen smart host, not an
	// inbound port behind a TLS-terminating proxy, so defaulting to
	// plaintext would silently ship credentials and mail bodies unencrypted
	// to whatever host RELAY_ADDRESS names.
	RelayTLSMode string `conf:"env:RELAY_TLS_MODE,default:starttls"`

	// RelayUsername and RelayPassword authenticate to the relay via AUTH.
	// Empty username disables AUTH entirely (see relaysmtp.Config).
	RelayUsername string `conf:"env:RELAY_USERNAME"`
	RelayPassword string `conf:"env:RELAY_PASSWORD,mask"`

	// RelayTimeout bounds the whole outbound relay transaction. Must be
	// positive: relaysmtp.New rejects any non-positive value itself, but
	// Config.Validate is where an operator's mistake should surface before
	// the daemon ever tries to build a relay client.
	RelayTimeout time.Duration `conf:"env:RELAY_TIMEOUT,default:60s"`

	// SMTPDeliverTimeout bounds the whole inbound-to-outbound delivery path
	// (forwarding included), so it must exceed RelayTimeout — otherwise the
	// delivery deadline could expire before the relay transaction it wraps
	// even times out on its own, turning a normal slow-relay delay into a
	// delivery failure that a longer relay timeout would have tolerated.
	SMTPDeliverTimeout time.Duration `conf:"env:SMTP_DELIVER_TIMEOUT,default:90s"`

	// ForwardBounceAddress is the envelope sender used for forwarded mail.
	// Empty (the default) falls back to "bounces@"+SMTPHostname — see
	// bounceAddress. When set, it must normalise via mailaddr.Normalize:
	// this address is also the one aliases derive delivery from, and a
	// malformed value would only fail once the first bounce needed to be
	// sent, not at startup.
	ForwardBounceAddress string `conf:"env:FORWARD_BOUNCE_ADDRESS"`

	// ForwardMaxReceived is the loop-guard threshold forward.Config.MaxReceived
	// enforces (RFC 5321 §6.3). Must be positive: forward.New already treats
	// non-positive as "use forward.DefaultMaxReceived", but Config.Validate is
	// where an operator's "0 means unlimited" mistake should be caught, before
	// it silently changes the loop guard's threshold to something the
	// operator never chose.
	ForwardMaxReceived int `conf:"env:FORWARD_MAX_RECEIVED,default:25"`

	// RegistrationToken gates who may register an account: when set,
	// POST /v1/register requires it in X-Registration-Token. Empty leaves
	// registration open to anyone who can reach the API. It carries no
	// default because there is no safe one: a baked-in token would be the
	// same "secret" on every deployment that forgot to change it.
	//
	// Outside development a role that serves the API does not start with
	// it empty: see validateRegistration.
	RegistrationToken string `conf:"env:REGISTRATION_TOKEN,mask"`
	// RegistrationOpen is how an operator says that an empty
	// REGISTRATION_TOKEN is meant, outside development: anyone who reaches
	// the API may register. It restricts nothing and is never needed in
	// development, where a server is open with nothing set.
	RegistrationOpen bool `conf:"env:REGISTRATION_OPEN,default:false"`

	// MTASTSMX, when non-empty, makes the api role publish an MTA-STS policy
	// (RFC 8461) at /.well-known/mta-sts.txt naming these MX hostname
	// patterns — a comma-separated list such as "mx.example.com" or
	// "mx.example.com,*.backup.example.com". MTA-STS is how a receiving
	// domain tells the world's sending servers that mail for it must travel
	// over verified TLS to exactly these hosts, which closes the two attacks
	// STARTTLS alone leaves open: a network attacker stripping the STARTTLS
	// offer, and a DNS attacker pointing the MX record somewhere else. The
	// policy only takes effect once DNS also carries an _mta-sts TXT record
	// (see docs/running.md), and it only means anything served from a host
	// named mta-sts.<domain> over a certificate-validated HTTPS connection.
	// Empty — the default — publishes nothing: naming the wrong MX in an
	// enforce-mode policy stops inbound mail dead, so it has to be a choice.
	MTASTSMX string `conf:"env:MTA_STS_MX"`

	// MTASTSMode is the published policy's mode: testing, enforce or none
	// (RFC 8461 §3.2, §5). "testing" asks senders to keep delivering when
	// the policy would fail and report the failure instead (via TLS-RPT,
	// RFC 8460), and is the default because it is how an operator finds out
	// the policy is right before "enforce" makes a mistake in it fatal.
	// Changing this changes the policy document, and RFC 8461 §3.1 requires
	// the id in the _mta-sts TXT record to change with it or senders keep
	// their cached copy until max_age runs out.
	MTASTSMode string `conf:"env:MTA_STS_MODE,default:testing"`

	// MTASTSMaxAge is how long, in seconds, a sender may cache the policy:
	// 0 to 31557600 (RFC 8461 §3.2). A day is the default; it bounds how
	// long a wrong policy keeps biting while still surviving a short outage
	// of the policy host, and it is what Gmail itself publishes.
	MTASTSMaxAge int `conf:"env:MTA_STS_MAX_AGE,default:86400"`

	// WebhookSigningKey is the base64 32-byte Ed25519 seed that signs every
	// webhook payload and every verification challenge. Required outside
	// development on any role that delivers to endpoints (all, smtp);
	// optional on api, which uses it only to publish the matching public key
	// at /.well-known/mailvault-webhook-keys.
	//
	// It has no default for the same reason INTERNAL_TOKEN has none: a
	// baked-in signing key would let anyone forge deliveries to every
	// MailVault customer. Generate one with:
	//
	//	head -c 32 /dev/urandom | base64
	//
	// The api and smtp roles of one deployment MUST be given the same value,
	// or receivers will verify against a key that did not sign: the smtp
	// role signs with the private half and the api role publishes the public
	// half, and nothing at runtime can notice that the two disagree.
	//
	// Empty is tolerated in development, the same way an empty RELAY_ADDRESS
	// is, so "go run ./cmd/mailvaultd" works with nothing configured. The
	// consequence is loud rather than silent: build wires no poster and
	// mounts no /v1/endpoints, so no endpoint can be created, let alone
	// silently skipped at delivery.
	WebhookSigningKey string `conf:"env:WEBHOOK_SIGNING_KEY,mask"`

	// WebhookSigningKeyID names the key in the signature header (k=) and in
	// the published key set, so rotation is: publish a second key, switch
	// the signer, retire the first once receivers have refetched.
	//
	// It may contain neither "," nor "=": websign.Sign formats the header as
	// "t=<unix>,k=<id>,v1=<sig>", so either character restructures a header
	// every receiver parses — silently, since the result is still a
	// well-formed comma-keyed list naming a different key, or none.
	WebhookSigningKeyID string `conf:"env:WEBHOOK_SIGNING_KEY_ID,default:1"`

	// WebhookTimeout bounds one POST to one endpoint. It is spent inside the
	// SMTP transaction — the sending MTA is waiting — so it interacts with
	// SMTP_WRITE_TIMEOUT and with SMTP_DELIVER_TIMEOUT: an address with three
	// endpoints can spend three times this before the relay is even tried.
	WebhookTimeout time.Duration `conf:"env:WEBHOOK_TIMEOUT,default:10s"`

	// WebhookMaxBytes caps the posted body after encryption. The default
	// matches SMTP_MAX_MESSAGE_BYTES, so it is inert unless lowered.
	// Exceeding it is a permanent failure: the sender gets a bounce it can
	// see rather than days of silent 451s for a message that will never fit.
	WebhookMaxBytes int64 `conf:"env:WEBHOOK_MAX_BYTES,default:26214400"`

	// WebhookAllowInsecure permits http:// endpoints. Development only; it
	// logs a warning naming itself at startup.
	WebhookAllowInsecure bool `conf:"env:WEBHOOK_ALLOW_INSECURE,default:false"`

	// WebhookAllowPrivate disables endpoint address screening entirely,
	// which removes the SSRF defence. It exists so a developer can point an
	// endpoint at localhost, and Validate refuses it outside development.
	WebhookAllowPrivate bool `conf:"env:WEBHOOK_ALLOW_PRIVATE,default:false"`

	// WebhookDenyCIDRs are blocked in addition to the built-in loopback,
	// private, link-local and multicast predicates. The defaults are
	// carrier-grade NAT and IPv6 unique-local, which net's predicates do not
	// cover and which routinely front internal infrastructure.
	//
	// It deliberately carries NO `default:` tag, and the default lives in
	// webhookDenyCIDRs() instead. conf/v3 splits a struct tag's options on
	// commas, so `default:100.64.0.0/10,fc00::/7` is read as the single
	// value "100.64.0.0/10" and the IPv6 unique-local range disappears with
	// no error — verified empirically against conf/v3, and pinned by
	// TestConfig_WebhookDenyCIDRsDefaultCarriesBothRanges. A silently
	// half-applied SSRF deny list is exactly the kind of failure that is
	// only discovered from an incident.
	//
	// Setting it replaces the default outright rather than adding to it;
	// setting it empty keeps the default, so those two ranges are a floor
	// unless an operator deliberately names a different list.
	WebhookDenyCIDRs string `conf:"env:WEBHOOK_DENY_CIDRS"`

	// InboxMaxMessageBytes is the largest ciphertext one inbox message may
	// be. Exceeding it is a permanent failure: the sender gets a bounce. It
	// is far below SMTP_MAX_MESSAGE_BYTES because inbox mail is stored in
	// Postgres. In a split deployment the smtp role applies it before it
	// sends the message and the api role when it stores it, so give both the
	// same value.
	InboxMaxMessageBytes int64 `conf:"env:INBOX_MAX_MESSAGE_BYTES,default:5242880"`

	// InboxMaxMessages is how many messages one inbox may hold. A full inbox
	// defers new mail with 451 until messages are deleted or expire.
	InboxMaxMessages int `conf:"env:INBOX_MAX_MESSAGES,default:1000"`

	// InboxMaxBytes is how many bytes of ciphertext one inbox may hold. A
	// full inbox behaves as for InboxMaxMessages.
	InboxMaxBytes int64 `conf:"env:INBOX_MAX_BYTES,default:104857600"`

	// InboxRetention is the age at which an inbox message is deleted. There
	// is no trash and no way to turn expiry off.
	InboxRetention time.Duration `conf:"env:INBOX_RETENTION,default:168h"`

	// InboxMaxWait is the longest a message listing is held open waiting for
	// mail; a longer ?wait= is clamped to it. Keep it below the idle timeout
	// of any proxy in front of the API, commonly 60s, or the proxy cuts the
	// request and the client sees a gateway error.
	InboxMaxWait time.Duration `conf:"env:INBOX_MAX_WAIT,default:30s"`

	// InboxPollInterval is how often a held listing re-checks the database,
	// one indexed query each time.
	InboxPollInterval time.Duration `conf:"env:INBOX_POLL_INTERVAL,default:1s"`

	// InboxMaxWaitsPerUser is how many listings one user may hold open at
	// once, per process. Over it the API answers 429.
	InboxMaxWaitsPerUser int `conf:"env:INBOX_MAX_WAITS_PER_USER,default:20"`

	// InboxMaxPerUser is how many inboxes one user may own.
	InboxMaxPerUser int `conf:"env:INBOX_MAX_PER_USER,default:10"`
}

// role returns the effective ROLE. An empty Role means roleAll: conf fills
// the default before anything else runs, so a Config that reaches this with
// an empty Role was built in code — a test, or a future caller — and must
// get the single-process behaviour that predates the split rather than a
// daemon that serves neither half.
func (c *Config) role() string {
	if c.Role == "" {
		return roleAll
	}
	return c.Role
}

// roleServesAPI reports whether this role runs the management API and owns
// the database: the pool, the migrations, and the accounts and routing use
// cases hang off it.
func (c *Config) roleServesAPI() bool {
	r := c.role()
	return r == roleAll || r == roleAPI
}

// roleServesSMTP reports whether this role binds the mail port: the relay,
// the recipient resolver, the forwarding use case and the SMTP listener hang
// off it.
func (c *Config) roleServesSMTP() bool {
	r := c.role()
	return r == roleAll || r == roleSMTP
}

// requireTLSWithoutTLS reports whether this configuration asks for TLS to be
// required on a listener configured to offer none. It is a startup error
// outside development and a warning inside it; both callers share
// this predicate so the two can never drift apart.
func (c *Config) requireTLSWithoutTLS() bool {
	return c.roleServesSMTP() && c.SMTPRequireTLS && smtpd.TLSMode(c.SMTPTLSMode) == smtpd.TLSOff
}

// Load populates the Config from environment variables under the given prefix.
func (c *Config) Load(prefix string) error {
	if help, err := conf.Parse(prefix, c); err != nil {
		if errors.Is(err, conf.ErrHelpWanted) {
			fmt.Println(help)
			return err
		}
		return err
	}
	return c.Validate()
}

// Validate rejects settings that would produce a daemon that runs but cannot
// do its job.
//
// It judges only what the role reads. The two halves of a split deployment
// are commonly given one environment, and a value that would break the SMTP
// listener is no reason for the api role to refuse to start: it never builds
// one. So the checks are grouped by what they belong to, and a group runs
// only on the roles that construct that part in build. A setting read on
// both sides of the split is checked on both.
func (c *Config) Validate() error {
	// Every role serves HTTP, resolves DNS, and screens or calls webhook
	// URLs: the smtp role to deliver, the api role to challenge an endpoint.
	checks := []func() error{c.validateCommon, c.validateWebhook}
	if c.roleServesSMTP() {
		checks = append(checks, c.validateSMTP, c.validateVerify, c.validateRelay)
	}
	if c.roleServesAPI() {
		checks = append(checks, c.validateInbox, c.validateDomains, c.validateRegistration)
	} else {
		// Without the API there are no inboxes to size or expire, but a
		// message is still encrypted and measured here before it is sent
		// to the api role to store.
		checks = append(checks, c.validateDeposit)
	}
	// The role itself last, as before: an unknown ROLE serves nothing, so
	// only the checks every role shares have run by the time it is refused.
	checks = append(checks, c.validateRole)
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// validateCommon checks what every role reads.
func (c *Config) validateCommon() error {
	// A non-positive shutdown timeout hands run's shutdown logic an
	// already-expired (or instantly-expiring) context, so both servers see
	// their deadline blown before shutdown ever had a chance to drain
	// anything — a guaranteed non-zero exit on every ordinary SIGTERM.
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("SHUTDOWN_TIMEOUT must be positive, got %s", c.ShutdownTimeout)
	}
	// Zero is not a default to net/http: it means no timeout, the unbounded
	// read and the idle connection that never closes. Every role serves
	// HTTP, if only /healthz, so these apply to all of them.
	if c.HTTPReadTimeout <= 0 {
		return fmt.Errorf("HTTP_READ_TIMEOUT must be positive, got %s", c.HTTPReadTimeout)
	}
	if c.HTTPIdleTimeout <= 0 {
		return fmt.Errorf("HTTP_IDLE_TIMEOUT must be positive, got %s", c.HTTPIdleTimeout)
	}
	// A host with no port (e.g. a bare "8.8.8.8", a natural typo for the
	// "host:port" net.Dial expects) makes every dial the verification
	// resolver attempts fail with "missing port in address" — every check
	// temp-errors and the daemon 451s all inbound mail while starting up
	// cleanly, the same silent-total-outage class VerifyTimeout's guard
	// above exists to catch. Empty is fine: it means the system resolver.
	if c.VerifyDNSResolver != "" {
		if _, _, err := net.SplitHostPort(c.VerifyDNSResolver); err != nil {
			return fmt.Errorf("VERIFY_DNS_RESOLVER must be host:port, got %q: %w", c.VerifyDNSResolver, err)
		}
	}
	// A mode outside the three RFC 8461 defines makes the published policy
	// unparseable, which a sender treats as no policy at all — the operator
	// believes enforcement is on while every protection it buys is off.
	// Empty is accepted as the shipped default the same way an empty Role
	// is: see mtaSTSMode.
	switch c.mtaSTSMode() {
	case mtaSTSModeEnforce, mtaSTSModeTesting, mtaSTSModeNone:
	default:
		return fmt.Errorf("MTA_STS_MODE must be one of enforce, testing, none, got %q", c.MTASTSMode)
	}
	// RFC 8461 §3.2 bounds max_age to a year; outside that the policy is
	// invalid and, as above, silently ignored by every sender.
	if c.MTASTSMaxAge < 0 || c.MTASTSMaxAge > mtaSTSMaxAgeLimit {
		return fmt.Errorf("MTA_STS_MAX_AGE must be in [0, %d] seconds, got %d", mtaSTSMaxAgeLimit, c.MTASTSMaxAge)
	}
	// The MX patterns are rendered into a document other mail servers parse
	// and act on; mtaSTSMXPatterns rejects anything that could not be a
	// hostname pattern, including a line break that would inject lines.
	if _, err := c.mtaSTSMXPatterns(); err != nil {
		return fmt.Errorf("MTA_STS_MX is invalid: %w", err)
	}
	return nil
}

// validateSMTP checks the SMTP listener's settings, on the roles that bind
// the mail port.
func (c *Config) validateSMTP() error {
	// A negative burst makes the rate limiter deny every connection: the bucket
	// starts below one token and never refills past its own ceiling. A
	// non-positive SMTPRatePerMinute is NOT an error — that is the documented
	// way to disable limiting entirely.
	if c.SMTPRateBurst < 0 {
		return fmt.Errorf("SMTP_RATE_BURST must not be negative, got %d", c.SMTPRateBurst)
	}
	// A negative cap has no sane interpretation the way zero does (zero is the
	// documented "disabled"); limitedListener treats anything <= 0 as
	// disabled, so a negative value would silently disable the cap instead of
	// rejecting the operator's mistake.
	if c.SMTPMaxConcurrentConnections < 0 {
		return fmt.Errorf("SMTP_MAX_CONCURRENT_CONNECTIONS must not be negative, got %d", c.SMTPMaxConcurrentConnections)
	}
	// Same reasoning as SMTP_MAX_CONCURRENT_CONNECTIONS above: zero is the
	// documented "disabled", so only negative is a mistake worth rejecting.
	if c.SMTPMaxConnectionsPerIP < 0 {
		return fmt.Errorf("SMTP_MAX_CONNECTIONS_PER_IP must not be negative, got %d", c.SMTPMaxConnectionsPerIP)
	}
	// Same shape again: zero disables the lifetime cap by design (see its
	// field doc comment), so only negative needs rejecting here.
	if c.SMTPMaxConnectionLifetime < 0 {
		return fmt.Errorf("SMTP_MAX_CONNECTION_LIFETIME must not be negative, got %s", c.SMTPMaxConnectionLifetime)
	}
	// A non-positive op timeout hands every per-command context.WithTimeout
	// call in app/smtpd an already-expired context, so every Resolve and
	// Deliver fails instantly — the daemon logs and health-checks normally
	// while 451-ing all inbound mail.
	if c.SMTPOpTimeout <= 0 {
		return fmt.Errorf("SMTP_OP_TIMEOUT must be positive, got %s", c.SMTPOpTimeout)
	}
	// go-smtp treats a zero MaxMessageBytes as unlimited, not "use the
	// default", so a non-positive value silently removes the per-connection
	// read limit instead of applying one.
	if c.SMTPMaxMessageBytes <= 0 {
		return fmt.Errorf("SMTP_MAX_MESSAGE_BYTES must be positive, got %d", c.SMTPMaxMessageBytes)
	}
	// Zero would be no limit at all, which is the one thing this setting
	// exists to rule out.
	if c.SMTPMaxHeaderBytes <= 0 {
		return fmt.Errorf("SMTP_MAX_HEADER_BYTES must be positive, got %d", c.SMTPMaxHeaderBytes)
	}
	if c.SMTPMaxHeaderFields <= 0 {
		return fmt.Errorf("SMTP_MAX_HEADER_FIELDS must be positive, got %d", c.SMTPMaxHeaderFields)
	}
	return nil
}

// validateVerify checks the anti-spam pipeline, which runs inside the SMTP
// session and nowhere else. VERIFY_DNS_RESOLVER is not here: the api role
// resolves through it too, to verify a domain's TXT record.
func (c *Config) validateVerify() error {
	// go-msgauth treats zero as "unlimited" for MaxVerifications, turning a
	// message carrying hundreds of signatures into hundreds of DNS lookups —
	// see domain/verify/config.go's identical reasoning for its own default.
	if c.VerifyMaxDKIMSignatures <= 0 {
		return fmt.Errorf("VERIFY_MAX_DKIM_SIGNATURES must be positive, got %d", c.VerifyMaxDKIMSignatures)
	}
	// len(nil) >= 0 is true, so a zero here would make Decide's rule 1 match
	// every message — including a clean DMARC pass with no listings at all —
	// before any later rule gets a chance to run. Decide guards this
	// defensively too (domain/verify/action.go), but this is where an
	// operator's "0 means disabled" mistake should be caught.
	if c.VerifyDNSBLRejectAt <= 0 {
		return fmt.Errorf("VERIFY_DNSBL_REJECT_AT must be positive, got %d", c.VerifyDNSBLRejectAt)
	}
	// With both SPF and DKIM off, no identifier can ever align for DMARC, so
	// every message from a domain that publishes DMARC lands on
	// DMARCResult.Status == StatusFail — wholesale quarantine (or reject) of
	// all mail from Gmail, Microsoft, and every p=reject sender. This looks
	// like a reasonable configuration (three independent toggles, all
	// individually valid) but is catastrophic in combination, exactly the
	// kind of mistake Validate exists to catch before it reaches production.
	if c.VerifyEnableDMARC && !c.VerifyEnableSPF && !c.VerifyEnableDKIM {
		return fmt.Errorf("VERIFY_ENABLE_DMARC requires VERIFY_ENABLE_SPF or VERIFY_ENABLE_DKIM to be enabled")
	}
	if c.VerifyQuarantineAt < 0 || c.VerifyQuarantineAt > 1 {
		return fmt.Errorf("VERIFY_QUARANTINE_AT must be in [0, 1], got %v", c.VerifyQuarantineAt)
	}
	if c.VerifyRejectAt < 0 || c.VerifyRejectAt > 1 {
		return fmt.Errorf("VERIFY_REJECT_AT must be in [0, 1], got %v", c.VerifyRejectAt)
	}
	// A quarantine threshold above the reject threshold would mean a message
	// good enough to escape quarantine could still be rejected outright —
	// the two rules' intended ordering (Decide's rules 9-10) inverted.
	if c.VerifyQuarantineAt > c.VerifyRejectAt {
		return fmt.Errorf("VERIFY_QUARANTINE_AT (%v) must not exceed VERIFY_REJECT_AT (%v)", c.VerifyQuarantineAt, c.VerifyRejectAt)
	}
	// context.WithTimeout(ctx, 0) yields an already-expired context — the
	// identical failure mode SMTP_OP_TIMEOUT's guard above prevents. Every
	// check inside Verify would report StatusTempError before it could even
	// start, Decide's ladder would return ActionTempFail every time, and the
	// daemon would 451 all inbound mail while looking perfectly healthy.
	if c.VerifyTimeout <= 0 {
		return fmt.Errorf("VERIFY_TIMEOUT must be positive, got %s", c.VerifyTimeout)
	}
	// VerifyRspamdTimeout only matters once rspamd is actually configured;
	// with VerifyRspamdURL empty, verify.New never constructs an HTTP
	// client at all, so a bad timeout value here would be silently inert
	// anyway — nothing worth rejecting a deployment over.
	if c.VerifyRspamdURL != "" {
		// The same already-expired-context failure mode SMTP_OP_TIMEOUT and
		// VERIFY_TIMEOUT's guards exist to catch, applied to rspamd's own
		// timeout: context.WithTimeout(ctx, 0) never lets the request happen
		// at all, so every message would silently get rspamd's "no opinion"
		// treatment forever, defeating the point of turning it on.
		if c.VerifyRspamdTimeout <= 0 {
			return fmt.Errorf("VERIFY_RSPAMD_TIMEOUT must be positive, got %s", c.VerifyRspamdTimeout)
		}
		// The whole reason rspamd gets its own, separate timeout (see its
		// field doc comment, and domain/verify/config.go's RspamdTimeout) is
		// so a slow rspamd degrades to "no opinion" well before it could
		// consume VerifyTimeout's DNS-heavy budget. A value that isn't
		// actually shorter defeats that; catching it here is cheaper than
		// finding out from a production deployment where every message
		// times out on rspamd, at the pipeline's expense, on a busy day.
		if c.VerifyRspamdTimeout >= c.VerifyTimeout {
			return fmt.Errorf("VERIFY_RSPAMD_TIMEOUT (%s) must be shorter than VERIFY_TIMEOUT (%s)", c.VerifyRspamdTimeout, c.VerifyTimeout)
		}
	}
	return nil
}

// validateRelay checks the smart host and the forwarding that hands mail to
// it, both of which exist only where mail is accepted.
func (c *Config) validateRelay() error {
	// With no relay configured, every accepted message has nowhere to be
	// forwarded — every Deliver call would fail or hang forever. development
	// is exempt so a local/offline dev loop needs no relay at all, and so is
	// every role that binds no mail port: the api role forwards nothing, so
	// failing its deployment over a smart host it never dials would be a
	// guard with no failure behind it.
	if c.RelayAddress == "" {
		if c.roleServesSMTP() && c.Environment != "development" {
			return fmt.Errorf("RELAY_ADDRESS is required outside development when ROLE serves SMTP")
		}
	} else if _, _, err := net.SplitHostPort(c.RelayAddress); err != nil {
		// A bare host with no port is a natural typo and makes relaysmtp.New's
		// own net.SplitHostPort call fail identically, just later and with a
		// less specific error — catching it here at startup is cheaper than
		// discovering it from the first delivery attempt.
		return fmt.Errorf("RELAY_ADDRESS must be host:port, got %q: %w", c.RelayAddress, err)
	}
	// Only these three values are meaningful to relaysmtp.Client; anything
	// else reaches relaysmtp.New's own switch and fails there instead,
	// after a relay client was already partway through being built.
	switch c.RelayTLSMode {
	case "off", "starttls", "implicit":
	default:
		return fmt.Errorf("RELAY_TLS_MODE must be one of off, starttls, implicit, got %q", c.RelayTLSMode)
	}
	// A non-positive relay timeout hands relaysmtp.Client's transaction an
	// already-expired (or unbounded) deadline; relaysmtp.New rejects zero
	// itself, but this is where an operator's mistake should be caught
	// before the daemon ever attempts to build a relay client.
	if c.RelayTimeout <= 0 {
		return fmt.Errorf("RELAY_TIMEOUT must be positive, got %s", c.RelayTimeout)
	}
	// The delivery timeout wraps the relay transaction it invokes, so a
	// deadline that does not exceed RelayTimeout could expire before the
	// relay call it is supposed to bound ever gets the chance to time out on
	// its own — turning an ordinary slow relay into a delivery failure that
	// a longer deliver timeout would have tolerated.
	if c.SMTPDeliverTimeout <= c.RelayTimeout {
		return fmt.Errorf("SMTP_DELIVER_TIMEOUT (%s) must be greater than RELAY_TIMEOUT (%s)", c.SMTPDeliverTimeout, c.RelayTimeout)
	}
	// forward.New already treats non-positive as "use DefaultMaxReceived",
	// but an operator writing 0 almost certainly means "unlimited", not
	// "use the default" — Config.Validate is where that mistake should
	// surface, before it silently changes the loop guard's threshold.
	if c.ForwardMaxReceived <= 0 {
		return fmt.Errorf("FORWARD_MAX_RECEIVED must be positive, got %d", c.ForwardMaxReceived)
	}
	// A malformed bounce address would only fail once the first bounce
	// needed to be sent — surfacing it at startup instead is cheaper than
	// discovering it from a production delivery failure.
	if c.ForwardBounceAddress != "" {
		if _, err := mailaddr.Normalize(c.ForwardBounceAddress); err != nil {
			return fmt.Errorf("FORWARD_BOUNCE_ADDRESS is invalid: %w", err)
		}
	}
	return nil
}

// webhookDefaultDenyCIDRs is WEBHOOK_DENY_CIDRS' default, kept here rather
// than in the struct tag: conf/v3 splits tag options on commas, so a
// two-entry default written into the tag silently becomes a one-entry one.
// See the WebhookDenyCIDRs field comment.
var webhookDefaultDenyCIDRs = []string{"100.64.0.0/10", "fc00::/7"}

// webhookDenyCIDRs is the effective deny list: the operator's, or the
// default when they named none. Same shape as bounceAddress and mtaSTSMode —
// the setting's fallback lives in one function both Validate and build read,
// so neither can apply a different one.
func (c *Config) webhookDenyCIDRs() []string {
	if cidrs := splitCommaList(c.WebhookDenyCIDRs); len(cidrs) > 0 {
		return cidrs
	}
	return append([]string(nil), webhookDefaultDenyCIDRs...)
}

// webhookKeyIDSeparators are the two characters a signing key id may not
// contain. websign.Sign formats "t=<unix>,k=<id>,v1=<sig>", so either one
// restructures the header into something a receiver parses successfully and
// reads wrongly — a different key id, or no v1 at all. The signer cannot
// report this usefully at startup, so config is where it is caught.
const webhookKeyIDSeparators = ",="

// deliversToEndpoints reports whether this role actually posts to customer
// endpoints. It is roleServesSMTP: delivery happens wherever Deliver runs,
// which is the all and smtp roles. The api role only publishes the public
// key and runs the verification handshake.
func (c *Config) deliversToEndpoints() bool { return c.roleServesSMTP() }

// validateWebhook checks the WEBHOOK_* settings, on every role: each builds
// the egress screen, and builds the signer and poster when a key is set. The
// one rule that depends on the role, that the key is required where mail is
// delivered, is inside.
func (c *Config) validateWebhook() error {
	// Nothing signs without a key id, and a key id carrying a header
	// separator is worse than a missing one: the header still parses.
	if strings.ContainsAny(c.WebhookSigningKeyID, webhookKeyIDSeparators) {
		return fmt.Errorf("WEBHOOK_SIGNING_KEY_ID must not contain %q or %q, got %q",
			",", "=", c.WebhookSigningKeyID)
	}
	if c.WebhookSigningKey != "" && c.WebhookSigningKeyID == "" {
		return fmt.Errorf("WEBHOOK_SIGNING_KEY_ID is required when WEBHOOK_SIGNING_KEY is set")
	}
	// Required where endpoints are actually delivered to, outside
	// development — the same exemption and the same reasoning as
	// RELAY_ADDRESS. A development daemon with no key wires no poster and
	// mounts no /v1/endpoints, so endpoints cannot be created at all; a
	// production daemon must never reach that state, because endpoints that
	// already exist in the database would then permanently fail delivery.
	if c.WebhookSigningKey == "" {
		if c.deliversToEndpoints() && c.Environment != "development" {
			return fmt.Errorf("WEBHOOK_SIGNING_KEY is required outside development when ROLE serves SMTP")
		}
	} else {
		// websign.NewSigner rejects both of these itself, but only after
		// build has already opened a database pool and applied migrations —
		// and a base64 typo in a masked secret is exactly the mistake worth
		// naming at startup rather than from a stack trace.
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.WebhookSigningKey))
		if err != nil {
			return fmt.Errorf("WEBHOOK_SIGNING_KEY must be base64: %w", err)
		}
		if len(seed) != ed25519.SeedSize {
			return fmt.Errorf("WEBHOOK_SIGNING_KEY must decode to %d bytes, got %d",
				ed25519.SeedSize, len(seed))
		}
	}
	// egress.New treats a non-positive timeout as "use 10s", so a zero here
	// would silently use a value the operator did not choose — and this one
	// is spent inside the SMTP transaction, where the sending MTA is waiting.
	if c.WebhookTimeout <= 0 {
		return fmt.Errorf("WEBHOOK_TIMEOUT must be positive, got %s", c.WebhookTimeout)
	}
	// gateways/poster/http refuses a non-positive max itself; catching it
	// here means the operator learns at startup rather than from every
	// delivery failing permanently, which is a bounce the sender sees.
	if c.WebhookMaxBytes <= 0 {
		return fmt.Errorf("WEBHOOK_MAX_BYTES must be positive, got %d", c.WebhookMaxBytes)
	}
	// A malformed entry makes egress.New fail at startup anyway, but with a
	// message naming the library rather than the setting.
	for _, raw := range c.webhookDenyCIDRs() {
		if _, _, err := net.ParseCIDR(raw); err != nil {
			return fmt.Errorf("WEBHOOK_DENY_CIDRS entry %q is not a CIDR: %w", raw, err)
		}
	}
	// This one removes the SSRF defence entirely: with it on, an endpoint
	// URL pointing at 169.254.169.254 or at a service inside the cluster is
	// dialled without complaint. It exists so a developer can point an
	// endpoint at localhost, and nothing about a production deployment
	// justifies it.
	if c.WebhookAllowPrivate && c.Environment != "development" {
		return fmt.Errorf("WEBHOOK_ALLOW_PRIVATE is only permitted in development: " +
			"it disables endpoint address screening entirely")
	}
	return nil
}

// validateDeposit checks the one INBOX_* setting read wherever a message is
// deposited, which includes the smtp role: its depositor refuses a message
// whose ciphertext is larger than this before sending it to the api role.
func (c *Config) validateDeposit() error {
	if c.InboxMaxMessageBytes <= 0 {
		return fmt.Errorf("INBOX_MAX_MESSAGE_BYTES must be positive, got %d", c.InboxMaxMessageBytes)
	}
	return nil
}

// validateInbox checks the INBOX_* settings, on the roles that store and
// serve inboxes. domain/inbox trusts what it is given, so this is the only
// guard: nothing further down refuses these.
func (c *Config) validateInbox() error {
	if c.InboxMaxBytes <= 0 {
		return fmt.Errorf("INBOX_MAX_BYTES must be positive, got %d", c.InboxMaxBytes)
	}
	if err := c.validateDeposit(); err != nil {
		return err
	}
	// A message between the two would be deferred as "inbox full" by an empty
	// inbox, and retried for days, instead of bouncing.
	if c.InboxMaxMessageBytes > c.InboxMaxBytes {
		return fmt.Errorf("INBOX_MAX_MESSAGE_BYTES (%d) must not exceed INBOX_MAX_BYTES (%d)",
			c.InboxMaxMessageBytes, c.InboxMaxBytes)
	}
	// Zero would not mean "unlimited": every inbox would always be full.
	if c.InboxMaxMessages <= 0 {
		return fmt.Errorf("INBOX_MAX_MESSAGES must be positive, got %d", c.InboxMaxMessages)
	}
	// Zero would not mean "keep forever": the expiry job would delete every
	// message in every inbox.
	if c.InboxRetention <= 0 {
		return fmt.Errorf("INBOX_RETENTION must be positive, got %s", c.InboxRetention)
	}
	// ?wait= is in whole seconds, so nothing below one can be asked for.
	if c.InboxMaxWait < time.Second {
		return fmt.Errorf("INBOX_MAX_WAIT must be at least 1s, got %s", c.InboxMaxWait)
	}
	// Zero would query the database in a tight loop for as long as a listing
	// is held.
	if c.InboxPollInterval <= 0 {
		return fmt.Errorf("INBOX_POLL_INTERVAL must be positive, got %s", c.InboxPollInterval)
	}
	// Above the longest wait, a held listing would end before its first
	// re-check and never see mail that arrived during it.
	if c.InboxPollInterval > c.InboxMaxWait {
		return fmt.Errorf("INBOX_POLL_INTERVAL (%s) must not exceed INBOX_MAX_WAIT (%s)",
			c.InboxPollInterval, c.InboxMaxWait)
	}
	// Zero would answer every waiting listing with 429.
	if c.InboxMaxWaitsPerUser <= 0 {
		return fmt.Errorf("INBOX_MAX_WAITS_PER_USER must be positive, got %d", c.InboxMaxWaitsPerUser)
	}
	// Zero would refuse every new inbox.
	if c.InboxMaxPerUser <= 0 {
		return fmt.Errorf("INBOX_MAX_PER_USER must be positive, got %d", c.InboxMaxPerUser)
	}
	return nil
}

// inboxConfig projects the daemon settings onto domain/inbox's Config. build
// adds ValidateRecipient, which is not a setting.
func (c *Config) inboxConfig() inbox.Config {
	return inbox.Config{
		MaxMessageBytes: c.InboxMaxMessageBytes,
		MaxMessages:     c.InboxMaxMessages,
		MaxBytes:        c.InboxMaxBytes,
		Retention:       c.InboxRetention,
		MaxWait:         c.InboxMaxWait,
		PollInterval:    c.InboxPollInterval,
		MaxWaitsPerUser: c.InboxMaxWaitsPerUser,
		MaxPerUser:      c.InboxMaxPerUser,
	}
}

// egressConfig projects the daemon settings onto the SSRF-screening egress
// guard's config. The deny list goes through webhookDenyCIDRs so build and
// Validate can never disagree about what the default is.
func (c *Config) egressConfig() egress.Config {
	return egress.Config{
		DenyCIDRs:     c.webhookDenyCIDRs(),
		AllowInsecure: c.WebhookAllowInsecure,
		AllowPrivate:  c.WebhookAllowPrivate,
		Timeout:       c.WebhookTimeout,
	}
}

// validateRole checks ROLE and the four settings that only mean anything
// once a deployment is split. It is separate
// from Validate purely so neither function becomes a wall.
func (c *Config) validateRole() error {
	switch c.role() {
	case roleAll, roleAPI, roleSMTP:
	default:
		return fmt.Errorf("ROLE must be one of %s, %s, %s, got %q", roleAll, roleAPI, roleSMTP, c.Role)
	}
	// pgxpool.New parses an empty DSN happily and then dials the libpq
	// defaults, so an operator who cleared DATABASE_URL for the smtp role
	// and reused the same environment for the api role would get a pool
	// pointed at whatever is listening on the local socket, not a startup
	// failure.
	if c.roleServesAPI() && c.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required when ROLE serves the API")
	}
	// The api role mounts /internal/v1/* only when the token is set, and the
	// smtp role has nothing else to authenticate with; a split deployment
	// missing it is one where no recipient can ever be resolved.
	if c.InternalToken == "" {
		if c.role() != roleAll {
			return fmt.Errorf("INTERNAL_TOKEN is required when ROLE is %s or %s", roleAPI, roleSMTP)
		}
	} else {
		if len(c.InternalToken) < internalTokenMinLength {
			return fmt.Errorf("INTERNAL_TOKEN must be at least %d characters, got %d",
				internalTokenMinLength, len(c.InternalToken))
		}
		// app/api's bearer parser refuses any token containing a space or a
		// tab (bearerToken, app/api/middleware.go), so a token with one in
		// it 401s every resolve call — which app/smtpd maps to a 451, so the
		// daemon starts, binds, reports healthy and defers every message
		// while the operator's environment looks exactly right. Any
		// whitespace is rejected, not just the two characters that parser
		// checks: none of the rest can survive an HTTP header intact
		// either, and "no whitespace" is a rule an operator can hold.
		if strings.ContainsFunc(c.InternalToken, unicode.IsSpace) {
			return fmt.Errorf("INTERNAL_TOKEN must not contain whitespace")
		}
	}
	// resolverapi.New rejects each of these itself, but only after build has
	// already opened a relay connection's worth of work — and an SMTP role
	// that cannot reach the API tempfails every message it accepts.
	if c.role() == roleSMTP {
		u, err := url.Parse(c.APIURL)
		if err != nil {
			return fmt.Errorf("API_URL is not a valid url: %w", err)
		}
		if !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("API_URL must be an absolute http or https url with a host when ROLE is %s, got %q",
				roleSMTP, c.APIURL)
		}
	}
	if c.roleServesSMTP() {
		// Non-positive is refused by resolverapi.New itself, but that is one
		// startup failure later and with a less specific message. Checked for
		// both all and smtp: a nonsensical value is worth catching regardless
		// of which of them ever reads it for ordering below.
		if c.ResolveTimeout <= 0 {
			return fmt.Errorf("RESOLVE_TIMEOUT must be positive, got %s", c.ResolveTimeout)
		}
	}
	// The SMTP session already bounds Resolve with SMTP_OP_TIMEOUT, so a
	// resolve timeout at or above it never elapses: the operator's real
	// budget is the op timeout, not the value they set. Nothing fails
	// visibly — the deadline just belongs to a different setting than they
	// think. Scoped to the smtp role only (not roleServesSMTP(), which also
	// covers all): the all role resolves recipients in-process through
	// pgForward and never constructs a resolverapi.Client, so RESOLVE_TIMEOUT
	// has no effect there — a single-process operator who tunes
	// SMTP_OP_TIMEOUT down must not hit a startup failure over a setting that
	// does nothing for them.
	if c.role() == roleSMTP {
		if c.ResolveTimeout >= c.SMTPOpTimeout {
			return fmt.Errorf("RESOLVE_TIMEOUT (%s) must be shorter than SMTP_OP_TIMEOUT (%s)",
				c.ResolveTimeout, c.SMTPOpTimeout)
		}
	}
	// You cannot require what you do not offer. Outside development this is
	// fatal: a production deployment that meant to refuse plaintext must not
	// instead accept it because two settings contradicted each other. In
	// development it is a warning build logs (requireTLSWarning) and
	// enforcement is inert, because SMTP_REQUIRE_TLS=true with
	// SMTP_TLS_MODE=off is precisely the shipped default pair.
	if c.requireTLSWithoutTLS() && c.Environment != "development" {
		return fmt.Errorf("SMTP_REQUIRE_TLS is set with SMTP_TLS_MODE=off: configure a certificate " +
			"(SMTP_TLS_MODE starttls or implicit) or turn SMTP_REQUIRE_TLS off")
	}
	return nil
}

// smtpConfig projects the daemon settings onto the SMTP listener's config.
//
// RequireTLS is the one field that is not a straight copy: it is projected
// as SMTPRequireTLS AND a TLS mode that actually offers TLS. app/smtpd.New
// rejects "require TLS with TLSMode off" unconditionally and has no notion
// of environment, while Validate tolerates exactly that pair in development,
// where it must degrade to a warning with enforcement inert. Reconciling the
// two here is what lets both be true: the daemon simply never hands smtpd a
// combination it would refuse.
func (c *Config) smtpConfig() smtpd.Config {
	return smtpd.Config{
		Addr:                     c.SMTPAddress,
		Hostname:                 c.SMTPHostname,
		TLSMode:                  smtpd.TLSMode(c.SMTPTLSMode),
		TLSCert:                  c.SMTPTLSCert,
		TLSKey:                   c.SMTPTLSKey,
		MaxMessageBytes:          c.SMTPMaxMessageBytes,
		MaxHeaderBytes:           c.SMTPMaxHeaderBytes,
		MaxHeaderFields:          c.SMTPMaxHeaderFields,
		MaxRecipients:            c.SMTPMaxRecipients,
		ReadTimeout:              c.SMTPReadTimeout,
		WriteTimeout:             c.SMTPWriteTimeout,
		RatePerMinute:            c.SMTPRatePerMinute,
		RateBurst:                c.SMTPRateBurst,
		MaxConcurrentConnections: c.SMTPMaxConcurrentConnections,
		MaxConnectionsPerIP:      c.SMTPMaxConnectionsPerIP,
		MaxConnectionLifetime:    c.SMTPMaxConnectionLifetime,
		OpTimeout:                c.SMTPOpTimeout,
		DeliverTimeout:           c.SMTPDeliverTimeout,
		Debug:                    c.SMTPDebug,
		RequireTLS:               c.SMTPRequireTLS && smtpd.TLSMode(c.SMTPTLSMode) != smtpd.TLSOff,
	}
}

// resolverConfig projects the daemon settings onto the HTTP recipient
// resolver's config. Only the smtp role builds one; every other role
// resolves against the database in-process.
func (c *Config) resolverConfig() resolverapi.Config {
	return resolverapi.Config{
		BaseURL: c.APIURL,
		Token:   c.InternalToken,
		Timeout: c.ResolveTimeout,
	}
}

// verifyConfig projects the daemon settings onto domain/verify's Config.
func (c *Config) verifyConfig() verify.Config {
	return verify.Config{
		EnableSPF:         c.VerifyEnableSPF,
		EnableDKIM:        c.VerifyEnableDKIM,
		EnableDMARC:       c.VerifyEnableDMARC,
		EnableDNSBL:       c.VerifyEnableDNSBL,
		DNSBLZones:        splitCommaList(c.VerifyDNSBLZones),
		DNSBLDomainZones:  splitCommaList(c.VerifyDNSBLDomainZones),
		DNSBLRejectAt:     c.VerifyDNSBLRejectAt,
		MaxDKIMSignatures: c.VerifyMaxDKIMSignatures,
		QuarantineAt:      c.VerifyQuarantineAt,
		RejectAt:          c.VerifyRejectAt,
		RejectOnPolicy:    c.VerifyRejectOnPolicy,
		Timeout:           c.VerifyTimeout,
		RspamdURL:         c.VerifyRspamdURL,
		RspamdTimeout:     c.VerifyRspamdTimeout,
	}
}

// relayConfig projects the daemon settings onto the outbound relay client's
// config. HeloName is always SMTPHostname: the relay client and the inbound
// SMTP listener present as the same host, and giving them separately
// configurable identities would let one drift from the other with no
// visible symptom until a receiving server's HELO check started rejecting
// mail.
func (c *Config) relayConfig() relaysmtp.Config {
	return relaysmtp.Config{
		Addr:     c.RelayAddress,
		TLSMode:  relaysmtp.TLSMode(c.RelayTLSMode),
		Username: c.RelayUsername,
		Password: c.RelayPassword,
		HeloName: c.SMTPHostname,
		Timeout:  c.RelayTimeout,
	}
}

// bounceAddress returns the configured ForwardBounceAddress, normalised, or
// "bounces@"+SMTPHostname when none was set. Validate has already proven a
// non-empty ForwardBounceAddress normalises cleanly, so the error here can
// never trigger in practice; it exists only because mailaddr.Normalize
// returns one.
//
// The local part is deliberately NOT "mailer-daemon". Postfix, and anything
// else following Sendmail convention, treats MAILER-DAEMON at its own
// myhostname as the canonical spelling of the null reverse-path and rewrites
// the envelope sender to <>. That failure is silent — mail still delivers —
// but the destination then evaluates SPF against the relay's greeting name
// instead of this domain, quietly voiding the SPF record an operator
// published for the bounce host. Observed in production against a Postfix
// relay: submitting probe-sender@<host> queued intact while
// mailer-daemon@<host> queued as <>.
func (c *Config) bounceAddress() string {
	if c.ForwardBounceAddress != "" {
		if addr, err := mailaddr.Normalize(c.ForwardBounceAddress); err == nil {
			return addr
		}
	}
	return "bounces@" + c.SMTPHostname
}

// forwardConfig projects the daemon settings onto domain/forward's Config.
func (c *Config) forwardConfig() forward.Config {
	return forward.Config{
		BounceAddress: c.bounceAddress(),
		Hostname:      c.SMTPHostname,
		MaxReceived:   c.ForwardMaxReceived,
	}
}

// splitCommaList turns a comma-separated value (VERIFY_DNSBL_ZONES,
// VERIFY_DNSBL_DOMAIN_ZONES, MTA_STS_MX) into its entries, trimming
// whitespace around each entry and dropping empty ones, so a trailing
// comma or the unset/empty string produces nil rather than a slice holding
// one empty entry that would silently break every DNSBL query or name a
// blank MX pattern in a published policy.
func splitCommaList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	zones := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			zones = append(zones, p)
		}
	}
	if len(zones) == 0 {
		return nil
	}
	return zones
}

// maxDomainRecheckEvery is the longest the recheck job waits between runs.
// A run is one query when nothing is due, and this is how long past
// the end of its window a contest ordinarily goes unsettled, with the
// domain's mail deferred all the while. It is not a bound: a run takes a
// limited number of contests and waits on DNS for each (see
// routing.RecheckDomains), and reports the contests it leaves overdue.
const maxDomainRecheckEvery = 10 * time.Minute

// domainRecheckEvery is how often the recheck job runs: often enough that
// neither DOMAIN_RECHECK_INTERVAL nor DOMAIN_CONTEST_WINDOW is overshot by
// more than itself, and at least every maxDomainRecheckEvery.
func (c *Config) domainRecheckEvery() time.Duration {
	return min(maxDomainRecheckEvery, c.DomainRecheckInterval, c.DomainContestWindow)
}

// validateDomains checks the settings of the roles that verify domains.
// validateRegistration makes an operator say who may create an account on
// a server that is not a development one: with a token, or by opening
// registration on purpose. Every account can fill its quota of inboxes, so
// a server that anyone can register on is one that anyone can fill, and a
// forgotten token must not be how it comes to be that. "Not development"
// is the line the other requirements here draw: a deployment called
// staging is as reachable as one called production.
//
// Neither message carries the token.
func (c *Config) validateRegistration() error {
	if c.RegistrationOpen && c.RegistrationToken != "" {
		return fmt.Errorf("REGISTRATION_OPEN and REGISTRATION_TOKEN are both set: " +
			"registration is either open to anyone or needs the token, so set one of them")
	}
	if c.Environment != "development" && c.RegistrationToken == "" && !c.RegistrationOpen {
		return fmt.Errorf("REGISTRATION_TOKEN is required outside development when ROLE serves the API: " +
			"without it anyone who can reach the API can register. Set it, or set REGISTRATION_OPEN=true if that is what you want")
	}
	return nil
}

func (c *Config) validateDomains() error {
	// Zero would not mean "never": every verified domain would be due on
	// every run of the job, a DNS question each.
	if c.DomainRecheckInterval <= 0 {
		return fmt.Errorf("DOMAIN_RECHECK_INTERVAL must be positive, got %s", c.DomainRecheckInterval)
	}
	// Zero would hand a contested domain over in the request that contested
	// it, before its holder could have heard of it.
	if c.DomainContestWindow <= 0 {
		return fmt.Errorf("DOMAIN_CONTEST_WINDOW must be positive, got %s", c.DomainContestWindow)
	}
	return nil
}
