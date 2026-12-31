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
	sign    func(body []byte, ts time.Time) string
	encrypt func(plain []byte) []byte
	rotate  func()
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

	keysSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyFetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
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
	ks := &keySet{keysURL: keysSrv.URL, client: keysSrv.Client()}
	if err := ks.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	rc := &receiver{
		keys:   ks,
		ids:    []age.Identity{id},
		now:    func() time.Time { return now },
		logger: log.New(&buf, "", 0),
		seen:   make(map[string]struct{}),
	}

	return &testHarness{
		rc:      rc,
		logs:    &buf,
		fetches: &keyFetches,
		privKey: id.String(),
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
	}
}

func TestReceiver_VerificationChallenge(t *testing.T) {
	now := time.Unix(1700000000, 0)
	h := newTestHarness(t, now)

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
