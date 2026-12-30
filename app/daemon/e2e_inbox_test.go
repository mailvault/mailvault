package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/emersion/go-smtp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/app/cli"
	"github.com/mailvault/mailvault/app/smtpd"
	"github.com/mailvault/mailvault/domain/forward"
	resolverapi "github.com/mailvault/mailvault/gateways/resolver/api"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/mailvault/mailvault/pkg/mailvault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndToEndInbox_NothingOfTheMessageIsStoredOrLoggedInTheClear(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	const (
		marker    = "ZX-MARKER-7731"
		localPart = "marker-lp-4471"
		recipient = localPart + "@example.test"
	)

	pool, dsn := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	inboxID, identity := seedInbox(t, pool, domainOwner(t, pool, domainID), "main")
	seedAddressWithInbox(t, pool, domainID, nil, inboxID)

	d, logs := startDaemon(t, migrationConfig(dsn))

	raw := "From: " + marker + " <cfo@corp.example>\r\n" +
		"To: " + recipient + "\r\n" +
		"Subject: numbers " + marker + "\r\n" +
		"\r\n" +
		"the body says " + marker + "\r\n"
	require.NoError(t, sendMessage(t, d.smtpLn.Addr().String(), recipient, raw))

	msgs := storedMessages(t, pool)
	require.Len(t, msgs, 1)
	assert.Equal(t, inboxID, msgs[0].inboxID)
	assert.Equal(t, recipient, msgs[0].recipient, "the recipient is stored in full, and in the clear")
	assert.False(t, bytes.Contains(msgs[0].ciphertext, []byte(marker)), "the stored message must be ciphertext")

	for _, col := range allColumns(t, pool) {
		if col.table == "inbox_messages" && col.column == "recipient" {
			continue
		}
		for _, value := range col.values {
			assert.False(t, bytes.Contains(value, []byte(marker)), "%s.%s holds the marker", col.table, col.column)
			assert.False(t, bytes.Contains(value, []byte(localPart)), "%s.%s holds the local part", col.table, col.column)
		}
	}

	logText := logs()
	require.Contains(t, logText, "inbox deposit", "the log must have been captured, or the scan proves nothing")
	assert.NotContains(t, logText, marker)
	assert.NotContains(t, logText, localPart)

	payload := decryptPayload(t, msgs[0].ciphertext, identity)
	assert.Contains(t, payload.Message.Subject, marker)
	assert.Equal(t, recipient, payload.Recipient)
	assert.True(t, payload.ViaCatchAll)
}

func TestEndToEndInbox_AnExactAddressWithInboxAndDestinationDoesBoth(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	inboxID, identity := seedInbox(t, pool, domainOwner(t, pool, domainID), "main")
	seedAddressWithInbox(t, pool, domainID, new("both"), inboxID, "me@dest.test")

	relayAddr, relayed := startRelay(t)
	cfg := migrationConfig(dsn)
	cfg.RelayAddress = relayAddr
	cfg.RelayTLSMode = "off"
	d, _ := startDaemon(t, cfg)

	raw := testMessage("both@example.test", "stored-and-relayed")
	require.NoError(t, sendMessage(t, d.smtpLn.Addr().String(), "both@example.test", raw))

	msgs := storedMessages(t, pool)
	require.Len(t, msgs, 1)
	assert.Equal(t, "stored-and-relayed", decryptPayload(t, msgs[0].ciphertext, identity).Message.Subject)

	got := relayed()
	require.Len(t, got, 1)
	assert.Equal(t, []string{"me@dest.test"}, got[0].to)
	assert.True(t, bytes.HasSuffix(got[0].raw, []byte(raw)))
}

