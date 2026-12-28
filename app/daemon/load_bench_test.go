package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/ardanlabs/conf/v3"
	"github.com/emersion/go-smtp"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/inbox"
	posterhttp "github.com/mailvault/mailvault/gateways/poster/http"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/mailvault/mailvault/internal/egress"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/mailvault/mailvault/internal/websign"
)

// BenchmarkSessions measures what the SMTP half of the daemon costs under
// concurrent sessions: how long a message takes, how many get through, and
// how much memory the process holds while they do. Run it with:
//
//	make bench-load
//
// which is
//
//	go test ./app/daemon/ -run '^$' -bench '^BenchmarkSessions$' -benchtime 2s -timeout 60m
//
// One message is one SMTP connection from greeting to QUIT, and b.N of them
// are sent by as many senders at once as the row says. What they are sent
// through is what buildMail builds for a daemon whose environment sets
// nothing: the listener with its limits, verification, the relay client, the
// webhook poster and the inbox depositor. Only the far ends are stand-ins,
// on loopback: a DNS server that knows no name, a smart host, an HTTP
// receiver and an inbox store, each of which reads what it is sent and keeps
// none of it. See loadSettings for the few settings that differ from the
// defaults, and docs/running.md for how to read the columns.
//
// The rows are every combination of:
//
//   - dest: fast, where each far end answers at once, and slow, where each
//     waits slowDestination before it does. A slow far end is what holds a
//     message in memory: nothing is freed until every destination answered.
//   - route: where the recipient delivers, to a relay, a webhook, an inbox,
//     or all three.
//   - size: the message, up to the largest that every destination takes.
//   - sessions: senders at once, up to SMTP_MAX_CONCURRENT_CONNECTIONS.
//
// The sender and the far ends run in the process being measured, so the
// memory columns include them. They are written to cost the same for a small
// message and a large one: the sender writes a message it built once, and
// the far ends read into a fixed buffer.
//
// The sender declares the size of each message (SIZE on MAIL FROM), as the
// servers that send large mail do. BenchmarkSessionsUndeclaredSize is the
// same mail from a sender that does not.
//
// TestAMessageIsAllocatedWithinItsBudget is the part of this that runs with
// the tests: it fails when a message starts to be copied more often.
func BenchmarkSessions(b *testing.B) {
	sizes := loadSizes
	destinations := []struct {
		name  string
		delay time.Duration
	}{
		{"fast", 0},
		{"slow", slowDestination},
	}

	for _, dest := range destinations {
		b.Run("dest="+dest.name, func(b *testing.B) {
			addr := startLoadTarget(b, dest.delay)
			for _, route := range loadRouteNames {
				for _, size := range sizes {
					message := loadMessage(size.bytes)
					for _, sessions := range []int{1, 5, 10} {
						name := fmt.Sprintf("route=%s/size=%s/sessions=%d", route, size.name, sessions)
						b.Run(name, func(b *testing.B) {
							runSessions(b, addr, route+"@"+loadDomain, message, sessions, true)
						})
					}
				}
			}
		})
	}
}

// loadSizes are the messages every benchmark here sends.
var loadSizes = []struct {
	name  string
	bytes int
}{
	{"64KiB", 64 << 10},
	{"1MiB", 1 << 20},
	{"3MiB", 3 << 20}, // about the largest an inbox stores: INBOX_MAX_MESSAGE_BYTES
	// Not 25 MiB, the most SMTP takes: a webhook payload is the message
	// and a little more, and WEBHOOK_MAX_BYTES is 25 MiB too. An inbox
	// refuses a message this long, and that refusal is what its rows
	// measure.
	{"24MiB", 24 << 20},
}

// BenchmarkSessionsUndeclaredSize is the fast rows of BenchmarkSessions at
// ten senders, from a sender that does not say how large its message is (no
// SIZE on MAIL FROM). The server then reads the message into a buffer that
// grows, which allocates about 1.2 times the message more, and cannot refuse
// a message that is too large before it has been sent. Compare each row with
// the row of the same name under BenchmarkSessions/dest=fast.
//
//	make bench-load BENCH=BenchmarkSessionsUndeclaredSize
func BenchmarkSessionsUndeclaredSize(b *testing.B) {
	addr := startLoadTarget(b, 0)
	for _, route := range loadRouteNames {
		for _, size := range loadSizes {
			message := loadMessage(size.bytes)
			b.Run(fmt.Sprintf("route=%s/size=%s/sessions=10", route, size.name), func(b *testing.B) {
				runSessions(b, addr, route+"@"+loadDomain, message, 10, false)
			})
		}
	}
}

