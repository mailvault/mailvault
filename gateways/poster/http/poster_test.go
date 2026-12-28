package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	stdhttp "net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/mailvault/mailvault/domain/forward"
	poster "github.com/mailvault/mailvault/gateways/poster/http"
	"github.com/mailvault/mailvault/internal/egress"
	"github.com/mailvault/mailvault/internal/hookpayload"
	"github.com/mailvault/mailvault/internal/websign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rawMessage = "From: alice@sender.test\r\nSubject: hi\r\n\r\nthe secret body\r\n"

type capture struct {
	mu      sync.Mutex
	body    []byte
	headers stdhttp.Header
	calls   int
}

func (c *capture) handler(status int) stdhttp.HandlerFunc {
	return func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.body, c.headers, c.calls = b, r.Header.Clone(), c.calls+1
		c.mu.Unlock()
		w.WriteHeader(status)
	}
}

func newPoster(t *testing.T) (*poster.Poster, *websign.Signer) {
	t.Helper()
	g, err := egress.New(egress.Config{AllowInsecure: true, AllowPrivate: true, Timeout: 3 * time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	p, err := poster.New(poster.Config{
		Guard:    g,
		Signer:   s,
		MaxBytes: 26214400,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)
	return p, s
}

func testEnvelope() forward.PostEnvelope {
	return forward.PostEnvelope{
		MailFrom:          "bounce@sender.test",
		HeloDomain:        "mail.sender.test",
		RemoteIP:          "198.51.100.7",
		AuthResultsHeader: "Authentication-Results: mx.test; spf=pass\r\n",
		Auth:              hookpayload.Authentication{Action: "accept"},
		ReceivedAt:        time.Unix(1_800_000_000, 0).UTC(),
	}
}

func TestPost_EncryptsThePayloadToTheEndpointsKey(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)

	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	p, signer := newPoster(t)
	outcomes, err := p.Post(context.Background(), []forward.PostTarget{{
		Endpoint: forward.Endpoint{
			ID: "ep-1", URL: srv.URL, AgeRecipient: id.Recipient().String(),
			Encrypt: true, Format: hookpayload.FormatRaw,
		},
		Recipient: "hi@example.com",
		AddressID: "addr-1",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)
	require.Len(t, outcomes, 1)
	assert.NoError(t, outcomes[0].Err)

	// The posted body must not contain the plaintext.
	assert.False(t, bytes.Contains(c.body, []byte("the secret body")),
		"plaintext reached the endpoint")

	// And it must decrypt to the raw message with the auth header prepended.
	r, err := age.Decrypt(bytes.NewReader(c.body), id)
	require.NoError(t, err)
	plain, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "Authentication-Results: mx.test; spf=pass\r\n"+rawMessage, string(plain))

	assert.Equal(t, "application/octet-stream", c.headers.Get("Content-Type"))
	assert.Equal(t, "age", c.headers.Get("X-MailVault-Encryption"))
	assert.Equal(t, "raw", c.headers.Get("X-MailVault-Format"))
	assert.NotEmpty(t, c.headers.Get("X-MailVault-Delivery"))

	// The signature is over the ciphertext, so it verifies before decryption.
	err = websign.Verify(c.headers.Get("X-MailVault-Signature"), c.body,
		signer.PublicKeyBase64(), time.Now(), 5*time.Minute)
	assert.NoError(t, err)
}

func TestPost_IdempotencyKeyIsStableAcrossRetries(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	p, _ := newPoster(t)
	target := forward.PostTarget{
		Endpoint: forward.Endpoint{
			ID: "ep-1", URL: srv.URL, AgeRecipient: id.Recipient().String(),
			Encrypt: true, Format: hookpayload.FormatJSON,
		},
		Recipient: "hi@example.com",
	}

	_, err = p.Post(context.Background(), []forward.PostTarget{target}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)
	first := c.headers.Get("X-MailVault-Idempotency-Key")

	_, err = p.Post(context.Background(), []forward.PostTarget{target}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	assert.Equal(t, first, c.headers.Get("X-MailVault-Idempotency-Key"))
	assert.NotEmpty(t, first)
	// The delivery id, by contrast, is fresh per attempt and must never be
	// used for deduplication.
	assert.Equal(t, 2, c.calls)
}

func TestPost_UnencryptedModeSendsPlaintextWithTheRightHeaders(t *testing.T) {
	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	p, _ := newPoster(t)
	_, err := p.Post(context.Background(), []forward.PostTarget{{
		Endpoint:  forward.Endpoint{ID: "ep-1", URL: srv.URL, Encrypt: false, Format: hookpayload.FormatJSON},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	assert.Equal(t, "none", c.headers.Get("X-MailVault-Encryption"))
	assert.Equal(t, "application/json", c.headers.Get("Content-Type"))
	assert.True(t, json.Valid(c.body))
}

// A message the pipeline quarantined is posted like any other, and the
// receiver is told, in whichever format it asked for: json in
// authentication.action, raw in a header field at the top of the message.
// Never in an HTTP header, which is neither signed nor encrypted.
func TestPost_TellsTheReceiverOfAQuarantineInEitherFormat(t *testing.T) {
	post := func(t *testing.T, format, action string) *capture {
		t.Helper()
		c := &capture{}
		srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
		t.Cleanup(srv.Close)
		env := testEnvelope()
		env.Auth.Action = action

		p, _ := newPoster(t)
		_, err := p.Post(context.Background(), []forward.PostTarget{{
			Endpoint:  forward.Endpoint{ID: "ep-1", URL: srv.URL, Encrypt: false, Format: format},
			Recipient: "hi@example.com",
		}}, []byte(rawMessage), env)
		require.NoError(t, err)
		return c
	}

	t.Run("json", func(t *testing.T) {
		c := post(t, hookpayload.FormatJSON, hookpayload.ActionQuarantine)

		var got struct {
			Authentication struct{ Action string }
		}
		require.NoError(t, json.Unmarshal(c.body, &got))
		assert.Equal(t, "quarantine", got.Authentication.Action)
		assert.Empty(t, c.headers.Get("X-MailVault-Action"))
	})

	t.Run("raw", func(t *testing.T) {
		c := post(t, hookpayload.FormatRaw, hookpayload.ActionQuarantine)

		assert.Equal(t, testEnvelope().AuthResultsHeader+"X-MailVault-Action: quarantine\r\n"+rawMessage, string(c.body))
		assert.Empty(t, c.headers.Get("X-MailVault-Action"), "the mark is in the signed body, not beside it")
	})

	t.Run("raw, accepted", func(t *testing.T) {
		c := post(t, hookpayload.FormatRaw, "accept")

		assert.Equal(t, testEnvelope().AuthResultsHeader+rawMessage, string(c.body))
	})
}

func TestPost_MapsStatusesToPermanentAndTemporary(t *testing.T) {
	tests := []struct {
		status    int
		wantErr   bool
		permanent bool
	}{
		{stdhttp.StatusOK, false, false},
		{stdhttp.StatusNoContent, false, false},
		{stdhttp.StatusAccepted, false, false},
		{stdhttp.StatusGone, true, true},
		{stdhttp.StatusBadRequest, true, false},
		{stdhttp.StatusTooManyRequests, true, false},
		{stdhttp.StatusInternalServerError, true, false},
		{stdhttp.StatusBadGateway, true, false},
	}
	for _, tc := range tests {
		t.Run(stdhttp.StatusText(tc.status), func(t *testing.T) {
			c := &capture{}
			srv := httptest.NewServer(c.handler(tc.status))
			defer srv.Close()

			p, _ := newPoster(t)
			out, err := p.Post(context.Background(), []forward.PostTarget{{
				Endpoint:  forward.Endpoint{ID: "ep-1", URL: srv.URL, Encrypt: false, Format: hookpayload.FormatJSON},
				Recipient: "hi@example.com",
			}}, []byte(rawMessage), testEnvelope())
			require.NoError(t, err)
			require.Len(t, out, 1)

			if !tc.wantErr {
				assert.NoError(t, out[0].Err)
				return
			}
			var pe *forward.PostError
			require.ErrorAs(t, out[0].Err, &pe)
			assert.Equal(t, tc.status, pe.Status)
			assert.Equal(t, tc.permanent, pe.Permanent)
		})
	}
}

func TestPost_TransportFailureIsTemporary(t *testing.T) {
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) {}))
	url := srv.URL
	srv.Close() // nothing is listening now

	p, _ := newPoster(t)
	out, err := p.Post(context.Background(), []forward.PostTarget{{
		Endpoint:  forward.Endpoint{ID: "ep-1", URL: url, Encrypt: false, Format: hookpayload.FormatJSON},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)
	require.Len(t, out, 1)

	var pe *forward.PostError
	require.ErrorAs(t, out[0].Err, &pe)
	assert.Equal(t, 0, pe.Status)
	assert.False(t, pe.Permanent)
}

func TestPost_OversizePayloadIsPermanent(t *testing.T) {
	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	g, err := egress.New(egress.Config{AllowInsecure: true, AllowPrivate: true, Timeout: 3 * time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	p, err := poster.New(poster.Config{
		Guard: g, Signer: s, MaxBytes: 10, // absurdly small
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)

	out, err := p.Post(context.Background(), []forward.PostTarget{{
		Endpoint:  forward.Endpoint{ID: "ep-1", URL: srv.URL, Encrypt: false, Format: hookpayload.FormatJSON},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	var pe *forward.PostError
	require.ErrorAs(t, out[0].Err, &pe)
	assert.True(t, pe.Permanent, "an oversize payload bounces rather than retrying forever")
	assert.Zero(t, c.calls, "nothing is posted when the body is refused")
}

func TestPost_EachTargetGetsItsOwnOutcome(t *testing.T) {
	ok := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusOK)
	}))
	defer ok.Close()
	bad := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusInternalServerError)
	}))
	defer bad.Close()

	p, _ := newPoster(t)
	out, err := p.Post(context.Background(), []forward.PostTarget{
		{Endpoint: forward.Endpoint{ID: "ok", URL: ok.URL, Format: hookpayload.FormatJSON}, Recipient: "a@example.com"},
		{Endpoint: forward.Endpoint{ID: "bad", URL: bad.URL, Format: hookpayload.FormatJSON}, Recipient: "b@example.com"},
	}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)
	require.Len(t, out, 2)

	assert.Equal(t, "ok", out[0].EndpointID)
	assert.NoError(t, out[0].Err)
	assert.Equal(t, "bad", out[1].EndpointID)
	assert.Error(t, out[1].Err)
}

func TestPost_URLScreening(t *testing.T) {
	p, _ := newPoster(t)
	expired, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer cancel()
	canceled, stop := context.WithCancel(t.Context())
	stop()
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		url       string
		permanent bool
	}{
		{"lookup deadline", expired, "https://hook.example.test/", false},
		{"lookup canceled", canceled, "https://hook.example.test/", false},
		{"invalid URL", t.Context(), "https://%zz", true},
		{"invalid scheme", t.Context(), "ftp://example.test/", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := forward.PostTarget{Endpoint: forward.Endpoint{ID: "ep", URL: tc.url}}
			out, err := p.Post(tc.ctx, []forward.PostTarget{target}, []byte(rawMessage), testEnvelope())
			require.NoError(t, err)
			require.Len(t, out, 1)
			var pe *forward.PostError
			require.ErrorAs(t, out[0].Err, &pe)
			assert.Equal(t, tc.permanent, pe.Permanent)
			assert.NotContains(t, pe.Reason, "example.test")
		})
	}
}

func TestPost_RefusesABlockedURLWithoutContactingIt(t *testing.T) {
	// A strict guard, and a loopback URL that must never be dialled.
	g, err := egress.New(egress.Config{Timeout: time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	p, err := poster.New(poster.Config{Guard: g, Signer: s, MaxBytes: 26214400,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)

	out, err := p.Post(context.Background(), []forward.PostTarget{{
		Endpoint:  forward.Endpoint{ID: "ep-1", URL: "https://169.254.169.254/hook", Format: hookpayload.FormatJSON},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	var pe *forward.PostError
	require.ErrorAs(t, out[0].Err, &pe)
	assert.True(t, pe.Permanent, "an endpoint pointed at a blocked address will not become reachable")
}

func TestChallenge_SucceedsOnlyWhenTheTokenIsEchoed(t *testing.T) {
	const token = "abc123"

	tests := []struct {
		name    string
		handler stdhttp.HandlerFunc
		wantErr bool
	}{
		{"echoes the token", func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			var in struct {
				Type, Token, Endpoint string
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"token": in.Token})
		}, false},
		{"200 with no body", func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
			w.WriteHeader(stdhttp.StatusOK)
		}, true},
		{"200 with the wrong token", func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "wrong"})
		}, true},
		{"404", func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
			w.WriteHeader(stdhttp.StatusNotFound)
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			p, _ := newPoster(t)
			err := p.Challenge(context.Background(), srv.URL, token, "prod")
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestChallenge_IsSignedAndUnencrypted(t *testing.T) {
	c := &capture{}
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.body, c.headers = b, r.Header.Clone()
		c.mu.Unlock()
		var in struct{ Token string }
		_ = json.Unmarshal(b, &in)
		_ = json.NewEncoder(w).Encode(map[string]string{"token": in.Token})
	}))
	defer srv.Close()

	p, signer := newPoster(t)
	require.NoError(t, p.Challenge(context.Background(), srv.URL, "tok", "prod"))

	assert.Equal(t, "none", c.headers.Get("X-MailVault-Encryption"))
	assert.Equal(t, "json", c.headers.Get("X-MailVault-Format"))
	assert.Empty(t, c.headers.Get("X-MailVault-Idempotency-Key"),
		"there is no message to key on")

	// A receiver must be able to verify the challenge with the same code it
	// will use for mail; that is the point of signing it.
	assert.NoError(t, websign.Verify(c.headers.Get("X-MailVault-Signature"), c.body,
		signer.PublicKeyBase64(), time.Now(), 5*time.Minute))

	var in struct{ Type, Token, Endpoint string }
	require.NoError(t, json.Unmarshal(c.body, &in))
	assert.Equal(t, "endpoint.verify", in.Type)
	assert.Equal(t, "tok", in.Token)
	assert.Equal(t, "prod", in.Endpoint)
}

func TestPost_LeaksNoPlaintextIntoLogs(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)

	// An endpoint that fails, because the failure paths are where a
	// well-meaning "include the payload for debugging" creeps in.
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusInternalServerError)
	}))
	defer srv.Close()

	var logs bytes.Buffer
	g, err := egress.New(egress.Config{AllowInsecure: true, AllowPrivate: true, Timeout: 3 * time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	p, err := poster.New(poster.Config{
		Guard: g, Signer: s, MaxBytes: 26214400,
		Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	require.NoError(t, err)

	_, err = p.Post(context.Background(), []forward.PostTarget{{
		Endpoint: forward.Endpoint{
			ID: "ep-1", URL: srv.URL, AgeRecipient: id.Recipient().String(),
			Encrypt: true, Format: hookpayload.FormatJSON,
		},
		Recipient: "hi@example.com",
		AddressID: "addr-1",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	got := logs.String()
	require.NotEmpty(t, got, "the failure path must log something, or this test proves nothing")

	// Nothing from the message, and nothing identifying who it was for.
	for _, forbidden := range []string{
		"the secret body", "alice@sender.test", "hi@example.com",
		"bounce@sender.test", "198.51.100.7", "Subject: hi", srv.URL,
	} {
		assert.NotContains(t, got, forbidden, "leaked %q into logs", forbidden)
	}
	// What it MAY log: the endpoint id and the status.
	assert.Contains(t, got, "ep-1")
}

func TestPost_WritesNothingAnywhere(t *testing.T) {
	// The Recorder is the only write path a delivery has, and it may carry
	// an endpoint id, version, a boolean and a short reason — never message content.
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusInternalServerError)
	}))
	defer srv.Close()

	rec := &recordingRecorder{}
	g, err := egress.New(egress.Config{AllowInsecure: true, AllowPrivate: true, Timeout: 3 * time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	p, err := poster.New(poster.Config{
		Guard: g, Signer: s, MaxBytes: 26214400, Recorder: rec,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)

	_, err = p.Post(context.Background(), []forward.PostTarget{{
		Endpoint: forward.Endpoint{
			ID: "ep-1", Version: 7, URL: srv.URL, AgeRecipient: id.Recipient().String(),
			Encrypt: true, Format: hookpayload.FormatJSON,
		},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	require.Len(t, rec.calls, 1)
	assert.Equal(t, "ep-1", rec.calls[0].endpointID)
	assert.False(t, rec.calls[0].ok)
	assert.Equal(t, int64(7), rec.calls[0].version)
	assert.NotContains(t, rec.calls[0].reason, "the secret body")
	assert.NotContains(t, rec.calls[0].reason, "hi@example.com")
}

func TestPost_RecordsExactlyOncePerDeliveryOnSuccess(t *testing.T) {
	// The mutation this guards against is a duplicated or missing record
	// call: a success must record exactly once too, not only a failure.
	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	rec := &recordingRecorder{}
	g, err := egress.New(egress.Config{AllowInsecure: true, AllowPrivate: true, Timeout: 3 * time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	p, err := poster.New(poster.Config{
		Guard: g, Signer: s, MaxBytes: 26214400, Recorder: rec,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)

	_, err = p.Post(context.Background(), []forward.PostTarget{{
		Endpoint:  forward.Endpoint{ID: "ep-1", URL: srv.URL, Format: hookpayload.FormatJSON},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)

	require.Len(t, rec.calls, 1)
	assert.True(t, rec.calls[0].ok)
}

func TestPost_NilRecorderIsLegal(t *testing.T) {
	// A nil Recorder means "health is not tracked" and must never fail or
	// change a delivery outcome.
	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	p, _ := newPoster(t) // built with no Recorder set
	out, err := p.Post(context.Background(), []forward.PostTarget{{
		Endpoint:  forward.Endpoint{ID: "ep-1", URL: srv.URL, Format: hookpayload.FormatJSON},
		Recipient: "hi@example.com",
	}}, []byte(rawMessage), testEnvelope())
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.NoError(t, out[0].Err)
}

type recordedOutcome struct {
	version    int64
	endpointID string
	ok         bool
	reason     string
}

type recordingRecorder struct {
	mu    sync.Mutex
	calls []recordedOutcome
}

func (r *recordingRecorder) RecordOutcome(_ context.Context, endpointID string, version int64, ok bool, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, recordedOutcome{version, endpointID, ok, reason})
	return nil
}

// The body is signed in the buffer it was written into, a different way for
// each of the four kinds of endpoint. Whichever it was, the receiver's check
// is the same: the header verifies against the body as posted, and the body
// is the payload and nothing else.
func TestPost_TheSignatureVerifiesForEveryFormatAndEncryption(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)

	for _, format := range []string{hookpayload.FormatRaw, hookpayload.FormatJSON} {
		for _, encrypt := range []bool{false, true} {
			name := format + ", plain"
			if encrypt {
				name = format + ", encrypted"
			}
			t.Run(name, func(t *testing.T) {
				c := &capture{}
				srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
				defer srv.Close()

				p, signer := newPoster(t)
				ep := forward.Endpoint{ID: "ep-1", URL: srv.URL, Encrypt: encrypt, Format: format}
				if encrypt {
					ep.AgeRecipient = id.Recipient().String()
				}
				out, err := p.Post(context.Background(), []forward.PostTarget{{
					Endpoint: ep, Recipient: "hi@example.com",
				}}, []byte(rawMessage), testEnvelope())
				require.NoError(t, err)
				require.NoError(t, out[0].Err)

				assert.NoError(t, websign.Verify(c.headers.Get("X-MailVault-Signature"), c.body,
					signer.PublicKeyBase64(), time.Now(), 5*time.Minute))

				plain := c.body
				if encrypt {
					r, err := age.Decrypt(bytes.NewReader(c.body), id)
					require.NoError(t, err, "the body is not an age file from its first byte")
					plain, err = io.ReadAll(r)
					require.NoError(t, err)
				}
				if format == hookpayload.FormatRaw {
					assert.Equal(t, testEnvelope().AuthResultsHeader+rawMessage, string(plain))
				} else {
					assert.True(t, json.Valid(plain), "the body is not the JSON payload: %q", plain)
				}
			})
		}
	}
}

// The limit is on the body as posted. A payload that fits before it is
// encrypted and not after is refused as one that never fitted is.
func TestPost_APayloadThatOnlyEncryptionPutsOverTheLimitIsPermanent(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	c := &capture{}
	srv := httptest.NewServer(c.handler(stdhttp.StatusOK))
	defer srv.Close()

	g, err := egress.New(egress.Config{AllowInsecure: true, AllowPrivate: true, Timeout: 3 * time.Second})
	require.NoError(t, err)
	s, err := websign.NewSigner("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "test-key")
	require.NoError(t, err)
	plain := len(testEnvelope().AuthResultsHeader) + len(rawMessage)
	p, err := poster.New(poster.Config{
		Guard: g, Signer: s, MaxBytes: int64(plain) + 10,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)

	post := func(encrypt bool) error {
		out, err := p.Post(context.Background(), []forward.PostTarget{{
			Endpoint: forward.Endpoint{
				ID: "ep-1", URL: srv.URL, Format: hookpayload.FormatRaw,
				Encrypt: encrypt, AgeRecipient: id.Recipient().String(),
			},
			Recipient: "hi@example.com",
		}}, []byte(rawMessage), testEnvelope())
		require.NoError(t, err)
		return out[0].Err
	}

	require.NoError(t, post(false), "the plaintext is within the limit")
	require.Equal(t, 1, c.calls)

	var pe *forward.PostError
	require.ErrorAs(t, post(true), &pe)
	assert.True(t, pe.Permanent)
	assert.Equal(t, 1, c.calls, "nothing is posted when the body is refused")
}