func TestEndToEndInbox_AFullInboxDefersWith451(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	seedInboxOnlyAddress(t, pool)

	cfg := migrationConfig(dsn)
	cfg.InboxMaxMessages = 1
	d, _ := startDaemon(t, cfg)
	addr := d.smtpLn.Addr().String()

	require.NoError(t, sendMessage(t, addr, "hello@example.test", testMessage("hello@example.test", "first")))
	err := sendMessage(t, addr, "hello@example.test", testMessage("hello@example.test", "second"))

	require.Error(t, err, "a message that was not stored must not be accepted")
	assertSMTPCode(t, err, 451, "hello@example.test")
	assert.Len(t, storedMessages(t, pool), 1)
}

func TestEndToEndInbox_AnOversizeMessageIsRefusedWith5xx(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	seedInboxOnlyAddress(t, pool)

	cfg := migrationConfig(dsn)
	cfg.InboxMaxMessageBytes = 2048
	d, _ := startDaemon(t, cfg)

	body := strings.Repeat(strings.Repeat("x", 62)+"\r\n", 128) // 8 KiB
	err := sendMessage(t, d.smtpLn.Addr().String(), "hello@example.test",
		testMessage("hello@example.test", "big")+body)

	require.Error(t, err)
	assertSMTPCode(t, err, 554, "hello@example.test")
	assert.Empty(t, storedMessages(t, pool))
}

func TestEndToEndInbox_RetransmissionStoresOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	seedInboxOnlyAddress(t, pool)
	d, _ := startDaemon(t, migrationConfig(dsn))

	raw := testMessage("hello@example.test", "once")
	for range 2 {
		require.NoError(t, sendMessage(t, d.smtpLn.Addr().String(), "hello@example.test", raw))
	}

	assert.Len(t, storedMessages(t, pool), 1)
}

func TestEndToEndInbox_SplitRolesDepositOverTheInternalAPI(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	identity := seedInboxOnlyAddress(t, pool)

	apiSide, _ := startDaemon(t, apiRoleConfig(dsn))
	smtpSide, _ := startDaemon(t, smtpRoleConfig("http://"+apiSide.httpLn.Addr().String()))
	require.Nil(t, smtpSide.pool, "the smtp role must hold no database pool")

	require.NoError(t, sendMessage(t, smtpSide.smtpLn.Addr().String(), "hello@example.test",
		testMessage("hello@example.test", "over-the-internal-api")))

	msgs := storedMessages(t, pool)
	require.Len(t, msgs, 1)
	assert.Equal(t, "hello@example.test", msgs[0].recipient)
	assert.Equal(t, "over-the-internal-api", decryptPayload(t, msgs[0].ciphertext, identity).Message.Subject)
}

// TestEndToEndInbox_SplitRolesLogNothingOfTheMessage covers both roles' logs, for
// a message that is stored and for ones refused by either role.
func TestEndToEndInbox_SplitRolesLogNothingOfTheMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	const (
		localPart  = "marker-lp-4471"
		senderName = "ZX-SENDER-1180"
		subject    = "ZX-SUBJECT-2291"
		textBody   = "ZX-BODY-3302"
		recipient  = localPart + "@example.test"
	)

	pool, dsn := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	inboxID, _ := seedInbox(t, pool, domainOwner(t, pool, domainID), "main")
	seedAddressWithInbox(t, pool, domainID, nil, inboxID)

	apiCfg := apiRoleConfig(dsn)
	apiCfg.InboxMaxMessages = 1
	apiSide, apiLogs := startDaemon(t, apiCfg)
	smtpCfg := smtpRoleConfig("http://" + apiSide.httpLn.Addr().String())
	smtpCfg.InboxMaxMessageBytes = 4096
	smtpSide, smtpLogs := startDaemon(t, smtpCfg)
	addr := smtpSide.smtpLn.Addr().String()

	message := func(text string) string {
		return "From: " + senderName + " <cfo@corp.example>\r\n" +
			"To: " + recipient + "\r\n" +
			"Subject: " + subject + "\r\n" +
			"\r\n" +
			textBody + " " + text + "\r\n"
	}
	require.NoError(t, sendMessage(t, addr, recipient, message("stored")))
	err := sendMessage(t, addr, recipient, message("over the quota"))
	require.Error(t, err)
	assertSMTPCode(t, err, 451, recipient)
	err = sendMessage(t, addr, recipient, message(strings.Repeat(strings.Repeat("x", 62)+"\r\n", 128)))
	require.Error(t, err)
	assertSMTPCode(t, err, 554, recipient)
	require.Len(t, storedMessages(t, pool), 1)

	for _, role := range []struct {
		name, log string
		writes    []string // lines of this role about the messages above
	}{
		{"api", apiLogs(), []string{"inbox deposit", "inbox_full"}},
		{"smtp", smtpLogs(), []string{"message delivered without a relay", "inbox outcome failed"}},
	} {
		for _, line := range role.writes {
			require.Contains(t, role.log, line, "the %s log must have been captured, or the scan proves nothing", role.name)
		}
		for _, marker := range []string{localPart, senderName, subject, textBody} {
			assert.NotContains(t, role.log, marker, "the %s role's log", role.name)
		}
	}
}