// BenchmarkWebhookMIME compares the encrypted formats with the same HTML
// body and base64 attachment. Sizes are on the wire, before MIME decoding.
func BenchmarkWebhookMIME(b *testing.B) {
	addr := startLoadTarget(b, 0)
	for _, size := range loadSizes {
		message := loadMIMEMessage(size.bytes)
		for _, format := range []string{"raw", "json"} {
			rcpt := "webhook@" + loadDomain
			if format == "json" {
				rcpt = "webhook-json@" + loadDomain
			}
			b.Run("size="+size.name+"/format="+format, func(b *testing.B) {
				runSessions(b, addr, rcpt, message, 5, true)
			})
		}
	}
}

func loadMIMEMessage(size int) []byte {
	const header = "From: sender@remote.test\r\nTo: someone@bench.test\r\nSubject: MIME load\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=bench\r\n\r\n" +
		"--bench\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>See attached.</p>\r\n" +
		"--bench\r\nContent-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=sample.bin\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	const end = "--bench--\r\n"
	line := base64.StdEncoding.EncodeToString(make([]byte, 57)) + "\r\n"
	msg := make([]byte, 0, size)
	msg = append(msg, header...)
	for len(msg)+len(line)+len(end) <= size {
		msg = append(msg, line...)
	}
	return append(msg, end...)
}

// BenchmarkSessionsPostgres puts back the two things BenchmarkSessions
// leaves out: the recipient is looked up in a real PostgreSQL, and what an
// inbox stores is stored in it. The database is a throwaway PostgreSQL 16
// container, as the tests use, so it needs Docker, and its numbers are that
// container's on this machine's disk: they say what the database adds to a
// row of BenchmarkSessions, not what yours will do.
//
//	make bench-load-pg
//
// The rows are a relay, which is the lookup alone, and an inbox, which is
// the lookup and the stored message. A 24 MiB message is left out: an inbox
// refuses it before the database is asked. While a row runs, a reader
// empties the inbox every emptyInboxEvery, as whoever reads an inbox does,
// so that it stays under INBOX_MAX_MESSAGES and INBOX_MAX_BYTES at their
// defaults: a deposit counts what the inbox holds, so an inbox that only
// grew would measure that count. A row that outruns the reader shows it in
// deferred-%, which is what a full inbox answers.
func BenchmarkSessionsPostgres(b *testing.B) {
	if testing.Short() {
		b.Skip("requires docker")
	}
	addr := startLoadTargetOnPostgres(b)
	for _, route := range []string{"relay", "inbox"} {
		for _, size := range loadSizes[:3] {
			message := loadMessage(size.bytes)
			for _, sessions := range []int{1, 10} {
				b.Run(fmt.Sprintf("route=%s/size=%s/sessions=%d", route, size.name, sessions), func(b *testing.B) {
					runSessions(b, addr, route+"@"+loadDomain, message, sessions, true)
				})
			}
		}
	}
}

// emptyInboxEvery is how often the reader of BenchmarkSessionsPostgres
// deletes what the inbox holds.
const emptyInboxEvery = 50 * time.Millisecond

