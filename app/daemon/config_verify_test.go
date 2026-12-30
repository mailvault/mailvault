package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Anti-spam pipeline config guards ---

func TestValidateRejectsANonPositiveVerifyMaxDKIMSignatures(t *testing.T) {
	// go-msgauth treats zero as "unlimited" for MaxVerifications, turning a
	// message carrying hundreds of DKIM signatures into hundreds of DNS
	// lookups.
	for _, n := range []int{0, -1} {
		cfg := validConfig()
		cfg.VerifyMaxDKIMSignatures = n

		err := cfg.Validate()

		require.Error(t, err, "VerifyMaxDKIMSignatures %d", n)
		assert.Contains(t, err.Error(), "VERIFY_MAX_DKIM_SIGNATURES")
	}
}

func TestValidateAcceptsAPositiveVerifyMaxDKIMSignatures(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyMaxDKIMSignatures = 1
	assert.NoError(t, cfg.Validate())
}

func TestValidateRejectsANonPositiveVerifyDNSBLRejectAt(t *testing.T) {
	// len(nil) >= 0 is true, so zero here would make Decide's rule 1 match
	// every message, listed on a blocklist or not.
	for _, n := range []int{0, -1} {
		cfg := validConfig()
		cfg.VerifyDNSBLRejectAt = n

		err := cfg.Validate()

		require.Error(t, err, "VerifyDNSBLRejectAt %d", n)
		assert.Contains(t, err.Error(), "VERIFY_DNSBL_REJECT_AT")
	}
}

func TestValidateAcceptsAPositiveVerifyDNSBLRejectAt(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyDNSBLRejectAt = 1
	assert.NoError(t, cfg.Validate())
}

func TestValidateRejectsDMARCEnabledWithBothSPFAndDKIMDisabled(t *testing.T) {
	// With neither identifier able to align, every message from a domain
	// that publishes DMARC lands on StatusFail and is quarantined or
	// rejected wholesale — a catastrophic misconfiguration that looks
	// individually reasonable one toggle at a time.
	cfg := validConfig()
	cfg.VerifyEnableDMARC = true
	cfg.VerifyEnableSPF = false
	cfg.VerifyEnableDKIM = false

	err := cfg.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_ENABLE_DMARC")
}

func TestValidateAcceptsDMARCEnabledWithEitherSPFOrDKIMEnabled(t *testing.T) {
	for _, tc := range []struct {
		name      string
		spf, dkim bool
	}{
		{"SPF only", true, false},
		{"DKIM only", false, true},
		{"both", true, true},
	} {
		cfg := validConfig()
		cfg.VerifyEnableDMARC = true
		cfg.VerifyEnableSPF = tc.spf
		cfg.VerifyEnableDKIM = tc.dkim

		assert.NoError(t, cfg.Validate(), tc.name)
	}
}

func TestValidateAcceptsDMARCDisabledWithBothSPFAndDKIMDisabled(t *testing.T) {
	// The guard is specifically about DMARC needing an aligned identifier —
	// DMARC itself being off makes the combination harmless.
	cfg := validConfig()
	cfg.VerifyEnableDMARC = false
	cfg.VerifyEnableSPF = false
	cfg.VerifyEnableDKIM = false

	assert.NoError(t, cfg.Validate())
}

func TestValidateRejectsVerifyQuarantineAtOutOfRange(t *testing.T) {
	for _, v := range []float64{-0.1, 1.1} {
		cfg := validConfig()
		cfg.VerifyQuarantineAt = v

		err := cfg.Validate()

		require.Error(t, err, "VerifyQuarantineAt %v", v)
		assert.Contains(t, err.Error(), "VERIFY_QUARANTINE_AT")
	}
}

func TestValidateRejectsVerifyRejectAtOutOfRange(t *testing.T) {
	for _, v := range []float64{-0.1, 1.1} {
		cfg := validConfig()
		cfg.VerifyRejectAt = v

		err := cfg.Validate()

		require.Error(t, err, "VerifyRejectAt %v", v)
		assert.Contains(t, err.Error(), "VERIFY_REJECT_AT")
	}
}

func TestValidateAcceptsVerifyThresholdsAtTheBoundaries(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyQuarantineAt = 0
	cfg.VerifyRejectAt = 1
	assert.NoError(t, cfg.Validate())
}