// TestEndToEndInbox_AnUnreadableIDIsNotFound: an id Postgres cannot decode is a
// 404 like any other that names nothing, not a server error.
func TestEndToEndInbox_AnUnreadableIDIsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	_, dsn := testpg.Start(t)
	d, logs := startDaemon(t, migrationConfig(dsn))
	apiURL := "http://" + d.httpLn.Addr().String()
	client, err := mailvault.New(apiURL)
	require.NoError(t, err)
	_, apiKey, err := client.Register(t.Context(), "owner@example.test", "")
	require.NoError(t, err)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/inboxes/%00"},
		{http.MethodDelete, "/v1/inboxes/%00"},
		{http.MethodGet, "/v1/inboxes/%00/messages"},
		{http.MethodGet, "/v1/inboxes/%00/messages/1"},
		{http.MethodDelete, "/v1/inboxes/%00/messages/1"},
		{http.MethodGet, "/v1/inboxes/%FF"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, apiURL+tc.path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, "%s %s", tc.method, tc.path)
	}
	assert.NotContains(t, logs(), "22021")
}

func TestEndToEndInbox_SplitRolesDeferWhenTheAPIIsDown(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	seedInboxOnlyAddress(t, pool)

	apiSide, _ := startDaemon(t, apiRoleConfig(dsn))
	ts := httptest.NewServer(apiSide.handler)
	defer ts.Close()
	smtpSide, _ := startDaemon(t, smtpRoleConfig(ts.URL))

	c, err := smtp.Dial(smtpSide.smtpLn.Addr().String())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.NoError(t, c.Hello("client.test"))
	require.NoError(t, c.Mail("sender@remote.test", nil))
	require.NoError(t, c.Rcpt("hello@example.test", nil))

	ts.Close() // the recipient is accepted; the API goes away before DATA

	w, err := c.Data()
	require.NoError(t, err)
	_, err = io.WriteString(w, testMessage("hello@example.test", "nowhere-to-store"))
	require.NoError(t, err)
	err = w.Close()

	require.Error(t, err)
	assertSMTPCode(t, err, 451, "hello@example.test")
	assert.Empty(t, storedMessages(t, pool))
}

func TestEndToEndInbox_ADatabaseThatGoesDownDefersWith451(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	seedInboxOnlyAddress(t, pool)
	d, _ := startDaemon(t, migrationConfig(dsn))

	c, err := smtp.Dial(d.smtpLn.Addr().String())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.NoError(t, c.Hello("client.test"))
	require.NoError(t, c.Mail("sender@remote.test", nil))
	require.NoError(t, c.Rcpt("hello@example.test", nil))

	d.pool.Close() // the recipient is accepted; the daemon loses its database before DATA

	w, err := c.Data()
	require.NoError(t, err)
	_, err = io.WriteString(w, testMessage("hello@example.test", "nowhere-to-store"))
	require.NoError(t, err)
	err = w.Close()

	require.Error(t, err, "a message that was not stored must not be accepted")
	assertSMTPCode(t, err, 451, "hello@example.test")
	assert.Empty(t, storedMessages(t, pool))
}