// startLoadTargetOnPostgres starts the SMTP half of a daemon over the store
// a daemon builds on a real database, with one account that holds
// loadDomain, a relay address and an inbox address, and returns the address
// to send mail to. The smart host and the DNS server are the stand-ins of
// startLoadTarget.
func startLoadTargetOnPostgres(b *testing.B) string {
	b.Helper()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	pool, dsn := testpg.Start(b)
	cfg := loadSettings(b, startSmartHost(b, 0), startEmptyDNS(b))
	cfg.DatabaseURL = dsn

	db, err := buildStore(ctx, cfg, func(s string) error {
		_, err := agecrypt.ParseRecipient(s)
		return err
	}, log)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(db.pool.Close)

	identity, err := age.GenerateX25519Identity()
	if err != nil {
		b.Fatal(err)
	}
	user, _, err := db.accounts.Register(ctx, "bench@"+loadDomain)
	if err != nil {
		b.Fatal(err)
	}
	domain, err := db.routes.AddDomain(ctx, user.ID, loadDomain)
	if err != nil {
		b.Fatal(err)
	}
	// Verified by hand: proving a domain takes a TXT record, and the DNS
	// here knows no name.
	if _, err := pool.Exec(ctx, `UPDATE domains SET verification_status = 'verified', verified_at = now() WHERE id = $1`, domain.ID); err != nil {
		b.Fatal(err)
	}
	box, err := db.inboxes.Add(ctx, user.ID, "bench", identity.Recipient().String())
	if err != nil {
		b.Fatal(err)
	}
	relay, stored := "relay", "inbox"
	if _, err := db.routes.AddAddress(ctx, user.ID, domain.ID, &relay, []string{"mailbox@elsewhere.test"}, nil, nil); err != nil {
		b.Fatal(err)
	}
	if _, err := db.routes.AddAddress(ctx, user.ID, domain.ID, &stored, nil, nil, &box.ID); err != nil {
		b.Fatal(err)
	}

	m, err := buildMail(cfg, db.forward, nil, db.inboxes, log)
	if err != nil {
		b.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- m.srv.Serve(m.ln) }()

	reading, stopReading := context.WithCancel(ctx)
	read := make(chan struct{})
	go func() {
		defer close(read)
		tick := time.NewTicker(emptyInboxEvery)
		defer tick.Stop()
		for {
			select {
			case <-reading.Done():
				return
			case <-tick.C:
				_, _ = pool.Exec(reading, `DELETE FROM inbox_messages WHERE inbox_id = $1`, box.ID)
			}
		}
	}()

	b.Cleanup(func() {
		stopReading()
		<-read
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.srv.Shutdown(ctx)
		if err := <-served; err != nil {
			b.Errorf("the SMTP server stopped with: %v", err)
		}
	})
	return m.ln.Addr().String()
}

const (
	// slowDestination is how long a slow far end takes to answer: long
	// against the milliseconds a message takes on loopback, short against
	// every timeout, so a slow row measures waiting and not giving up.
	slowDestination = 200 * time.Millisecond

	loadDomain = "bench.test"

	// sampleEvery is how often the memory of the process is looked at while
	// a row runs. A peak shorter than this can be missed.
	sampleEvery = 5 * time.Millisecond
)

// loadRouteNames are the recipients of loadRoutes, in the order reported.
var loadRouteNames = []string{"relay", "webhook", "inbox", "all"}

// loadSettings is the configuration of a daemon whose environment sets
// nothing, pointed at the stand-ins, with the four things changed that a
// measurement from one machine needs changed:
//
//   - Every sender here has the same address, so the limits on one source
//     are lifted to the limit on all of them, and the rate limit is off.
//     What is measured is the server at its connection limit, not its
//     defence against one peer.
//   - The far ends are on loopback and speak plain HTTP and SMTP, which the
//     webhook screen and the relay refuse outside development.
func loadSettings(b testing.TB, relayAddr, dnsAddr string) Config {
	b.Helper()

	var cfg Config
	if _, err := conf.Parse("BENCHMV_LOAD_DEFAULTS", &cfg); err != nil {
		b.Fatal(err)
	}
	cfg.Environment = "development"
	cfg.SMTPAddress = "127.0.0.1:0"
	cfg.SMTPHostname = "mx.bench.test"
	cfg.SMTPTLSMode = "off"

	cfg.SMTPMaxConnectionsPerIP = cfg.SMTPMaxConcurrentConnections
	cfg.SMTPRatePerMinute, cfg.SMTPRateBurst = 0, 0

	cfg.RelayAddress = relayAddr
	cfg.RelayTLSMode = "off"
	cfg.VerifyDNSResolver = dnsAddr
	cfg.WebhookSigningKey = base64.StdEncoding.EncodeToString([]byte("32-byte seed for webhook signing"))
	cfg.WebhookSigningKeyID = "bench"
	cfg.WebhookAllowInsecure = true
	cfg.WebhookAllowPrivate = true
	return cfg
}