func TestValidateRejectsVerifyQuarantineAtAboveVerifyRejectAt(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyQuarantineAt = 0.9
	cfg.VerifyRejectAt = 0.5

	err := cfg.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_QUARANTINE_AT")
	assert.Contains(t, err.Error(), "VERIFY_REJECT_AT")
}

func TestValidateAcceptsVerifyQuarantineAtEqualToVerifyRejectAt(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyQuarantineAt = 0.7
	cfg.VerifyRejectAt = 0.7
	assert.NoError(t, cfg.Validate())
}

// TestValidateRejectsANonPositiveVerifyTimeout pins the guard: a zero
// VERIFY_TIMEOUT yields an already-expired context, so every check inside
// Verify reports StatusTempError before it can even run and Decide's ladder
// returns ActionTempFail for every message — the daemon 451s all inbound
// mail while looking perfectly healthy, the identical failure mode
// SMTP_OP_TIMEOUT's guard already prevents four lines above.
func TestValidateRejectsANonPositiveVerifyTimeout(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		cfg := validConfig()
		cfg.VerifyTimeout = d

		err := cfg.Validate()

		require.Error(t, err, "VerifyTimeout %s", d)
		assert.Contains(t, err.Error(), "VERIFY_TIMEOUT")
	}
}

func TestValidateAcceptsAPositiveVerifyTimeout(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyTimeout = time.Second
	assert.NoError(t, cfg.Validate())
}

func TestConfigLoadRejectsANonPositiveVerifyTimeoutFromTheEnvironment(t *testing.T) {
	t.Setenv("TESTMV_VERIFY_TIMEOUT", "0s")

	var cfg Config
	err := cfg.Load("TESTMV")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_TIMEOUT")
}

// TestValidateRejectsAVerifyDNSResolverWithNoPort pins the guard: a
// bare host with no port (a natural typo — "8.8.8.8" instead of
// "8.8.8.8:53") makes every dial the resolver attempts fail with "missing
// port in address", so every check temp-errors and the daemon 451s all
// inbound mail while starting up cleanly — the same silent-total-outage
// class as a zero VerifyTimeout.
func TestValidateRejectsAVerifyDNSResolverWithNoPort(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyDNSResolver = "8.8.8.8"

	err := cfg.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_DNS_RESOLVER")
}

func TestValidateAcceptsAnEmptyVerifyDNSResolver(t *testing.T) {
	// Empty is the documented default: the system resolver.
	cfg := validConfig()
	cfg.VerifyDNSResolver = ""
	assert.NoError(t, cfg.Validate())
}

func TestValidateAcceptsAVerifyDNSResolverWithAPort(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyDNSResolver = "1.1.1.1:53"
	assert.NoError(t, cfg.Validate())
}

func TestConfigLoadRejectsANonPositiveVerifyMaxDKIMSignaturesFromTheEnvironment(t *testing.T) {
	t.Setenv("TESTMV_VERIFY_MAX_DKIM_SIGNATURES", "0")

	var cfg Config
	err := cfg.Load("TESTMV")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_MAX_DKIM_SIGNATURES")
}

// TestValidateRejectsANonPositiveVerifyRspamdTimeoutWhenConfigured pins
// the guard on rspamd's own timeout: once VERIFY_RSPAMD_URL is set, a
// non-positive VERIFY_RSPAMD_TIMEOUT hands every rspamd call an
// already-expired context — CheckRspamd would fail every message with
// StatusTempError, which never fails delivery on its own, but silently
// makes rspamd permanently inert while the operator believes it's running.
func TestValidateRejectsANonPositiveVerifyRspamdTimeoutWhenConfigured(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		cfg := validConfig()
		cfg.VerifyRspamdURL = "http://127.0.0.1:11334"
		cfg.VerifyRspamdTimeout = d

		err := cfg.Validate()

		require.Error(t, err, "VerifyRspamdTimeout %s", d)
		assert.Contains(t, err.Error(), "VERIFY_RSPAMD_TIMEOUT")
	}
}

// TestValidateAcceptsANonPositiveVerifyRspamdTimeoutWhenRspamdUnset proves
// the guard above is gated on VerifyRspamdURL being set — with rspamd
// disabled, verify.New never constructs an HTTP client at all, so an
// unconfigured VerifyRspamdTimeout is inert, not a mistake worth rejecting.
func TestValidateAcceptsANonPositiveVerifyRspamdTimeoutWhenRspamdUnset(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyRspamdURL = ""
	cfg.VerifyRspamdTimeout = 0
	assert.NoError(t, cfg.Validate())
}