// TestEndToEndInbox_AnSMTPRoleThatCannotDepositNeverAnswers250 runs the smtp
// side as an image that predates inboxes: it does not declare the capability,
// and it has no depositor. Relaying to the address's destination and answering
// 250 would lose the inbox's copy.
func TestEndToEndInbox_AnSMTPRoleThatCannotDepositNeverAnswers250(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	inboxID, _ := seedInbox(t, pool, domainOwner(t, pool, domainID), "main")
	seedAddressWithInbox(t, pool, domainID, new("both"), inboxID, "me@dest.test")

	apiSide, _ := startDaemon(t, apiRoleConfig(dsn))
	target, err := url.Parse("http://" + apiSide.httpLn.Addr().String())
	require.NoError(t, err)

	var stripped atomic.Int32
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		query := r.Out.URL.Query()
		if query.Has("caps") {
			stripped.Add(1)
			query.Del("caps")
			r.Out.URL.RawQuery = query.Encode()
		}
	}})
	defer proxy.Close()

	log := discardLogger()
	resolver, err := resolverapi.New(resolverapi.Config{
		BaseURL: proxy.URL, Token: testInternalToken, Timeout: 2 * time.Second,
	}, log)
	require.NoError(t, err)
	relay := &fakeRelay{}
	addr := serveSMTP(t, forward.New(resolver, relay, nil, nil, forward.Config{
		BounceAddress: "bounces@mail.test", Hostname: "mail.test",
	}, log))

	c, err := smtp.Dial(addr)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.NoError(t, c.Hello("client.test"))
	require.NoError(t, c.Mail("sender@remote.test", nil))
	err = c.Rcpt("both@example.test", nil)
	require.Error(t, err)
	assertSMTPCode(t, err, 451, "both@example.test")
	_, err = c.Data()
	require.Error(t, err, "with its only recipient deferred, the transaction must not go on")

	assert.Equal(t, int32(1), stripped.Load(), "the proxy must have removed the capability")
	assert.Empty(t, relay.snapshot())
	assert.Empty(t, storedMessages(t, pool))
}