// startLoadTarget starts the SMTP half of a daemon and the far ends it
// delivers to, each of which takes delay to answer, and returns the address
// to send mail to.
func startLoadTarget(b testing.TB, delay time.Duration) string {
	b.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(delay)
		w.WriteHeader(http.StatusNoContent)
	}))
	b.Cleanup(hook.Close)

	cfg := loadSettings(b, startSmartHost(b, delay), startEmptyDNS(b))

	guard, err := egress.New(cfg.egressConfig())
	if err != nil {
		b.Fatal(err)
	}
	signer, err := websign.NewSigner(cfg.WebhookSigningKey, cfg.WebhookSigningKeyID)
	if err != nil {
		b.Fatal(err)
	}
	poster, err := posterhttp.New(posterhttp.Config{Guard: guard, Signer: signer, MaxBytes: cfg.WebhookMaxBytes, Log: log})
	if err != nil {
		b.Fatal(err)
	}

	m, err := buildMail(cfg, loadRoutes(b, hook.URL), poster, discardingInbox{delay: delay}, log)
	if err != nil {
		b.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- m.srv.Serve(m.ln) }()
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.srv.Shutdown(ctx)
		if err := <-served; err != nil {
			b.Errorf("the SMTP server stopped with: %v", err)
		}
	})
	return m.ln.Addr().String()
}

// loadRoutes is where each recipient of loadDomain delivers: the local part
// names the destinations. The endpoint and the inbox encrypt, as the CLI
// sets both up unless told otherwise.
func loadRoutes(b testing.TB, hookURL string) staticRoutes {
	b.Helper()
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		b.Fatal(err)
	}
	recipient := identity.Recipient().String()

	mailbox := []string{"mailbox@elsewhere.test"}
	endpoints := []forward.Endpoint{{ID: "endpoint-1", URL: hookURL, AgeRecipient: recipient, Format: "raw", Encrypt: true}}
	box := &forward.Inbox{ID: "inbox-1", AgeRecipient: recipient}

	return staticRoutes{
		"webhook-json": {Endpoints: []forward.Endpoint{{ID: "endpoint-2", URL: hookURL, AgeRecipient: recipient, Format: "json", Encrypt: true}}},
		"relay":        {Destinations: mailbox},
		"webhook":      {Endpoints: endpoints},
		"inbox":        {Inbox: box},
		"all":          {Destinations: mailbox, Endpoints: endpoints, Inbox: box},
	}
}

// staticRoutes is a forward.Repository that knows the recipients it was
// given and looks nothing up.
type staticRoutes map[string]forward.Route

func (r staticRoutes) ResolveRecipient(_ context.Context, domain, localPart string) (forward.Route, error) {
	route, ok := r[localPart]
	if !ok || domain != loadDomain {
		return forward.Route{}, forward.ErrRecipientNotFound
	}
	route.AddressID = "address-" + localPart
	route.Recipient = localPart + "@" + domain
	return route, nil
}

// discardingInbox is a depositor.Sink that stores nothing: what is measured
// is building and encrypting what an inbox would store, not a database.
type discardingInbox struct{ delay time.Duration }

func (s discardingInbox) Deposit(context.Context, inbox.Deposit) (bool, error) {
	time.Sleep(s.delay)
	return true, nil
}

// startSmartHost starts an SMTP server that accepts every message, reads it
// into a fixed buffer and keeps none of it, and returns its address.
func startSmartHost(b testing.TB, delay time.Duration) string {
	b.Helper()
	srv := smtp.NewServer(smartHost{delay: delay})
	srv.Domain = "smarthost.bench.test"
	srv.AllowInsecureAuth = true
	srv.ReadTimeout, srv.WriteTimeout = time.Minute, time.Minute

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	b.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

type smartHost struct{ delay time.Duration }

func (h smartHost) NewSession(*smtp.Conn) (smtp.Session, error) { return h, nil }
func (smartHost) Mail(string, *smtp.MailOptions) error          { return nil }
func (smartHost) Rcpt(string, *smtp.RcptOptions) error          { return nil }
func (smartHost) Reset()                                        {}
func (smartHost) Logout() error                                 { return nil }

func (h smartHost) Data(r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	time.Sleep(h.delay)
	return err
}

// startEmptyDNS starts a DNS server that answers every question with "no
// such name", and returns its address. Verification then finds a sender that
// publishes nothing, which costs it every lookup it makes and none of the
// network.
func startEmptyDNS(b testing.TB) string {
	b.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = pc.Close() })

	go func() {
		query := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(query)
			if err != nil {
				return
			}
			if reply, ok := noSuchName(query[:n]); ok {
				_, _ = pc.WriteTo(reply, from)
			}
		}
	}()
	return pc.LocalAddr().String()
}