// TestValidateRejectsVerifyRspamdTimeoutNotShorterThanVerifyTimeout pins the
// "separately from and shorter than" half of the same guard: a
// VerifyRspamdTimeout that is not strictly less than VerifyTimeout defeats
// the whole reason rspamd gets its own timeout (see the field's doc comment)
// — a slow rspamd would then be able to consume the entire pipeline budget
// after all.
func TestValidateRejectsVerifyRspamdTimeoutNotShorterThanVerifyTimeout(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyRspamdURL = "http://127.0.0.1:11334"
	cfg.VerifyTimeout = 5 * time.Second
	cfg.VerifyRspamdTimeout = 5 * time.Second // equal, not shorter

	err := cfg.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_RSPAMD_TIMEOUT")
}

func TestValidateAcceptsVerifyRspamdTimeoutShorterThanVerifyTimeout(t *testing.T) {
	cfg := validConfig()
	cfg.VerifyRspamdURL = "http://127.0.0.1:11334"
	cfg.VerifyTimeout = 5 * time.Second
	cfg.VerifyRspamdTimeout = time.Second
	assert.NoError(t, cfg.Validate())
}

func TestConfigLoadRejectsAVerifyRspamdTimeoutNotShorterThanVerifyTimeoutFromTheEnvironment(t *testing.T) {
	t.Setenv("TESTMV_VERIFY_RSPAMD_URL", "http://127.0.0.1:11334")
	t.Setenv("TESTMV_VERIFY_TIMEOUT", "5s")
	t.Setenv("TESTMV_VERIFY_RSPAMD_TIMEOUT", "5s")

	var cfg Config
	err := cfg.Load("TESTMV")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "VERIFY_RSPAMD_TIMEOUT")
}

func TestVerifyConfigProjectionCarriesEverySetting(t *testing.T) {
	cfg := Config{
		VerifyEnableSPF: true, VerifyEnableDKIM: true, VerifyEnableDMARC: true, VerifyEnableDNSBL: true,
		VerifyDNSBLZones:        "zen.spamhaus.org, b.barracudacentral.org",
		VerifyDNSBLDomainZones:  "dbl.spamhaus.org",
		VerifyDNSBLRejectAt:     3,
		VerifyMaxDKIMSignatures: 5,
		VerifyQuarantineAt:      0.4, VerifyRejectAt: 0.8,
		VerifyRejectOnPolicy: true,
		VerifyTimeout:        7 * time.Second,
		VerifyRspamdURL:      "http://127.0.0.1:11334",
		VerifyRspamdTimeout:  3 * time.Second,
	}

	got := cfg.verifyConfig()

	assert.Equal(t, true, got.EnableSPF)
	assert.Equal(t, true, got.EnableDKIM)
	assert.Equal(t, true, got.EnableDMARC)
	assert.Equal(t, true, got.EnableDNSBL)
	assert.Equal(t, []string{"zen.spamhaus.org", "b.barracudacentral.org"}, got.DNSBLZones)
	assert.Equal(t, []string{"dbl.spamhaus.org"}, got.DNSBLDomainZones)
	assert.Equal(t, 3, got.DNSBLRejectAt)
	assert.Equal(t, 5, got.MaxDKIMSignatures)
	assert.Equal(t, 0.4, got.QuarantineAt)
	assert.Equal(t, 0.8, got.RejectAt)
	assert.True(t, got.RejectOnPolicy)
	assert.Equal(t, 7*time.Second, got.Timeout)
	assert.Equal(t, "http://127.0.0.1:11334", got.RspamdURL)
	assert.Equal(t, 3*time.Second, got.RspamdTimeout)
}

func TestDNSResolverEmptyAddrUsesTheSystemResolver(t *testing.T) {
	r := dnsResolver("")
	assert.Nil(t, r.Dial,
		"an empty VERIFY_DNS_RESOLVER must fall back to the system resolver, not a custom dialer")
}

func TestDNSResolverWithAddrConfiguresACustomDialer(t *testing.T) {
	r := dnsResolver("127.0.0.1:5353")
	assert.True(t, r.PreferGo)
	require.NotNil(t, r.Dial)
}

func TestSplitCommaListHandlesEmptyWhitespaceAndTrailingCommas(t *testing.T) {
	assert.Nil(t, splitCommaList(""))
	assert.Nil(t, splitCommaList("   "))
	assert.Nil(t, splitCommaList(",,"))
	assert.Equal(t, []string{"a.example", "b.example"}, splitCommaList("a.example,b.example"))
	assert.Equal(t, []string{"a.example", "b.example"}, splitCommaList(" a.example , b.example ,"))
}

