// Command webhook-go runs a local receiver for signed, age-encrypted MailVault webhooks.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
)

const (
	defaultKeysURL = "https://api.mailvault.sh/.well-known/mailvault-webhook-keys"
	defaultListen  = "127.0.0.1:8080"
	tolerance      = 5 * time.Minute
	maxBody        = 32 << 20
	maxKeysBody    = 1 << 20
	maxKeyInput    = 64 << 10
	keysTimeout    = 10 * time.Second

	// A cached key set older than this is refetched, so a key the server
	// retired stops verifying here even when no delivery names a new key id.
	maxKeyAge = time.Hour
	// While that refetch keeps failing the old set stays in use, up to this
	// age. Past it nothing verifies: an outage must not keep a retired key
	// trusted for ever.
	keyAgeLimit = 24 * time.Hour
	// Requests nobody has authenticated yet can ask for a refetch, by naming
	// an unknown key id. They get one per interval between them.
	minRefreshInterval = time.Minute
)

type keySet struct {
	keysURL string
	client  *http.Client
	now     func() time.Time
	logf    func(format string, args ...any)

	mu      sync.RWMutex
	keys    map[string]ed25519.PublicKey
	fetched time.Time // when keys was last replaced

	refetchMu sync.Mutex // one refetch at a time
	tried     time.Time  // the last refetch attempt, whether or not it worked
}

func (ks *keySet) clock() time.Time {
	if ks.now != nil {
		return ks.now()
	}
	return time.Now()
}

func (ks *keySet) lookup(id string) (key ed25519.PublicKey, ok bool, age time.Duration) {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	key, ok = ks.keys[id]
	return key, ok, ks.clock().Sub(ks.fetched)
}

func (ks *keySet) get(ctx context.Context, id string) (ed25519.PublicKey, error) {
	k, ok, age := ks.lookup(id)
	if ok && age <= maxKeyAge {
		return k, nil
	}
	// An unknown key id means the server rotated keys, and an old set may
	// still list a key the server has retired. Refetch in both cases.
	if err := ks.refetch(ctx); err != nil {
		// Say so: until a refetch works, deliveries verify against old keys.
		if ks.logf != nil {
			ks.logf("could not refresh signing keys: %v", err)
		}
	}
	k, ok, age = ks.lookup(id)
	switch {
	case !ok:
		return nil, errors.New("unknown signing key id")
	case age > keyAgeLimit:
		return nil, errors.New("signing keys are too old to trust")
	}
	return k, nil
}

// refetch refreshes the key set, unless that was tried moments ago. Requests
// that arrive during a fetch wait for it and then use its result.
func (ks *keySet) refetch(ctx context.Context) error {
	ks.refetchMu.Lock()
	defer ks.refetchMu.Unlock()

	now := ks.clock()
	if !ks.tried.IsZero() && now.Sub(ks.tried) < minRefreshInterval {
		return nil
	}
	ks.tried = now

	// The fetch serves every later request too, so the client that happened
	// to trigger it cannot cancel it by hanging up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keysTimeout)
	defer cancel()
	return ks.refresh(ctx)
}