// noSuchName is the NXDOMAIN reply to a DNS query: its header and its one
// question, with nothing after them. ok is false for a packet that is not a
// query with a question.
func noSuchName(query []byte) (reply []byte, ok bool) {
	const header = 12
	if len(query) < header {
		return nil, false
	}
	// The question: a name, as labels up to an empty one, then type and class.
	end := header
	for end < len(query) && query[end] != 0 {
		end += int(query[end]) + 1
	}
	end += 1 + 4
	if end > len(query) {
		return nil, false
	}

	reply = append([]byte(nil), query[:end]...)
	reply[2] = 0x80 | query[2]&0x79 // a response, with the query's opcode and RD
	reply[3] = 0x80 | 3             // recursion available, NXDOMAIN
	reply[4], reply[5] = 0, 1       // one question
	for i := 6; i < header; i++ {   // and no records
		reply[i] = 0
	}
	return reply, true
}

// loadMessage is a well-formed message of size bytes or a few fewer, whose
// lines need no dot-stuffing, so that what is sent is what was built.
func loadMessage(size int) []byte {
	const header = "From: Sender <sender@remote.test>\r\nTo: someone@bench.test\r\nSubject: load\r\n" +
		"Date: Fri, 04 Sep 2026 12:00:00 +0000\r\nMessage-ID: <load@remote.test>\r\n\r\n"
	const line = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789\r\n"
	raw := make([]byte, 0, size)
	raw = append(raw, header...)
	for len(raw)+len(line) <= size {
		raw = append(raw, line...)
	}
	return raw
}

// runSessions sends b.N messages to rcpt at addr from sessions senders at
// once and reports what it measured. declareSize is whether each sender
// says how large its message is.
func runSessions(b *testing.B, addr, rcpt string, message []byte, sessions int, declareSize bool) {
	b.Helper()

	// What the rows before this one left behind goes back to the system, or
	// it would be counted in this one's resident memory.
	debug.FreeOSMemory()

	took := make([]time.Duration, b.N)
	var next, deferred, refused atomic.Int64
	var failed atomic.Pointer[error]

	watch := watchMemory()
	gcBefore := gcCPUSeconds()
	b.SetBytes(int64(len(message)))
	b.ReportAllocs()
	b.ResetTimer()
	start := time.Now()

	var senders sync.WaitGroup
	for range sessions {
		senders.Go(func() {
			for {
				i := next.Add(1) - 1
				if i >= int64(b.N) {
					return
				}
				sent := time.Now()
				code, err := sendOnce(addr, rcpt, message, declareSize)
				took[i] = time.Since(sent)
				switch {
				case err != nil:
					failed.CompareAndSwap(nil, &err)
				case code/100 == 4:
					deferred.Add(1)
				case code/100 == 5:
					refused.Add(1)
				}
			}
		})
	}
	senders.Wait()

	elapsed := time.Since(start)
	b.StopTimer()
	peak := watch.stop()
	if err := failed.Load(); err != nil {
		b.Fatalf("a session ended without an answer about its message: %v", *err)
	}

	n := float64(b.N)
	slices.Sort(took)
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	b.ReportMetric(n/elapsed.Seconds(), "msgs/s")
	b.ReportMetric(ms(percentile(took, 50)), "p50-ms")
	b.ReportMetric(ms(percentile(took, 95)), "p95-ms")
	b.ReportMetric(ms(percentile(took, 99)), "p99-ms")
	b.ReportMetric(100*float64(deferred.Load())/n, "deferred-%")
	b.ReportMetric(100*float64(refused.Load())/n, "refused-%")
	b.ReportMetric(1000*(gcCPUSeconds()-gcBefore)/n, "gc-cpu-ms/msg")
	b.ReportMetric(mebibytes(peak.heap), "peak-heap-MiB")
	b.ReportMetric(mebibytes(peak.live), "peak-live-MiB")
	if peak.resident > 0 {
		b.ReportMetric(mebibytes(peak.resident), "peak-rss-MiB")
	}
}

// percentile is the p-th percentile of sorted, by the nearest-rank method:
// the smallest value that at least p in a hundred are at or under.
func percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := (len(sorted)*p + 99) / 100
	return sorted[max(rank, 1)-1]
}

func mebibytes(n uint64) float64 { return float64(n) / (1 << 20) }