func TestEndToEndInbox_ExpiryRemovesOldMail(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	seedInboxOnlyAddress(t, pool)
	_, err := pool.Exec(t.Context(),
		`INSERT INTO inbox_messages (inbox_id, seq, recipient, received_at, size_bytes, idempotency_key, ciphertext)
		 SELECT id, 0, 'hello@example.test', now() - interval '1 hour', 1, repeat('0', 64), '\x00' FROM inboxes`)
	require.NoError(t, err)

	cfg := migrationConfig(dsn)
	cfg.InboxRetention = time.Second
	d, _ := startDaemon(t, cfg)

	// The daemon runs the job by itself.
	require.Eventually(t, func() bool { return len(storedMessages(t, pool)) == 0 },
		5*time.Second, 50*time.Millisecond, "the expiry job must run when the daemon starts")

	require.NoError(t, sendMessage(t, d.smtpLn.Addr().String(), "hello@example.test",
		testMessage("hello@example.test", "short-lived")))
	require.Len(t, storedMessages(t, pool), 1)

	time.Sleep(cfg.InboxRetention + 100*time.Millisecond)
	deleted, err := d.inboxes.Expire(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
	assert.Empty(t, storedMessages(t, pool))
}

// TestEndToEndInbox_WaitThroughTheCLI is the acceptance list as
// code: the real daemon takes a message over SMTP for an address nobody
// registered, and the real CLI waits for it and decrypts it.
func TestEndToEndInbox_WaitThroughTheCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	const (
		localPart = "nobody-registered-5903"
		recipient = localPart + "@example.test"
		subject   = "ZX-SUBJECT-8842"
		bodyMark  = "ZX-BODY-314159"
		textBody  = "the code is " + bodyMark + "\r\n"
	)

	pool, dsn := testpg.Start(t)
	d, logs := startDaemon(t, migrationConfig(dsn))
	apiURL := "http://" + d.httpLn.Addr().String()

	client, err := mailvault.New(apiURL)
	require.NoError(t, err)
	_, apiKey, err := client.Register(t.Context(), "owner@example.test", "")
	require.NoError(t, err)

	configDir := newCLIConfigDir(t)
	mustRunCLI(t, "--api-url", apiURL, "login", "--api-key", apiKey)
	mustRunCLI(t, "domain", "add", "example.test")
	tag, err := pool.Exec(t.Context(),
		`UPDATE domains SET verification_status = 'verified' WHERE domain = 'example.test'`)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected())
	mustRunCLI(t, "inbox", "add", "main")
	mustRunCLI(t, "addr", "add", "@example.test", "--inbox", "main")

	since := strings.TrimSpace(mustRunCLI(t, "inbox", "cursor", "main"))

	require.NoError(t, sendMessage(t, d.smtpLn.Addr().String(), recipient,
		"From: sender@remote.test\r\nTo: "+recipient+"\r\nSubject: "+subject+"\r\n\r\n"+textBody))

	wait := []string{"--output", "json", "inbox", "wait", "main", "--to", recipient}
	stdout := mustRunCLI(t, append(wait, "--since", since, "--wait", "10s")...)
	var got struct {
		Seq     int64 `json:"seq"`
		Message struct {
			Subject  string `json:"subject"`
			TextBody string `json:"text_body"`
		} `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %q", stdout)
	assert.Equal(t, subject, got.Message.Subject)
	assert.Equal(t, textBody, got.Message.TextBody)

	code, stdout, stderr := runCLI(append(wait, "--since", strconv.FormatInt(got.Seq, 10), "--wait", "1s")...)
	assert.Equal(t, 9, code, "nothing arrived after the message just read; stderr: %s", stderr)
	assert.Empty(t, stdout)

	msgs := storedMessages(t, pool)
	require.Len(t, msgs, 1)
	key, err := os.ReadFile(filepath.Join(configDir, "mailvault", "inboxes", "main.key")) //nolint:gosec // a path under t.TempDir
	require.NoError(t, err)
	identities, err := age.ParseIdentities(bytes.NewReader(key))
	require.NoError(t, err)
	require.Len(t, identities, 1)
	identity, ok := identities[0].(*age.X25519Identity)
	require.True(t, ok, "the key file must hold an X25519 identity")
	assert.Equal(t, subject, decryptPayload(t, msgs[0].ciphertext, identity).Message.Subject)

	var scanned int
	for _, col := range allColumns(t, pool) {
		for _, value := range col.values {
			assert.False(t, bytes.Contains(value, []byte(bodyMark)), "%s.%s holds the body", col.table, col.column)
		}
		if col.table != "inbox_messages" {
			continue
		}
		scanned++
		require.Len(t, col.values, 1, "%s.%s", col.table, col.column)
		assert.False(t, bytes.Contains(col.values[0], []byte(subject)), "%s.%s holds the subject", col.table, col.column)
	}
	require.NotZero(t, scanned, "no column was scanned, so the scan proves nothing")

	logText := logs()
	require.Contains(t, logText, "inbox deposit", "the log must have been captured, or the scan proves nothing")
	assert.NotContains(t, logText, localPart)
	assert.NotContains(t, logText, subject)
	assert.NotContains(t, logText, bodyMark)
}

// newCLIConfigDir points the CLI at an empty config directory of its own, free
// of whatever MAILVAULT_* the test process inherited, and returns it.
func newCLIConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range []string{
		"MAILVAULT_CONFIG", "MAILVAULT_API_URL", "MAILVAULT_API_KEY",
		"MAILVAULT_OUTPUT", "MAILVAULT_INSECURE", "MAILVAULT_INBOX_IDENTITY",
	} {
		t.Setenv(name, "")
	}
	return dir
}

// runCLI runs one mailvault command as a shell would, with no input.
func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = cli.Execute(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

// mustRunCLI is runCLI for a command that has to succeed.
func mustRunCLI(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := runCLI(args...)
	require.Equal(t, 0, code, "mailvault %s: %s", strings.Join(args, " "), stderr)
	return stdout
}

// --- fixtures ---------------------------------------------------------

// domainOwner returns the id of the user who owns a domain.
func domainOwner(t *testing.T, pool *pgxpool.Pool, domainID string) string {
	t.Helper()
	var userID string
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT user_id::text FROM domains WHERE id = $1`, domainID).Scan(&userID))
	return userID
}

