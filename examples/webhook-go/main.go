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
)

type keySet struct {
	keysURL string
	client  *http.Client

	mu   sync.RWMutex
	keys map[string]ed25519.PublicKey
}

func (ks *keySet) get(ctx context.Context, id string) (ed25519.PublicKey, error) {
	ks.mu.RLock()
	k, ok := ks.keys[id]
	ks.mu.RUnlock()
	if ok {
		return k, nil
	}
	// An unknown key id means the server rotated keys; refetch once.
	if err := ks.refresh(ctx); err != nil {
		return nil, err
	}
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	if k, ok := ks.keys[id]; ok {
		return k, nil
	}
	return nil, errors.New("unknown signing key id")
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
	ks.mu.Lock()
	ks.keys = next
	ks.mu.Unlock()
	return nil
}

// verify checks X-MailVault-Signature against the raw request body.
// The timestamp window is enforced before fetching keys or checking Ed25519.
func (ks *keySet) verify(ctx context.Context, header string, body []byte, now time.Time) error {
	var ts, keyID, sig string
	for part := range strings.SplitSeq(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return errors.New("malformed signature header")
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
		return errors.New("malformed signature header")
	}

	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errors.New("malformed timestamp")
	}
	if d := now.Sub(time.Unix(unix, 0)); d > tolerance || d < -tolerance {
		return errors.New("signature timestamp outside tolerance")
	}

	pub, err := ks.get(ctx, keyID)
	if err != nil {
		return err
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return errors.New("malformed signature")
	}

	signed := make([]byte, 0, len(ts)+1+len(body))
	signed = append(signed, ts...)
	signed = append(signed, '.')
	signed = append(signed, body...)
	if !ed25519.Verify(pub, signed, raw) {
		return errors.New("signature does not verify")
	}
	return nil
}

type webhookDelivery struct {
	DeliveryID string `json:"delivery_id"`
}

type receiver struct {
	keys      *keySet
	ids       []age.Identity
	now       func() time.Time
	logger    *log.Logger
	onMessage func(webhookDelivery) error

	mu   sync.Mutex
	seen map[string]struct{}
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if len(body) > maxBody {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}

	now := time.Now
	if rc.now != nil {
		now = rc.now
	}
	// Verify before touching the private key or parsing the payload.
	if err := rc.keys.verify(r.Context(), r.Header.Get("X-MailVault-Signature"), body, now()); err != nil {
		rc.logf("rejected webhook: invalid signature")
		w.WriteHeader(http.StatusForbidden)
		return
	}

	enc := r.Header.Get("X-MailVault-Encryption")
	if enc == "none" {
		var challenge struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}
		if json.Unmarshal(body, &challenge) == nil && challenge.Type == "endpoint.verify" {
			if challenge.Token == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"token": challenge.Token})
			rc.logf("answered endpoint.verify challenge")
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Deduplicate on X-MailVault-Idempotency-Key, never on X-MailVault-Delivery.
	idemKey := r.Header.Get("X-MailVault-Idempotency-Key")
	if idemKey == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if enc != "age" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	rc.mu.Lock()
	_, dup := rc.seen[idemKey]
	rc.mu.Unlock()
	if dup {
		rc.logf("duplicate delivery ignored")
		w.WriteHeader(http.StatusOK)
		return
	}

	plain, err := decrypt(rc.ids, body)
	if err != nil {
		rc.logf("decryption failed")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	var delivery webhookDelivery
	if err := json.Unmarshal(plain, &delivery); err != nil {
		rc.logf("invalid delivery payload")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	if rc.onMessage != nil {
		if err := rc.onMessage(delivery); err != nil {
			rc.logf("delivery handler failed")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}

	rc.mu.Lock()
	if rc.seen == nil {
		rc.seen = make(map[string]struct{})
	}
	rc.seen[idemKey] = struct{}{}
	rc.mu.Unlock()

	// Log only the delivery id. Keep keys, addresses, and message content out of logs.
	if delivery.DeliveryID != "" {
		rc.logf("accepted delivery %q", delivery.DeliveryID)
	} else {
		rc.logf("accepted delivery")
	}
	w.WriteHeader(http.StatusOK)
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
		client:  &http.Client{Timeout: 10 * time.Second},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = ks.refresh(ctx)
	cancel()
	if err != nil {
		log.Fatalf("failed to fetch webhook signing keys: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/mailvault", &receiver{
		keys:   ks,
		ids:    ids,
		logger: log.New(os.Stdout, "", log.LstdFlags),
		seen:   make(map[string]struct{}),
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Println("webhook receiver listening")
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