// sendOnce delivers message to rcpt over one connection of its own, and
// returns the reply code that settled it: the one to the message itself, or
// the first refusal before it. err is a connection that ended without one.
//
// It does not return until the server has closed the connection. A server at
// its connection limit turns the next one away, and a sender that counted
// its own close as the end would race the server to it.
//
// Every message goes out under a first field of its own, of one length. An
// inbox takes a message it already holds as a retransmission and stores
// nothing, so the same bytes sent again would measure that answer and not a
// stored message.
func sendOnce(addr, rcpt string, message []byte, declareSize bool) (code int, err error) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		return 0, err
	}
	text := textproto.NewConn(conn)

	// The greeting, then each command, until one is not answered with the
	// code that lets the next one be sent.
	if code, _, err = text.ReadResponse(0); err != nil || code != 220 {
		return code, err
	}
	// With the size, as a server that sends large mail does (RFC 1870),
	// unless this sender is one that does not say.
	first := fmt.Sprintf("X-Load-Sequence: %020d\r\n", sent.Add(1))
	from := "MAIL FROM:<sender@remote.test>"
	if declareSize {
		from += " SIZE=" + strconv.Itoa(len(first)+len(message))
	}
	steps := []struct {
		command string
		want    int
	}{
		{"EHLO client.remote.test", 250},
		{from, 250},
		{"RCPT TO:<" + rcpt + ">", 250},
		{"DATA", 354},
	}
	for _, step := range steps {
		if err := text.PrintfLine("%s", step.command); err != nil {
			return 0, err
		}
		if code, _, err = text.ReadResponse(0); err != nil || code != step.want {
			return code, err
		}
	}

	if _, err := conn.Write([]byte(first)); err != nil {
		return 0, err
	}
	if _, err := conn.Write(message); err != nil {
		return 0, err
	}
	if _, err := conn.Write([]byte(".\r\n")); err != nil {
		return 0, err
	}
	if code, _, err = text.ReadResponse(0); err != nil {
		return code, err
	}

	if err := text.PrintfLine("QUIT"); err == nil {
		_, _ = io.Copy(io.Discard, text.R)
	}
	return code, nil
}

// sent numbers the messages sendOnce has sent.
var sent atomic.Uint64

// memoryPeak is the most memory a process was seen to hold while it was
// watched. resident is zero where it cannot be read.
type memoryPeak struct {
	// heap is the bytes of the Go heap occupied by objects, live or not yet
	// collected.
	heap uint64
	// live is the bytes of the Go heap that the last collection found still
	// in use: what the process was holding on to, with the garbage that
	// heap counts taken away. It is known only as of a collection, so it
	// lags, and a row too short to be collected during reports what the
	// collection before it found.
	live uint64
	// resident is the physical memory of the whole process, as the kernel
	// counts it.
	resident uint64
}

type memoryWatch struct {
	done chan struct{}
	peak chan memoryPeak
}

// watchMemory looks at the memory of this process every sampleEvery until
// stop is called.
func watchMemory() *memoryWatch {
	w := &memoryWatch{done: make(chan struct{}), peak: make(chan memoryPeak, 1)}
	go func() {
		var peak memoryPeak
		heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/live:bytes"}}
		look := func() {
			metrics.Read(heap)
			if heap[0].Value.Kind() == metrics.KindUint64 {
				peak.heap = max(peak.heap, heap[0].Value.Uint64())
			}
			if heap[1].Value.Kind() == metrics.KindUint64 {
				peak.live = max(peak.live, heap[1].Value.Uint64())
			}
			peak.resident = max(peak.resident, residentBytes())
		}
		tick := time.NewTicker(sampleEvery)
		defer tick.Stop()
		for {
			look()
			select {
			case <-tick.C:
			case <-w.done:
				look()
				w.peak <- peak
				return
			}
		}
	}()
	return w
}

func (w *memoryWatch) stop() memoryPeak {
	close(w.done)
	return <-w.peak
}

// residentBytes is the resident set size of this process, from the VmRSS
// line of /proc/self/status, or zero on a system that has no such file.
func residentBytes() uint64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		value, ok := strings.CutPrefix(line, "VmRSS:")
		if !ok {
			continue
		}
		// "   123456 kB"
		kib, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), " kB"), 10, 64)
		if err != nil {
			return 0
		}
		return kib << 10
	}
	return 0
}

// gcCPUSeconds is the processor time this process has spent collecting
// garbage, as the runtime estimates it at the end of each collection.
func gcCPUSeconds() float64 {
	gc := []metrics.Sample{{Name: "/cpu/classes/gc/total:cpu-seconds"}}
	metrics.Read(gc)
	if gc[0].Value.Kind() != metrics.KindFloat64 {
		return 0
	}
	return gc[0].Value.Float64()
}