// seedInbox inserts an inbox and returns its id with the identity that
// decrypts its mail.
func seedInbox(t *testing.T, pool *pgxpool.Pool, userID, name string) (id string, identity *age.X25519Identity) {
	t.Helper()
	identity, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO inboxes (user_id, name, age_recipient) VALUES ($1, $2, $3) RETURNING id::text`,
		userID, name, identity.Recipient().String()).Scan(&id))
	return id, identity
}

// seedAddressWithInbox inserts an address that delivers to an inbox and to
// dests. A nil localPart is the domain's catch-all.
func seedAddressWithInbox(t *testing.T, pool *pgxpool.Pool, domainID string, localPart *string, inboxID string, dests ...string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO addresses (domain_id, local_part, destinations, inbox_id) VALUES ($1, $2, $3, $4)`,
		domainID, localPart, append([]string{}, dests...), inboxID)
	require.NoError(t, err)
}

// seedInboxOnlyAddress seeds hello@example.test, delivering to an inbox and
// nowhere else, and returns the inbox's identity.
func seedInboxOnlyAddress(t *testing.T, pool *pgxpool.Pool) *age.X25519Identity {
	t.Helper()
	domainID := seedDomain(t, pool, "example.test")
	inboxID, identity := seedInbox(t, pool, domainOwner(t, pool, domainID), "main")
	seedAddressWithInbox(t, pool, domainID, new("hello"), inboxID)
	return identity
}

// testMessage is a small message with the given subject.
func testMessage(to, subject string) string {
	return "From: sender@remote.test\r\nTo: " + to + "\r\nSubject: " + subject + "\r\n\r\nbody\r\n"
}

// apiRoleConfig is migrationConfig moved onto the api role.
func apiRoleConfig(dsn string) Config {
	cfg := migrationConfig(dsn)
	cfg.Role = roleAPI
	cfg.InternalToken = testInternalToken
	return cfg
}

// --- reading back -----------------------------------------------------

type storedMessage struct {
	inboxID, recipient string
	ciphertext         []byte
}