// testInternalToken is a 32-character INTERNAL_TOKEN: the shortest value
// Validate accepts, so a fixture built on it also proves the boundary.
var testInternalToken = strings.Repeat("x", 32)

// validConfig returns a Config that passes Validate, for tests that want to
// vary exactly one field without tripping over the others' guards.
//
// It is a production posture on purpose (Environment "production", ROLE all,
// STARTTLS with SMTP_REQUIRE_TLS on): the guards worth having are the ones
// that only bite outside development, and a fixture that quietly sat in
// development would exercise none of them. Validate never opens the
// certificate files, so SMTPTLSCert/SMTPTLSKey can stay empty here.
func validConfig() Config {
	return withInboxDefaults(Config{
		ShutdownTimeout:         15 * time.Second,
		HTTPReadTimeout:         60 * time.Second,
		HTTPIdleTimeout:         120 * time.Second,
		SMTPOpTimeout:           10 * time.Second,
		SMTPMaxMessageBytes:     26214400,
		SMTPMaxHeaderBytes:      102400,
		SMTPMaxHeaderFields:     1000,
		VerifyMaxDKIMSignatures: 10,
		VerifyDNSBLRejectAt:     2,
		VerifyQuarantineAt:      0.5,
		VerifyRejectAt:          0.9,
		VerifyTimeout:           10 * time.Second,
		RelayAddress:            "relay.test:587",
		RelayTLSMode:            "starttls",
		RelayTimeout:            60 * time.Second,
		SMTPDeliverTimeout:      90 * time.Second,
		ForwardMaxReceived:      25,
		SMTPHostname:            "mx.test",
		Environment:             "production",

		Role:          roleAll,
		DatabaseURL:   "postgres://mailvault@127.0.0.1:5432/mailvault?sslmode=disable",
		InternalToken: testInternalToken,
		// What a role that serves the API needs outside development: who may
		// register is said one way or the other.
		RegistrationToken: "a-registration-token",
		SMTPTLSMode:       "starttls",
		SMTPRequireTLS:    true,
		// Below every SMTPOpTimeout any test in this file sets — including
		// TestValidateAcceptsAPositiveSMTPOpTimeout's one second — because
		// RESOLVE_TIMEOUT must stay strictly under it: the SMTP session
		// bounds Resolve with SMTP_OP_TIMEOUT, so a longer client timeout is
		// dead time the session never waits out.
		ResolveTimeout: 500 * time.Millisecond,

		// The webhook settings a role that delivers to endpoints needs
		// outside development. They are here rather than in each webhook
		// test so that every OTHER test in this file — none of which cares
		// about endpoints — keeps passing Validate on a production posture.
		WebhookSigningKey:   testWebhookSeed,
		WebhookSigningKeyID: "1",
		WebhookTimeout:      10 * time.Second,
		WebhookMaxBytes:     26214400,
	})
}

// withInboxDefaults returns cfg with every INBOX_* setting at its default. A
// Config built in code has them at zero, which Validate and build refuse.
func withInboxDefaults(cfg Config) Config {
	cfg.InboxMaxMessageBytes = 5242880
	cfg.InboxMaxMessages = 1000
	cfg.InboxMaxBytes = 104857600
	cfg.InboxRetention = 168 * time.Hour
	cfg.InboxMaxWait = 30 * time.Second
	cfg.InboxPollInterval = time.Second
	cfg.InboxMaxWaitsPerUser = 20
	cfg.InboxMaxPerUser = 10
	// Not inbox settings, but the other two an API role refuses to start
	// without, and every config built by hand in these tests comes here.
	cfg.DomainRecheckInterval = 24 * time.Hour
	cfg.DomainContestWindow = 72 * time.Hour
	return cfg
}

// A search suffix returning NXDOMAIN must never turn a temporary failure
// on the original name into evidence that its TXT record is missing.
func TestResolversStopSearchOnTemporaryFailure(t *testing.T) {
	for _, addr := range []string{"", "127.0.0.1:5353"} {
		assert.True(t, dnsResolver(addr).StrictErrors, "verification resolver %q", addr)
		assert.True(t, routingResolver(addr).StrictErrors, "routing resolver %q", addr)
	}
}