func (ks *keySet) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ks.keysURL, nil)
	if err != nil {
		return err
	}
	client := ks.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("keys endpoint returned status %d", resp.StatusCode)
	}

	var doc struct {
		Keys []struct {
			ID        string `json:"id"`
			Alg       string `json:"alg"`
			PublicKey string `json:"public_key"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxKeysBody)).Decode(&doc); err != nil {
		return err
	}

	next := make(map[string]ed25519.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.ID == "" || k.Alg != "ed25519" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(k.PublicKey)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		next[k.ID] = ed25519.PublicKey(raw)
	}
	if len(next) == 0 {
		// Trusting no key would reject every delivery. Keep the set we have,
		// and refuse to start without one.
		return errors.New("keys endpoint returned no usable key")
	}
	ks.mu.Lock()
	ks.keys = next
	ks.fetched = ks.clock()
	ks.mu.Unlock()
	return nil
}

// signature is a parsed X-MailVault-Signature header.
type signature struct {
	ts    string // as sent: these bytes are part of what was signed
	at    time.Time
	keyID string
	raw   []byte
}

// parseSignature reads the header and enforces the timestamp window. It needs
// neither the body nor a key, so it runs before either is fetched.
func parseSignature(header string, now time.Time) (signature, error) {
	var ts, keyID, sig string
	for part := range strings.SplitSeq(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return signature{}, errors.New("malformed signature header")
		}
		switch k {
		case "t":
			ts = v
		case "k":
			keyID = v
		case "v1":
			sig = v
		}
	}
	if ts == "" || keyID == "" || sig == "" {
		return signature{}, errors.New("malformed signature header")
	}

	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return signature{}, errors.New("malformed timestamp")
	}
	at := time.Unix(unix, 0)
	if d := now.Sub(at); d > tolerance || d < -tolerance {
		return signature{}, errors.New("signature timestamp outside tolerance")
	}

	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return signature{}, errors.New("malformed signature")
	}
	return signature{ts: ts, at: at, keyID: keyID, raw: raw}, nil
}

// verify checks sig against the raw request body.
func (ks *keySet) verify(ctx context.Context, sig signature, body []byte) error {
	pub, err := ks.get(ctx, sig.keyID)
	if err != nil {
		return err
	}

	signed := make([]byte, 0, len(sig.ts)+1+len(body))
	signed = append(signed, sig.ts...)
	signed = append(signed, '.')
	signed = append(signed, body...)
	if !ed25519.Verify(pub, signed, sig.raw) {
		return errors.New("signature does not verify")
	}
	return nil
}

// webhookDelivery is one decrypted delivery. A json delivery fills the fields
// read from the payload. A raw delivery fills only Raw.
type webhookDelivery struct {
	DeliveryID string `json:"delivery_id"`
	Recipient  string `json:"recipient"`
	Raw        []byte `json:"-"` // RFC822 bytes, under the fields MailVault adds
}

type receiver struct {
	keys      *keySet
	ids       []age.Identity
	now       func() time.Time
	logger    *log.Logger
	onMessage func(webhookDelivery) error

	// verifyEndpoint names the endpoint whose endpoint.verify challenge is
	// answered. Left empty, every challenge is refused.
	verifyEndpoint string
	// recipients, when set, are the only addresses a json delivery is
	// accepted for.
	recipients []string

	mu       sync.Mutex
	seen     map[string]bool   // idempotency key: false in flight, true handled
	sigs     map[string]sigPin // signature: the key it first arrived with
	verified string            // the one verification token answered in this run
}

type sigPin struct {
	idemKey string
	expires time.Time // when the signature leaves the timestamp window
}

type claimState int

const (
	claimed claimState = iota // ours to handle
	inFlight
	handled
	expired // the signature left the timestamp window on the way here
)

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	// The header alone settles a missing, malformed or stale signature, so
	// nobody gets a body of up to 32 MiB buffered without one.
	sig, err := parseSignature(r.Header.Get("X-MailVault-Signature"), rc.clock())
	if err != nil {
		rc.logf("rejected webhook: invalid signature")
		w.WriteHeader(http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		status := http.StatusServiceUnavailable
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			status = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(status)
		return
	}

	// Verify before touching the private key or parsing the payload.
	if err := rc.keys.verify(r.Context(), sig, body); err != nil {
		rc.logf("rejected webhook: invalid signature")
		w.WriteHeader(http.StatusForbidden)
		return
	}

	enc := r.Header.Get("X-MailVault-Encryption")
	if enc == "none" {
		rc.answerChallenge(w, body)
		return
	}

	// Deduplicate on X-MailVault-Idempotency-Key, never on X-MailVault-Delivery.
	idemKey := r.Header.Get("X-MailVault-Idempotency-Key")
	format := r.Header.Get("X-MailVault-Format")
	if idemKey == "" || enc != "age" || (format != "json" && format != "raw") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	key, state := rc.claim(idemKey, sig)
	switch state {
	case expired:
		rc.logf("rejected webhook: invalid signature")
		w.WriteHeader(http.StatusForbidden)
		return
	case handled:
		rc.logf("duplicate delivery ignored")
		w.WriteHeader(http.StatusOK)
		return
	case inFlight:
		// Another attempt is still being handled and may yet fail. A 2xx now
		// would end the sender's retries, so ask for this one to come back.
		rc.logf("duplicate delivery deferred: first attempt still in progress")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	// Settle the claim however this ends, a panic in the handler included:
	// an attempt that failed has to leave the key free for the retry.
	ok := false
	defer func() { rc.settle(key, ok) }()

	delivery, status := rc.handle(format, body)
	ok = status == http.StatusOK
	if ok {
		// Log only the delivery id. Keep keys, addresses, and message content out of logs.
		if delivery.DeliveryID != "" {
			rc.logf("accepted delivery %q", delivery.DeliveryID)
		} else {
			rc.logf("accepted delivery")
		}
	}
	w.WriteHeader(status)
}

func (rc *receiver) answerChallenge(w http.ResponseWriter, body []byte) {
	var challenge struct {
		Type     string `json:"type"`
		Token    string `json:"token"`
		Endpoint string `json:"endpoint"`
	}
	if json.Unmarshal(body, &challenge) != nil || challenge.Type != "endpoint.verify" || challenge.Token == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// One key signs for the whole MailVault server, so a valid signature does
	// not say whose endpoint this is. Anyone with an account there can add
	// this URL. Echo the token only for the endpoint being verified now.
	//
	// A name can be guessed, so it is not enough either. The token is the
	// same every time MailVault challenges one endpoint, and no two endpoints
	// share one: after the first answer, only that token is answered again.
	if rc.verifyEndpoint == "" || challenge.Endpoint != rc.verifyEndpoint || !rc.verifying(challenge.Token) {
		rc.logf("refused endpoint.verify challenge for endpoint %q", challenge.Endpoint)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": challenge.Token})
	rc.logf("answered endpoint.verify challenge")
}

// verifying reports whether token is the one this run answers challenges for.
// The first token asked about becomes that one.
func (rc *receiver) verifying(token string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.verified == "" {
		rc.verified = token
	}
	return rc.verified == token
}

func (rc *receiver) clock() time.Time {
	if rc.now != nil {
		return rc.now()
	}
	return time.Now()
}

// claim reserves a delivery under its idempotency key, or reports that the
// key is taken. Checking and reserving happen under one lock, so two attempts
// that arrive together cannot both be handled.
func (rc *receiver) claim(idemKey string, sig signature) (string, claimState) {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	// The signature covers the timestamp and the body, not the idempotency
	// key, so a captured request could be sent again inside the window under
	// a new key. Hold every signature to the key it first arrived with.
	//
	// A signature is forgotten when it leaves the window. Reading the body
	// took time, so check the window again, on the clock that decides what
	// has been forgotten. Otherwise a replay that sent its body slowly would
	// arrive here after its signature was dropped.
	now := rc.clock()
	if now.After(sig.at.Add(tolerance)) {
		return "", expired
	}
	for s, pin := range rc.sigs {
		if now.After(pin.expires) {
			delete(rc.sigs, s)
		}
	}
	if pin, replayed := rc.sigs[string(sig.raw)]; replayed {
		idemKey = pin.idemKey
	} else {
		if rc.sigs == nil {
			rc.sigs = make(map[string]sigPin)
		}
		rc.sigs[string(sig.raw)] = sigPin{idemKey: idemKey, expires: sig.at.Add(tolerance)}
	}

	if done, known := rc.seen[idemKey]; known {
		if done {
			return idemKey, handled
		}
		return idemKey, inFlight
	}
	if rc.seen == nil {
		rc.seen = make(map[string]bool)
	}
	rc.seen[idemKey] = false
	return idemKey, claimed
}

// settle records a claimed delivery as handled, or frees its key for a retry.
func (rc *receiver) settle(idemKey string, ok bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if ok {
		rc.seen[idemKey] = true
	} else {
		delete(rc.seen, idemKey)
	}
}

// handle decrypts one delivery and passes it on. It returns the status to
// answer with.
func (rc *receiver) handle(format string, body []byte) (webhookDelivery, int) {
	var delivery webhookDelivery

	plain, err := decrypt(rc.ids, body)
	if err != nil {
		rc.logf("decryption failed")
		return delivery, http.StatusServiceUnavailable
	}

	if format == "raw" {
		delivery.Raw = plain
	} else if err := json.Unmarshal(plain, &delivery); err != nil {
		rc.logf("invalid delivery payload")
		return delivery, http.StatusServiceUnavailable
	}

	// A raw payload is the message alone: it names no recipient, so it never
	// passes a recipient list. The format header is not signed, and letting
	// raw through would let anything through.
	if len(rc.recipients) > 0 && (format == "raw" || !rc.expects(delivery.Recipient)) {
		rc.logf("rejected delivery: unexpected recipient")
		return delivery, http.StatusForbidden
	}

	if rc.onMessage != nil {
		if err := rc.onMessage(delivery); err != nil {
			rc.logf("delivery handler failed")
			return delivery, http.StatusServiceUnavailable
		}
	}
	return delivery, http.StatusOK
}

func (rc *receiver) expects(recipient string) bool {
	for _, want := range rc.recipients {
		if strings.EqualFold(want, recipient) {
			return true
		}
	}
	return false
}

func (rc *receiver) logf(format string, args ...any) {
	if rc.logger != nil {
		rc.logger.Printf(format, args...)
	}
}

func decrypt(ids []age.Identity, body []byte) ([]byte, error) {
	r, err := age.Decrypt(bytes.NewReader(body), ids...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func main() {
	keysURL := os.Getenv("MAILVAULT_KEYS_URL")
	if keysURL == "" {
		keysURL = defaultKeysURL
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = defaultListen
	}
	var recipients []string
	for rcpt := range strings.SplitSeq(os.Getenv("MAILVAULT_RECIPIENTS"), ",") {
		if rcpt = strings.TrimSpace(rcpt); rcpt != "" {
			recipients = append(recipients, rcpt)
		}
	}

	keyData, err := io.ReadAll(io.LimitReader(os.Stdin, maxKeyInput))
	if err != nil {
		log.Fatal(err)
	}
	ids, err := age.ParseIdentities(bytes.NewReader(keyData))
	if err != nil {
		log.Fatal("failed to parse age identity from stdin")
	}

	ks := &keySet{
		keysURL: keysURL,
		client:  &http.Client{Timeout: keysTimeout},
		logf:    log.Printf,
	}
	ctx, cancel := context.WithTimeout(context.Background(), keysTimeout)
	err = ks.refresh(ctx)
	cancel()
	if err != nil {
		log.Fatalf("failed to fetch webhook signing keys: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/mailvault", &receiver{
		keys:           ks,
		ids:            ids,
		logger:         log.New(os.Stdout, "", log.LstdFlags),
		verifyEndpoint: os.Getenv("MAILVAULT_VERIFY_ENDPOINT"),
		recipients:     recipients,
	})

	srv := newServer(addr, mux)
	log.Println("webhook receiver listening")
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// newServer bounds every phase of a request. Without the read and write
// timeouts a client could hold a connection open for as long as it liked.
func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       time.Minute,
	}
}