// storedMessages returns every message in every inbox.
func storedMessages(t *testing.T, pool *pgxpool.Pool) []storedMessage {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT inbox_id::text, recipient, ciphertext FROM inbox_messages ORDER BY inbox_id, seq`)
	require.NoError(t, err)
	msgs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m storedMessage, err error) {
		return m, row.Scan(&m.inboxID, &m.recipient, &m.ciphertext)
	})
	require.NoError(t, err)
	return msgs
}

// columnValues is one column's value in every row of its table.
type columnValues struct {
	table, column string
	values        [][]byte
}

// allColumns reads the whole database. A bytea column is read as its bytes:
// rendered as text it is hex, in which no plaintext would ever be found.
func allColumns(t *testing.T, pool *pgxpool.Pool) []columnValues {
	t.Helper()
	ctx := context.Background()

	rows, err := pool.Query(ctx, `SELECT table_name, column_name, data_type
		FROM information_schema.columns WHERE table_schema = 'public'`)
	require.NoError(t, err)
	type column struct{ Table, Name, Type string }
	columns, err := pgx.CollectRows(rows, pgx.RowToStructByPos[column])
	require.NoError(t, err)
	require.NotEmpty(t, columns)

	var out []columnValues
	for _, c := range columns {
		name := pgx.Identifier{c.Name}.Sanitize()
		if c.Type != "bytea" {
			name = "convert_to(" + name + "::text, 'UTF8')"
		}
		rows, err := pool.Query(ctx, fmt.Sprintf("SELECT %s FROM %s", name, pgx.Identifier{c.Table}.Sanitize()))
		require.NoError(t, err)
		values, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		require.NoError(t, err)
		out = append(out, columnValues{table: c.Table, column: c.Name, values: values})
	}
	return out
}

type inboxPayload struct {
	Recipient   string `json:"recipient"`
	ViaCatchAll bool   `json:"via_catch_all"`
	Message     struct {
		Subject string `json:"subject"`
	} `json:"message"`
}

// decryptPayload decrypts a stored message as its inbox's owner would.
func decryptPayload(t *testing.T, ciphertext []byte, identity *age.X25519Identity) inboxPayload {
	t.Helper()
	r, err := age.Decrypt(bytes.NewReader(ciphertext), identity)
	require.NoError(t, err)
	plain, err := io.ReadAll(r)
	require.NoError(t, err)
	var p inboxPayload
	require.NoError(t, json.Unmarshal(plain, &p))
	return p
}

// --- harness ----------------------------------------------------------

// startDaemon builds and runs a whole daemon until the test ends, and returns
// what build made with a function that reads the daemon's log so far, at debug
// level.
func startDaemon(t *testing.T, cfg Config) (d deps, logs func() string) {
	t.Helper()
	cfg.LoggingLevel = "debug"

	// build's logger writes to os.Stdout as it is when build runs.
	path := filepath.Join(t.TempDir(), "daemon.log")
	logFile, err := os.Create(path) //nolint:gosec // a path under t.TempDir
	require.NoError(t, err)
	t.Cleanup(func() { _ = logFile.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	stdout := os.Stdout
	os.Stdout = logFile
	d, err = build(ctx, cfg)
	os.Stdout = stdout
	if err != nil {
		cancel()
		require.NoError(t, err)
	}

	require.True(t, d.log.Enabled(ctx, slog.LevelDebug), "privacy checks must include debug logs")
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, d) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
		if d.pool != nil {
			d.pool.Close()
		}
	})

	return d, func() string {
		text, err := os.ReadFile(path) //nolint:gosec // a path under t.TempDir
		require.NoError(t, err)
		return string(text)
	}
}

// serveSMTP serves uc on a loopback port until the test ends.
func serveSMTP(t *testing.T, uc smtpd.Deliverer) (addr string) {
	t.Helper()
	srv, err := smtpd.New(smtpd.Config{
		Addr:            "127.0.0.1:0",
		Hostname:        "mail.test",
		TLSMode:         smtpd.TLSOff,
		MaxMessageBytes: 1 << 20,
		MaxRecipients:   10,
		ReadTimeout:     10 * time.Second,
		WriteTimeout:    10 * time.Second,
		OpTimeout:       10 * time.Second,
		DeliverTimeout:  20 * time.Second,
	}, uc, discardLogger())
	require.NoError(t, err)
	ln, err := srv.Listen()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		assert.NoError(t, <-done, "Serve should return nil after Shutdown")
	})
	return ln.Addr().String()
}

// startRelay runs a smart host that accepts everything, for a daemon whose
// relay client is the real one, and returns what it was sent.
func startRelay(t *testing.T) (addr string, relayed func() []relayedMessage) {
	t.Helper()
	sink := &fakeRelay{}
	return serveSMTP(t, relaySink{sink}), sink.snapshot
}

// relaySink records what an SMTP server receives in a fakeRelay.
type relaySink struct{ relay *fakeRelay }

func (relaySink) Resolve(_ context.Context, addr string) (forward.Route, error) {
	return forward.Route{AddressID: addr, Recipient: addr}, nil
}

func (s relaySink) Deliver(ctx context.Context, routes []forward.Route, raw []byte, env forward.Envelope) error {
	to := make([]string, len(routes))
	for i, r := range routes {
		to[i] = r.Recipient
	}
	_, err := s.relay.Send(ctx, env.MailFrom, to, "", raw)
	return err
}
