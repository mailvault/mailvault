package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
)

type testHarness struct {
	rc      *receiver
	logs    *bytes.Buffer
	fetches *atomic.Int32
	privKey string
	// emptyKeys makes the keys endpoint answer 200 with no keys at all.
	emptyKeys *atomic.Bool
	sign      func(body []byte, ts time.Time) string
	encrypt   func(plain []byte) []byte
	rotate    func()
	// advance moves the clock the receiver and its key set read.
	advance func(d time.Duration)
}

func newTestHarness(t *testing.T, now time.Time) *testHarness {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	currentID := "1"
	currentPub := pub
	currentPriv := priv
	var keyFetches atomic.Int32
	var emptyKeys atomic.Bool

	keysSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyFetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if emptyKeys.Load() {
			_, _ = io.WriteString(w, `{"keys":[]}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{
				{
					"id":         currentID,
					"alg":        "ed25519",
					"public_key": base64.StdEncoding.EncodeToString(currentPub),
				},
			},
		})
	}))
	t.Cleanup(keysSrv.Close)

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	clock := func() time.Time { return now }
	logger := log.New(&buf, "", 0)
	ks := &keySet{keysURL: keysSrv.URL, client: keysSrv.Client(), now: clock, logf: logger.Printf}
	if err := ks.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	rc := &receiver{
		keys:   ks,
		ids:    []age.Identity{id},
		now:    clock,
		logger: logger,
	}

	return &testHarness{
		rc:        rc,
		logs:      &buf,
		fetches:   &keyFetches,
		privKey:   id.String(),
		emptyKeys: &emptyKeys,
		sign: func(body []byte, ts time.Time) string {
			unix := strconv.FormatInt(ts.Unix(), 10)
			signed := append([]byte(unix+"."), body...)
			sig := ed25519.Sign(currentPriv, signed)
			return fmt.Sprintf("t=%s,k=%s,v1=%s", unix, currentID, base64.StdEncoding.EncodeToString(sig))
		},
		encrypt: func(plain []byte) []byte {
			var out bytes.Buffer
			w, err := age.Encrypt(&out, id.Recipient())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(plain); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			return out.Bytes()
		},
		rotate: func() {
			nextPub, nextPriv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			currentID = "2"
			currentPub = nextPub
			currentPriv = nextPriv
		},
		advance: func(d time.Duration) { now = now.Add(d) },
	}
}

// deliver posts one encrypted delivery to the receiver.
func (h *testHarness) deliver(body io.Reader, format, idemKey, sig string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mailvault", body)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-MailVault-Format", format)
	req.Header.Set("X-MailVault-Encryption", "age")
	req.Header.Set("X-MailVault-Idempotency-Key", idemKey)
	req.Header.Set("X-MailVault-Signature", sig)
	rec := httptest.NewRecorder()
	h.rc.ServeHTTP(rec, req)
	return rec
}

// unverifiableSig is a well-formed signature header that no key signed.
func unverifiableSig(ts time.Time, keyID string) string {
	return fmt.Sprintf("t=%d,k=%s,v1=%s", ts.Unix(), keyID,
		base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)))
}

func TestReceiver_VerificationChallenge(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)
	h.rc.verifyEndpoint = "local"

	body := []byte(`{"type":"endpoint.verify","token":"tok-12345","endpoint":"local"}`)
	req := httptest.NewRequest(http.MethodPost, "/mailvault", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-MailVault-Format", "json")
	req.Header.Set("X-MailVault-Encryption", "none")
	req.Header.Set("X-MailVault-Delivery", "del-verify")
	req.Header.Set("X-MailVault-Signature", h.sign(body, now))

	rec := httptest.NewRecorder()
	h.rc.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["token"] != "tok-12345" {
		t.Fatalf("token = %q, want %q", resp["token"], "tok-12345")
	}
	if strings.Contains(h.logs.String(), "tok-12345") {
		t.Fatalf("challenge token must not be logged, got %q", h.logs.String())
	}
}

func TestReceiver_EncryptedDeliveryAndDuplicate(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var handled int
	h.rc.onMessage = func(d webhookDelivery) error {
		handled++
		if d.DeliveryID != "8f14e45f-ceea-167a-5a36-dedd4bea2543" {
			t.Errorf("delivery_id = %q", d.DeliveryID)
		}
		return nil
	}

	const (
		secretSender    = "sender@corp.example"
		secretRecipient = "inbox@example.test"
		secretSubject   = "synthetic secret subject"
		secretBody      = "synthetic secret body text"
	)
	plain := fmt.Sprintf(`{
		"delivery_id": "8f14e45f-ceea-167a-5a36-dedd4bea2543",
		"recipient": %q,
		"envelope": {"mail_from": %q},
		"message": {"subject": %q, "text_body": %q}
	}`, secretRecipient, secretSender, secretSubject, secretBody)
	ciphertext := h.encrypt([]byte(plain))

	post := func(attemptID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mailvault", bytes.NewReader(ciphertext))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-MailVault-Format", "json")
		req.Header.Set("X-MailVault-Encryption", "age")
		req.Header.Set("X-MailVault-Idempotency-Key", "sha256-fixed-key")
		req.Header.Set("X-MailVault-Delivery", attemptID)
		req.Header.Set("X-MailVault-Signature", h.sign(ciphertext, now))
		rec := httptest.NewRecorder()
		h.rc.ServeHTTP(rec, req)
		return rec
	}

	if rec := post("attempt-1"); rec.Code != http.StatusOK {
		t.Fatalf("first delivery status = %d, want %d", rec.Code, http.StatusOK)
	}
	// Same idempotency key with a new delivery UUID must be treated as a duplicate.
	if rec := post("attempt-2"); rec.Code != http.StatusOK {
		t.Fatalf("duplicate delivery status = %d, want %d", rec.Code, http.StatusOK)
	}
	if handled != 1 {
		t.Fatalf("handled = %d, want 1", handled)
	}

	logged := h.logs.String()
	for _, sensitive := range []string{h.privKey, secretSender, secretRecipient, secretSubject, secretBody} {
		if strings.Contains(logged, sensitive) {
			t.Errorf("sensitive value leaked to logs: %q", sensitive)
		}
	}
}

func TestReceiver_KeyRotationRefetchesOnce(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	if got := h.fetches.Load(); got != 1 {
		t.Fatalf("initial fetches = %d, want 1", got)
	}
	h.rotate()

	ciphertext := h.encrypt([]byte(`{"delivery_id":"rot-1"}`))
	req := httptest.NewRequest(http.MethodPost, "/mailvault", bytes.NewReader(ciphertext))
	req.Header.Set("X-MailVault-Format", "json")
	req.Header.Set("X-MailVault-Encryption", "age")
	req.Header.Set("X-MailVault-Idempotency-Key", "idem-rot-1")
	req.Header.Set("X-MailVault-Signature", h.sign(ciphertext, now))

	rec := httptest.NewRecorder()
	h.rc.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := h.fetches.Load(); got != 2 {
		t.Fatalf("fetches after rotation = %d, want 2", got)
	}
}

func TestReceiver_RejectsInvalidRequests(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	ciphertext := h.encrypt([]byte(`{"delivery_id":"bad-1"}`))

	cases := []struct {
		name string
		sig  string
		idem string
		want int
	}{
		{"bad signature", "t=" + strconv.FormatInt(now.Unix(), 10) + ",k=1,v1=" + base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)), "idem-1", http.StatusForbidden},
		{"stale timestamp", h.sign(ciphertext, now.Add(-tolerance-time.Second)), "idem-2", http.StatusForbidden},
		{"future timestamp", h.sign(ciphertext, now.Add(tolerance+time.Second)), "idem-3", http.StatusForbidden},
		{"missing idempotency key", h.sign(ciphertext, now), "", http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mailvault", bytes.NewReader(ciphertext))
			req.Header.Set("X-MailVault-Format", "json")
			req.Header.Set("X-MailVault-Encryption", "age")
			req.Header.Set("X-MailVault-Signature", tc.sig)
			if tc.idem != "" {
				req.Header.Set("X-MailVault-Idempotency-Key", tc.idem)
			}
			rec := httptest.NewRecorder()
			h.rc.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
			raw, _ := io.ReadAll(rec.Body)
			if len(raw) != 0 {
				t.Errorf("expected empty error body, got %q", raw)
			}
		})
	}
}

func TestReceiver_ConcurrentDuplicateIsHandledOnce(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var handled atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	h.rc.onMessage = func(webhookDelivery) error {
		if handled.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	}

	const idemKey = "idem-slow"
	attempt := func() *httptest.ResponseRecorder {
		// Every attempt is encrypted and signed afresh, as the server does.
		ciphertext := h.encrypt([]byte(`{"delivery_id":"slow-1"}`))
		return h.deliver(bytes.NewReader(ciphertext), "json", idemKey, h.sign(ciphertext, now))
	}

	first := make(chan int, 1)
	go func() { first <- attempt().Code }()
	<-entered

	// The sender retransmits while the first attempt is still in the handler.
	// Answering 2xx here would lose the message if the first attempt failed.
	if rec := attempt(); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("retry during first attempt: status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}

	close(release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first attempt status = %d, want %d", code, http.StatusOK)
	}
	if rec := attempt(); rec.Code != http.StatusOK {
		t.Errorf("retry after first attempt: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := handled.Load(); got != 1 {
		t.Errorf("handled = %d, want 1", got)
	}
}

func TestReceiver_FailedDeliveryIsHandledAgainOnRetry(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var handled int
	h.rc.onMessage = func(webhookDelivery) error {
		handled++
		if handled == 1 {
			return fmt.Errorf("synthetic handler failure")
		}
		return nil
	}

	attempt := func() int {
		ciphertext := h.encrypt([]byte(`{"delivery_id":"flaky-1"}`))
		return h.deliver(bytes.NewReader(ciphertext), "json", "idem-flaky", h.sign(ciphertext, now)).Code
	}

	if code := attempt(); code != http.StatusServiceUnavailable {
		t.Fatalf("failed attempt status = %d, want %d", code, http.StatusServiceUnavailable)
	}
	if code := attempt(); code != http.StatusOK {
		t.Fatalf("retry status = %d, want %d", code, http.StatusOK)
	}
	if handled != 2 {
		t.Fatalf("handled = %d, want 2", handled)
	}
}

func TestReceiver_ReplayedSignatureUnderNewIdempotencyKeyIsDuplicate(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var handled int
	h.rc.onMessage = func(webhookDelivery) error {
		handled++
		return nil
	}

	ciphertext := h.encrypt([]byte(`{"delivery_id":"replay-1"}`))
	sig := h.sign(ciphertext, now)
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-original", sig); rec.Code != http.StatusOK {
		t.Fatalf("original status = %d, want %d", rec.Code, http.StatusOK)
	}

	// The signature covers the timestamp and the body, not the idempotency
	// key, so a captured request can be resent under another key.
	parts := strings.Split(sig, ",")
	reordered := parts[2] + ", " + parts[1] + ", " + parts[0]
	for name, replay := range map[string]string{"same header": sig, "reordered header": reordered} {
		rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-forged-"+name, replay)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: replay status = %d, want %d", name, rec.Code, http.StatusOK)
		}
	}
	if handled != 1 {
		t.Fatalf("handled = %d, want 1", handled)
	}
}

func TestReceiver_MalformedSignatureDoesNotFetchKeys(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	ciphertext := h.encrypt([]byte(`{"delivery_id":"bad-sig"}`))
	sig := fmt.Sprintf("t=%d,k=unknown,v1=x", now.Unix())
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-bad-sig", sig); rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if got := h.fetches.Load(); got != 1 {
		t.Fatalf("fetches = %d, want 1 (startup only)", got)
	}
}

func TestReceiver_UnknownKeyIDsRefetchAtMostOncePerInterval(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	ciphertext := h.encrypt([]byte(`{"delivery_id":"flood"}`))
	for i := range 5 {
		sig := unverifiableSig(now, fmt.Sprintf("unknown-%d", i))
		if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-flood", sig); rec.Code != http.StatusForbidden {
			t.Fatalf("request %d: status = %d, want %d", i, rec.Code, http.StatusForbidden)
		}
	}
	if got := h.fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2 (startup and one refetch)", got)
	}
}

func TestKeySet_RefreshRejectsEmptyKeySet(t *testing.T) {
	h := newTestHarness(t, time.Unix(1700000000, 0))
	h.emptyKeys.Store(true)

	// A receiver must not start, or carry on, trusting no key at all.
	if err := h.rc.keys.refresh(t.Context()); err == nil {
		t.Fatal("refresh accepted a key set with no usable key")
	}
}

func TestReceiver_EmptyKeySetKeepsCachedKeys(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)
	h.emptyKeys.Store(true)

	ciphertext := h.encrypt([]byte(`{"delivery_id":"keep-1"}`))
	// An unknown key id makes the receiver refetch, and the answer is empty.
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-keep-0", unverifiableSig(now, "unknown")); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown key status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if got := h.fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-keep-1", h.sign(ciphertext, now)); rec.Code != http.StatusOK {
		t.Fatalf("delivery signed with the cached key: status = %d, want %d", rec.Code, http.StatusOK)
	}
}

// countingReader records whether the request body was read at all.
type countingReader struct {
	r     io.Reader
	reads atomic.Int32
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.r.Read(p)
}

func TestReceiver_RejectsBadSignatureHeaderWithoutReadingBody(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)
	ciphertext := h.encrypt([]byte(`{"delivery_id":"unread"}`))

	cases := map[string]string{
		"missing header":      "",
		"stale timestamp":     h.sign(ciphertext, now.Add(-tolerance-time.Second)),
		"malformed signature": fmt.Sprintf("t=%d,k=1,v1=x", now.Unix()),
	}
	for name, sig := range cases {
		t.Run(name, func(t *testing.T) {
			body := &countingReader{r: bytes.NewReader(ciphertext)}
			if rec := h.deliver(body, "json", "idem-unread", sig); rec.Code != http.StatusForbidden {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
			}
			if got := body.reads.Load(); got != 0 {
				t.Errorf("body was read %d times before the header was checked", got)
			}
		})
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestReceiver_RejectsOversizedBody(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	body := io.LimitReader(zeroReader{}, maxBody+1)
	if rec := h.deliver(body, "json", "idem-big", unverifiableSig(now, "1")); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestReceiver_RejectsUnknownFormat(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var handled int
	h.rc.onMessage = func(webhookDelivery) error {
		handled++
		return nil
	}

	ciphertext := h.encrypt([]byte(`{"delivery_id":"fmt-1"}`))
	for _, format := range []string{"", "xml"} {
		rec := h.deliver(bytes.NewReader(ciphertext), format, "idem-fmt-"+format, h.sign(ciphertext, now))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("format %q: status = %d, want %d", format, rec.Code, http.StatusBadRequest)
		}
	}
	if handled != 0 {
		t.Fatalf("handled = %d, want 0", handled)
	}
}

func TestReceiver_RawDelivery(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var got []webhookDelivery
	h.rc.onMessage = func(d webhookDelivery) error {
		got = append(got, d)
		return nil
	}

	const rawSubject = "synthetic raw subject"
	raw := []byte("Authentication-Results: mx.example.test; spf=pass\r\n" +
		"From: sender@corp.example\r\nSubject: " + rawSubject + "\r\n\r\nsynthetic raw body\r\n")
	ciphertext := h.encrypt(raw)

	rec := h.deliver(bytes.NewReader(ciphertext), "raw", "idem-raw-1", h.sign(ciphertext, now))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if len(got) != 1 || !bytes.Equal(got[0].Raw, raw) {
		t.Fatalf("handler did not receive the RFC822 bytes as posted: %+v", got)
	}
	if strings.Contains(h.logs.String(), rawSubject) {
		t.Errorf("message content leaked to logs: %q", h.logs.String())
	}
}

func TestReceiver_RetiredKeyStopsVerifyingOnceKeySetIsOld(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	// Signed with key 1 for a moment after the cached set has aged out.
	later := now.Add(maxKeyAge + time.Second)
	ciphertext := h.encrypt([]byte(`{"delivery_id":"retired-1"}`))
	sig := h.sign(ciphertext, later)

	// The server retires key 1. No delivery names an unknown key id, so only
	// the age of the cached set can make the receiver notice.
	h.rotate()
	h.advance(maxKeyAge + time.Second)

	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-retired", sig); rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if got := h.fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
}

func TestReceiver_OldKeySetIsKeptWhenRefetchFails(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	h.advance(maxKeyAge + time.Second)
	h.emptyKeys.Store(true) // the refetch finds nothing usable
	ciphertext := h.encrypt([]byte(`{"delivery_id":"outage-1"}`))
	sig := h.sign(ciphertext, now.Add(maxKeyAge+time.Second))

	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-outage", sig); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := h.fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2 (a refetch was attempted)", got)
	}
	// The operator has to be able to see that old keys are in use.
	if !strings.Contains(h.logs.String(), "could not refresh signing keys") {
		t.Errorf("failed refetch was not logged: %q", h.logs.String())
	}
}

func TestReceiver_RefetchesAgainAfterInterval(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	ciphertext := h.encrypt([]byte(`{"delivery_id":"interval-1"}`))
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-interval", unverifiableSig(now, "unknown")); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown key status = %d, want %d", rec.Code, http.StatusForbidden)
	}

	// A rotation right after a refetch is picked up once the interval passed.
	h.rotate()
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-interval", h.sign(ciphertext, now)); rec.Code != http.StatusForbidden {
		t.Fatalf("inside the interval: status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	h.advance(minRefreshInterval)
	later := now.Add(minRefreshInterval)
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-interval", h.sign(ciphertext, later)); rec.Code != http.StatusOK {
		t.Fatalf("after the interval: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := h.fetches.Load(); got != 3 {
		t.Fatalf("fetches = %d, want 3", got)
	}
}

func TestReceiver_RefusesUnexpectedVerificationChallenge(t *testing.T) {
	now := time.Unix(1700000000, 0)

	cases := []struct {
		name           string
		verifyEndpoint string
	}{
		{"no endpoint is being verified", ""},
		{"another endpoint is being verified", "prod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t, now)
			h.rc.verifyEndpoint = tc.verifyEndpoint

			// Signed by the server, but for an endpoint somebody else added.
			body := []byte(`{"type":"endpoint.verify","token":"tok-67890","endpoint":"local"}`)
			req := httptest.NewRequest(http.MethodPost, "/mailvault", bytes.NewReader(body))
			req.Header.Set("X-MailVault-Format", "json")
			req.Header.Set("X-MailVault-Encryption", "none")
			req.Header.Set("X-MailVault-Signature", h.sign(body, now))
			rec := httptest.NewRecorder()
			h.rc.ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
			}
			if strings.Contains(rec.Body.String(), "tok-67890") {
				t.Errorf("token echoed for an unexpected challenge: %q", rec.Body.String())
			}
		})
	}
}

func TestReceiver_RefusesDeliveryForUnexpectedRecipient(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)
	h.rc.recipients = []string{"inbox@example.test"}

	var handled []string
	h.rc.onMessage = func(d webhookDelivery) error {
		handled = append(handled, d.Recipient)
		return nil
	}

	post := func(recipient string) int {
		ciphertext := h.encrypt(fmt.Appendf(nil, `{"delivery_id":"rcpt-1","recipient":%q}`, recipient))
		return h.deliver(bytes.NewReader(ciphertext), "json", "idem-"+recipient, h.sign(ciphertext, now)).Code
	}

	if code := post("someone@elsewhere.example"); code != http.StatusForbidden {
		t.Errorf("unexpected recipient: status = %d, want %d", code, http.StatusForbidden)
	}
	if code := post("Inbox@Example.test"); code != http.StatusOK {
		t.Errorf("expected recipient: status = %d, want %d", code, http.StatusOK)
	}
	if len(handled) != 1 || handled[0] != "Inbox@Example.test" {
		t.Errorf("handled = %q, want only the expected recipient", handled)
	}
	if strings.Contains(h.logs.String(), "elsewhere.example") {
		t.Errorf("recipient address leaked to logs: %q", h.logs.String())
	}
}

func TestNewServer_BoundsSlowClients(t *testing.T) {
	srv := newServer("127.0.0.1:0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 {
		t.Fatalf("timeouts = header %v, read %v, write %v; all must be set",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout)
	}
}

func TestReceiver_KeySetPastItsLimitIsNotTrusted(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	// Whoever can keep the keys endpoint failing must not be able to keep a
	// retired key verifying for ever.
	h.advance(keyAgeLimit + time.Second)
	h.emptyKeys.Store(true)
	ciphertext := h.encrypt([]byte(`{"delivery_id":"limit-1"}`))
	sig := h.sign(ciphertext, now.Add(keyAgeLimit+time.Second))

	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-limit", sig); rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestReceiver_RefusesRawDeliveryWhenRecipientsAreRestricted(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)
	h.rc.recipients = []string{"inbox@example.test"}

	var handled int
	h.rc.onMessage = func(webhookDelivery) error {
		handled++
		return nil
	}

	// A raw payload names no recipient, and the format header is not signed.
	// Accepting it would let anything past the recipient list.
	ciphertext := h.encrypt([]byte("Subject: synthetic\r\n\r\nbody\r\n"))
	rec := h.deliver(bytes.NewReader(ciphertext), "raw", "idem-raw-restricted", h.sign(ciphertext, now))
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if handled != 0 {
		t.Errorf("handled = %d, want 0", handled)
	}
}

// hookReader runs a hook the first time the request body is read.
type hookReader struct {
	r    io.Reader
	hook func()
}

func (h *hookReader) Read(p []byte) (int, error) {
	if h.hook != nil {
		hook := h.hook
		h.hook = nil
		hook()
	}
	return h.r.Read(p)
}

func TestReceiver_ReplayThatOutlivesTheWindowWhileSendingItsBodyIsRefused(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

	var handled int
	h.rc.onMessage = func(webhookDelivery) error {
		handled++
		return nil
	}

	ciphertext := h.encrypt([]byte(`{"delivery_id":"slow-replay-1"}`))
	sig := h.sign(ciphertext, now)
	if rec := h.deliver(bytes.NewReader(ciphertext), "json", "idem-original", sig); rec.Code != http.StatusOK {
		t.Fatalf("original status = %d, want %d", rec.Code, http.StatusOK)
	}

	// The replay starts inside the window and trickles its body in. By the
	// time the body is complete the window is over, and another delivery has
	// made the receiver forget the signature.
	body := &hookReader{r: bytes.NewReader(ciphertext), hook: func() {
		h.advance(tolerance + time.Second)
		later := now.Add(tolerance + time.Second)
		other := h.encrypt([]byte(`{"delivery_id":"other-1"}`))
		if rec := h.deliver(bytes.NewReader(other), "json", "idem-other", h.sign(other, later)); rec.Code != http.StatusOK {
			t.Errorf("unrelated delivery status = %d, want %d", rec.Code, http.StatusOK)
		}
	}}
	if rec := h.deliver(body, "json", "idem-forged", sig); rec.Code != http.StatusForbidden {
		t.Errorf("replay status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if handled != 2 {
		t.Fatalf("handled = %d, want 2 (the original and the unrelated delivery)", handled)
	}
}

func TestReceiver_AnswersOnlyOneVerificationTokenPerRun(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)
	h.rc.verifyEndpoint = "local"

	challenge := func(token string) *httptest.ResponseRecorder {
		body := fmt.Appendf(nil, `{"type":"endpoint.verify","token":%q,"endpoint":"local"}`, token)
		req := httptest.NewRequest(http.MethodPost, "/mailvault", bytes.NewReader(body))
		req.Header.Set("X-MailVault-Format", "json")
		req.Header.Set("X-MailVault-Encryption", "none")
		req.Header.Set("X-MailVault-Signature", h.sign(body, now))
		rec := httptest.NewRecorder()
		h.rc.ServeHTTP(rec, req)
		return rec
	}

	if rec := challenge("tok-mine"); rec.Code != http.StatusOK {
		t.Fatalf("first challenge status = %d, want %d", rec.Code, http.StatusOK)
	}
	// Another account can add this URL under the same endpoint name. Its
	// challenge is signed by the same key and differs only in the token.
	if rec := challenge("tok-theirs"); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "tok-theirs") {
		t.Errorf("second token: status = %d, body = %q; want %d and no token", rec.Code, rec.Body.String(), http.StatusForbidden)
	}
	// `endpoint add` and `endpoint verify` both post the same token.
	if rec := challenge("tok-mine"); rec.Code != http.StatusOK {
		t.Errorf("first token again: status = %d, want %d", rec.Code, http.StatusOK)
	}
}
