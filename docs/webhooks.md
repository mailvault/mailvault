# Receiving mail on an HTTP endpoint

MailVault can deliver inbound mail to an HTTPS endpoint you control instead
of — or as well as — forwarding it to another mailbox. The payload is
encrypted to your endpoint's public key before it leaves our server, and
signed with ours so you can tell it is really from us.

This guide is for the person writing the receiver.

---

## 1. What we retain, stated honestly

**The claim: the payload is encrypted to your endpoint's key before it leaves
us, and nothing is retained.**

That is the whole claim. It is worth being precise about what it does *not*
say, because the stronger version is the one you would rather hear and it
would not be true.

**We do not say "we cannot read your mail."** We can, in one bounded window,
and here is exactly why:

- Mail arrives over STARTTLS. TLS is decrypted inside our process, so the
  cleartext message exists in our address space before any MailVault code
  runs. There is no point earlier than that to move the encryption to.
- The anti-spam pipeline reads the plaintext by necessity. SPF only looks at
  the envelope and the connecting IP, but DKIM has to canonicalize the
  headers and hash the body, DMARC needs the header `From`, and we rewrite
  the byte stream to strip forged `Authentication-Results` fields. All three
  are load-bearing; none of them can work on ciphertext.

What *is* structural, and what we design and test for:

1. **Plaintext is never persisted.** Not to disk, not to a log line, not to a
   database column, not to a metric label, not to a second service. Webhook
   delivery stores no message. (An [inbox](inbox.md), a separate destination,
   does: ciphertext only, for a limited time, 7 days by default.)
2. **The plaintext window is bounded.** We encrypt at the first point the
   pipeline allows and drop the reference immediately.
3. **We keep no delivery history.** No copy of what we posted, no retry
   spool, no dead-letter queue.

A streaming variant — encrypting as the message arrives, so only the headers
are ever fully buffered in plaintext — is planned and not yet shipped.

---

## 2. What arrives

One `POST` per (recipient, endpoint) pair, per accepted message.

### Headers

| Header | Value |
|---|---|
| `Content-Type` | `application/octet-stream` when encrypted; otherwise `application/json` (json format) or `message/rfc822` (raw format) |
| `X-MailVault-Format` | `raw` or `json` — whichever the endpoint is configured for |
| `X-MailVault-Encryption` | `age` or `none` |
| `X-MailVault-Signature` | `t=<unix seconds>,k=<key id>,v1=<base64 Ed25519 signature>` |
| `X-MailVault-Idempotency-Key` | hex SHA-256 — **this is the field to deduplicate on** |
| `X-MailVault-Delivery` | a uuid for this attempt only — **never deduplicate on this** |
| `User-Agent` | `MailVault` |

The verification challenge (§5) carries no `X-MailVault-Idempotency-Key`:
there is no message to key on.

### Format `json`

The default, and what most receivers want. The **entire** object below is
serialized and then encrypted — including the subject, the sender and the
recipient. Nothing about the message travels in the clear alongside the
ciphertext.

```json
{
  "delivery_id":   "8f14e45f-ceea-167a-5a36-dedd4bea2543",
  "received_at":   "2026-09-11T12:00:00Z",
  "recipient":     "hi@example.com",
  "via_catch_all": false,
  "envelope": {
    "mail_from": "sender@corp.example",
    "helo":      "mail.corp.example",
    "remote_ip": "203.0.113.10"
  },
  "message": {
    "message_id": "<abc@corp.example>",
    "from":       [{"name": "A Sender", "address": "sender@corp.example"}],
    "to":         [{"name": "", "address": "hi@example.com"}],
    "cc":         [],
    "reply_to":   [],
    "subject":    "quarterly numbers",
    "date":       "Thu, 11 Sep 2026 12:00:00 +0000",
    "text_body":  "…",
    "html_body":  "…",
    "headers":    {"Subject": ["quarterly numbers"]},
    "attachments": [
      {"filename": "q3.pdf", "content_type": "application/pdf", "size": 1234, "content": "<base64>"}
    ]
  },
  "authentication": {
    "action": "accept",
    "spf":   {"result": "pass", "domain": "corp.example"},
    "dkim":  {"result": "pass", "domain": "corp.example", "selector": ""},
    "dmarc": {"result": "pass", "policy": "reject", "aligned": true}
  }
}
```

A message we could not fully parse is still delivered, with the fields we
could not fill left empty. Refusing to deliver because a sender was sloppy
would lose mail a human could read fine.

Two fields in `authentication` are worth reading carefully before you write
code against them:

- **`dkim.selector` is always the empty string.** The library we verify with
  does not expose the signature's `s=` value, so we have nothing truthful to
  put there. It is present so the shape stays stable if that ever changes;
  do not branch on it. `dkim.domain` carries the domain of the signature that
  actually verified, which is the field you want.
- **`dmarc.aligned` is SPF alignment OR DKIM alignment**, not both. That is
  what DMARC itself requires — one aligned, authenticated identifier is a
  pass — but if you need to know *which* one aligned, read `spf` and `dkim`
  rather than inferring it from this boolean.

### Format `raw`

The RFC822 bytes as they arrived, under the header fields this server adds
and **nothing else**:

```
Authentication-Results: mx.example.com; spf=pass ...     always, when the message was checked
X-MailVault-Action: quarantine                           only on a quarantined message
<the message, byte for byte>
```

`X-MailVault-Action: quarantine` is how this format says what
`authentication.action` says in `json`: the message was delivered and
[marked](verification.md#2-the-four-outcomes), and what to do about that is
yours to decide. It is there only for a quarantine. A message that was
accepted has no such field from us, and one that was rejected is never
posted. A field of that name is always ours: one that a message arrives
with is renamed `X-Original-MailVault-Action` before the message goes
anywhere, as a forged `Authentication-Results` naming this server is renamed
`X-Original-Authentication-Results`. It is part of the body, so it is covered
by the signature and encrypted with the rest; it is never an HTTP header.

Two kinds of malformed message are changed on the way in, so that what we
put above a message cannot be added to or imitated by it. A message whose
first line begins with a space or a tab is posted with a blank line before
it, as a body with no header: such a line would otherwise be read as the end
of our last field. And a bare CR or a bare LF in a header is made a CRLF,
because parsers disagree on whether those end a line, and a field that only
some of them see could not be renamed for all of them. A well-formed message
is not touched by either.

No `Received:` line is added — we are not relaying to another MTA, and a
`Received:` field recording a hop to an HTTP endpoint would be a lie in a
header that exists to be trusted.

Prepending header fields does not disturb the sender's DKIM signature, so
you can independently re-verify DKIM over what you receive. That is the
reason this format exists.

---

## 3. Verifying the signature

**Verify before you decrypt.** We sign the ciphertext, not the plaintext,
precisely so that a forged or corrupted body is rejected before it ever
touches your private key.

The signed bytes are:

```
<unix seconds>  "."  <the body exactly as posted>
```

The timestamp is *inside* the signature, which is what makes your replay
window meaningful: an attacker cannot replay a captured body with a fresh
`t=` and have it still verify.

Reject a signature whose `t` is more than **five minutes** away from now, in
either direction. A signature far in the future is no more acceptable than
one far in the past.

Fetch our public keys from, on the same host as your API base URL:

```
GET https://api.mailvault.sh/.well-known/mailvault-webhook-keys
```

```json
{"keys":[{"id":"1","alg":"ed25519","public_key":"<base64>"}]}
```

Unauthenticated — a public key is public. Match the `k=` from the signature
header against `id`. Cache the key set and refetch when you see a `k=` you
do not know; that is what makes key rotation invisible to you.

### A complete Go receiver

```go
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	keysURL   = "https://api.mailvault.sh/.well-known/mailvault-webhook-keys"
	tolerance = 5 * time.Minute
	maxBody   = 32 << 20 // refuse anything larger than we would ever be sent
)

type keySet struct {
	mu   sync.RWMutex
	keys map[string]ed25519.PublicKey
}

func (ks *keySet) get(id string) (ed25519.PublicKey, error) {
	ks.mu.RLock()
	k, ok := ks.keys[id]
	ks.mu.RUnlock()
	if ok {
		return k, nil
	}
	// An unknown key id means we are behind a rotation. Refetch once.
	if err := ks.refresh(); err != nil {
		return nil, err
	}
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	if k, ok := ks.keys[id]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("unknown signing key id %q", id)
}

func (ks *keySet) refresh() error {
	resp, err := http.Get(keysURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var doc struct {
		Keys []struct {
			ID        string `json:"id"`
			Alg       string `json:"alg"`
			PublicKey string `json:"public_key"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return err
	}

	next := make(map[string]ed25519.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Alg != "ed25519" {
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

// verify checks header against body. It returns nil only when the signature
// is well formed, verifies against the named key, and is inside tolerance.
func (ks *keySet) verify(header string, body []byte, now time.Time) error {
	var ts, keyID, sig string
	for _, part := range strings.Split(header, ",") {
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
	// Both directions: a signature from the future is no better than a stale
	// one. Do this before the (more expensive) signature check.
	if d := now.Sub(time.Unix(unix, 0)); d > tolerance || d < -tolerance {
		return errors.New("signature timestamp outside tolerance")
	}

	pub, err := ks.get(keyID)
	if err != nil {
		return err
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return errors.New("malformed signature")
	}

	signed := append([]byte(ts+"."), body...)
	if !ed25519.Verify(pub, signed, raw) {
		return errors.New("signature does not verify")
	}
	return nil
}

func main() {
	ks := &keySet{}
	if err := ks.refresh(); err != nil {
		panic(err)
	}

	http.HandleFunc("/mailvault", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable) // we will retry
			return
		}

		// Verify FIRST. Nothing below this line touches the private key.
		if err := ks.verify(r.Header.Get("X-MailVault-Signature"), body, time.Now()); err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		// Deduplicate on the idempotency key, never on X-MailVault-Delivery.
		key := r.Header.Get("X-MailVault-Idempotency-Key")
		if alreadySeen(key) {
			w.WriteHeader(http.StatusOK) // accepted; we already have it
			return
		}

		// Now, and only now, decrypt. See §4.
		if err := handle(key, body); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable) // defer, do not drop
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	_ = http.ListenAndServe(":8080", nil)
}
```

### A complete Node receiver

```js
import crypto from "node:crypto";
import express from "express";

const KEYS_URL = "https://api.mailvault.sh/.well-known/mailvault-webhook-keys";
const TOLERANCE_MS = 5 * 60 * 1000;

let keys = new Map();

async function refreshKeys() {
  const res = await fetch(KEYS_URL);
  const doc = await res.json();
  const next = new Map();
  for (const k of doc.keys ?? []) {
    if (k.alg !== "ed25519") continue;
    // Node wants SPKI DER; an Ed25519 SPKI is a fixed 12-byte prefix plus
    // the 32-byte raw key, so wrapping it is a concatenation.
    const der = Buffer.concat([
      Buffer.from("302a300506032b6570032100", "hex"),
      Buffer.from(k.public_key, "base64"),
    ]);
    next.set(k.id, crypto.createPublicKey({ key: der, format: "der", type: "spki" }));
  }
  keys = next;
}

async function keyFor(id) {
  if (keys.has(id)) return keys.get(id);
  await refreshKeys(); // unknown id: we are behind a rotation
  if (keys.has(id)) return keys.get(id);
  throw new Error(`unknown signing key id ${id}`);
}

async function verify(header, body, now = Date.now()) {
  const parts = Object.fromEntries(
    String(header ?? "")
      .split(",")
      .map((p) => {
        const i = p.indexOf("=");
        return i < 0 ? [] : [p.slice(0, i).trim(), p.slice(i + 1)];
      })
      .filter((e) => e.length === 2),
  );
  const { t, k, v1 } = parts;
  if (!t || !k || !v1) throw new Error("malformed signature header");

  const skew = now - Number(t) * 1000;
  // Both directions: a future-dated signature is no better than a stale one.
  if (!Number.isFinite(skew) || Math.abs(skew) > TOLERANCE_MS) {
    throw new Error("signature timestamp outside tolerance");
  }

  const pub = await keyFor(k);
  const signed = Buffer.concat([Buffer.from(`${t}.`), body]);
  if (!crypto.verify(null, signed, pub, Buffer.from(v1, "base64"))) {
    throw new Error("signature does not verify");
  }
}

const app = express();
// The body is binary when encrypted; take it raw and untouched. A body
// parser that re-serializes the payload breaks the signature.
app.use(express.raw({ type: "*/*", limit: "32mb" }));

app.post("/mailvault", async (req, res) => {
  try {
    // Verify FIRST. Nothing below this line touches the private key.
    await verify(req.get("x-mailvault-signature"), req.body);
  } catch {
    return res.sendStatus(403);
  }

  // Deduplicate on the idempotency key, never on x-mailvault-delivery.
  const key = req.get("x-mailvault-idempotency-key");
  if (await alreadySeen(key)) return res.sendStatus(200);

  try {
    await handle(key, req.body); // decrypt in here, see §4
  } catch {
    return res.sendStatus(503); // defer, do not drop
  }
  res.sendStatus(200);
});

await refreshKeys();
app.listen(8080);
```

Both verifiers compare the timestamp before the signature. That is
deliberate: it makes a flood of replayed captures cheap to reject.

---

## 4. Decrypting

We use [age](https://age-encryption.org), X25519 recipients only — the
`age1…` keys you already paste around. The body is binary age, not armored:
you are a program, and armoring costs 33% for nothing.

Generate an identity and give us the public half:

```console
$ age-keygen -o key.txt
Public key: age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p

$ mailvault endpoint add prod \
    --url https://hooks.example.com/mailvault \
    --key age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p
```

The private half never leaves your machine. We store only the recipient.

From the shell, once you have a body saved:

```console
$ age -d -i key.txt < body.age | jq .
```

In Go:

```go
import (
	"bytes"
	"io"

	"filippo.io/age"
)

// decrypt turns a posted body into the plaintext payload. Call it only
// after the signature has already verified (§3).
func decrypt(identityFile io.Reader, body []byte) ([]byte, error) {
	ids, err := age.ParseIdentities(identityFile)
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(bytes.NewReader(body), ids...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}
```

In Node, use [`age-encryption`](https://www.npmjs.com/package/age-encryption)
or shell out to the `age` binary; there is no built-in.

### Endpoints that cannot hold a key

`--no-encrypt` exists for receivers that genuinely cannot hold a private key.
It sets `X-MailVault-Encryption: none` and posts the payload in the clear.
It is still signed, but **signed is not private**: anything that can see the
request can read the mail. The CLI warns every time it shows such an
endpoint, and it must never be the default.

The API and the Go client hold to the same rule: `encrypt` has to be sent, on
`POST /v1/endpoints` and on `PATCH /v1/endpoints/{id}` alike. A body without
it is refused with `400 validation`, and so are the two that contradict
themselves: `"encrypt": true` with no `age_recipient`, and `"encrypt": false`
with one. Nothing is stored or changed by a refused request. In Go,
`AddEndpointInput.Encrypt` is a `*bool` for that reason: `new(true)` with a
key, `new(false)` to post in the clear, and a field left unset is an error
from the server, not an unencrypted endpoint.

---

## 5. Answering the verification challenge

An endpoint receives no mail until it has proved it wants mail. Without this,
`endpoint add --url https://victim.example/` would make MailVault a
mail-directed amplification tool aimed at any URL a customer can type.

When you add (or change the URL of) an endpoint, we immediately post this to
it:

```
POST https://hooks.example.com/mailvault
Content-Type: application/json
X-MailVault-Format: json
X-MailVault-Encryption: none
X-MailVault-Delivery: <uuid>
X-MailVault-Signature: t=…,k=…,v1=…

{"type":"endpoint.verify","token":"<token>","endpoint":"prod"}
```

It must reply `2xx` with the same token, and nothing else:

```json
{"token":"<token>"}
```

Then run:

```console
$ mailvault endpoint verify prod
```

A handshake that fails leaves the endpoint pending. The API answers
`422 endpoint_not_verified` (`CodeEndpointNotVerified` in the Go SDK) with a
message naming what went wrong; the CLI prints that message and exits 10. It
is not `verification_failed` (exit 8), which is a domain whose TXT record was
not found.

Notes that matter:

- **The challenge is never encrypted**, whatever the endpoint's `encrypt`
  setting: you have to be able to read it to answer it, and it contains
  nothing of yours.
- **It is signed**, with the same key and the same header a real delivery
  uses. Verify it with the same code path — that is the point of signing it.
- **Echo, not merely 200.** Any URL on the internet returns 200. Echoing the
  token proves you parsed *our* payload and chose to answer it, which is the
  only thing that distinguishes an endpoint from a bystander.
- Changing the URL resets the endpoint to pending and mints a new token.
  Changing the key or the format does not.
- **An answer approves only the URL that gave it.** If the URL is changed
  while a verification is still in flight, that verification is discarded:
  `endpoint verify` fails with a conflict (HTTP `409 conflict`, exit code 5)
  and the endpoint stays pending until the new URL answers its own challenge.
  Run `endpoint verify` again.

A one-line handler for it, wired into the Go receiver above:

```go
var challenge struct {
	Type     string `json:"type"`
	Token    string `json:"token"`
	Endpoint string `json:"endpoint"`
}
if json.Unmarshal(body, &challenge) == nil && challenge.Type == "endpoint.verify" {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": challenge.Token})
	return
}
```

Put it *after* signature verification, like everything else.

---

## 6. Duplicates

**You will receive the same message twice. Design for it.**

There is no queue behind these deliveries, on purpose. Delivery happens
inside the SMTP transaction, and a failure answers the sending server with a
`451`. That makes the sending MTA — a durable, battle-tested retry queue we
do not have to operate, monitor, or lose on a restart — retransmit the whole
message later.

So: if a message goes to two endpoints and the first succeeds while the
second fails, the transaction as a whole answers `451`, the sender
retransmits, and **the first endpoint receives it again**. The same happens
when an address both forwards and posts, and the relay leg fails, and when
the message was for several recipients and another recipient's delivery
failed: [delivery.md](delivery.md) has every case.

That tradeoff is deliberate. A duplicate is visible and recoverable; a
silently dropped message is neither.

**Deduplicate on `X-MailVault-Idempotency-Key`.** It is
`hex(SHA-256(recipient || message-as-received))`, hashed over the bytes
exactly as they arrived, before we prepend anything. A retransmitted `DATA`
is byte-identical, so the key is stable across sender retries, and it is
distinct per recipient.

It is best-effort: a sender that regenerates the message on each retry — a
new `Message-ID`, a new `Date` — defeats it, and there is nothing either of
us can do about that.

**Never deduplicate on `X-MailVault-Delivery`.** It is fresh on every
attempt, and exists only so you and we can correlate logs about one attempt.
Using it as an idempotency key means you deduplicate nothing at all, and you
will not find out until you are storing every duplicate.

---

## 7. What your status code means

| You reply | We do |
|---|---|
| `2xx` | Accepted. Nothing further. |
| `410 Gone` | **Permanent.** We stop, and the sender gets a bounce it can see. Use this when the endpoint is genuinely retired. |
| anything else | Temporary. The SMTP transaction answers `451` and the sending MTA retries. |
| timeout, connection error, TLS error | Temporary, same as above. |

Reply `2xx` as soon as you have durably accepted the payload; do your real
work afterwards. One POST is bounded by `WEBHOOK_TIMEOUT` (10 seconds by
default) and that time is spent inside the SMTP transaction, with the sending
server waiting on the other end.

There is no automatic disabling of a failing endpoint. Disabling stops mail
without telling anyone; a persistently failing endpoint keeps returning
`451` until the sending server gives up and bounces — which the *sender* can
see. Its health shows up in `mailvault endpoint list`.

**We do not follow redirects.** A `3xx` is a temporary failure. A redirect to
`169.254.169.254` is the classic way to defeat an egress check that only ran
against the original URL, so there is no version of this we can safely
follow.

Your URL is also re-screened on every delivery, not just when you add it:
DNS moves, and the check that matters runs against the address the socket is
actually connecting to.

---

## 8. Catch-alls

A catch-all address delivers to endpoints and [inboxes](inbox.md), never to a
mailbox:

```console
$ mailvault addr add @example.com --endpoint prod
```

It cannot forward to a mailbox. A catch-all accepts every local part anyone
invents, and relaying each of those onward is how a sending reputation gets
destroyed; posting them to your own service sends nothing out of our IPs.
The API refuses `destinations` on a catch-all with `400 validation`, and the
database refuses it too.

This is the shape most people actually want — every address on a domain
posted to one service — and it is worth calling out because it is also the
shape that turns a spam flood into a flood of POSTs. A catch-all accepts
every local part anyone tries, and a dictionary attack against your domain
becomes one POST per attempt.

The anti-spam pipeline is the only thing in between. **Turn
`VERIFY_REJECT_ON_POLICY` on wherever endpoints are used.** It is worth more
than its name suggests: it gates both reject rules, so with it off, a
published DMARC `p=reject` is only quarantined — and for endpoint delivery,
quarantine means "posted anyway, marked as quarantined in the payload". Configuring DNSBL
zones (`VERIFY_DNSBL_ZONES`) is the other lever.

---

## 9. Managing endpoints

```console
$ mailvault endpoint add <name> --url <url> [--key age1…] [--format json|raw] [--no-encrypt]
$ mailvault endpoint list
$ mailvault endpoint show <name>
$ mailvault endpoint verify <name>
$ mailvault endpoint update <name> [--url …] [--key …] [--format …]
$ mailvault endpoint rm <name>

$ mailvault addr add hi@example.com --endpoint prod
$ mailvault addr set hi@example.com --endpoint prod --endpoint audit
```

`endpoint update` changes what you name and keeps the rest, but the API
behind it replaces the whole configuration (`PATCH /v1/endpoints/{id}`). To
keep two edits made at the same time from undoing one another, every endpoint
carries a `version` that counts edits to its configuration; deliveries and
verification do not advance it. Send the version you read back in the `PATCH`
body and the edit is refused with `409 conflict`, writing nothing, if the
endpoint was edited in between. The CLI always does this, and exits 5: run the
command again. A `PATCH` without `version` replaces whatever is stored.

`--to` and `--endpoint` combine freely; an address needs at least one of
them. At most 3 endpoints per address.

`endpoint list` shows state (`pending` / `verified`), format, whether
encryption is on, and health — consecutive failures and the last error. The
last error is a status code or a transport error class, never a response
body: your server's response body is attacker-influenced and we do not store
it.

---

## 10. Checklist for a correct receiver

- [ ] Read the raw body. Do not let a framework re-serialize it before you
      verify — that breaks the signature.
- [ ] Verify the signature **before** decrypting, and before anything else
      touches the payload.
- [ ] Enforce the five-minute window, in both directions.
- [ ] Refetch the key set when you see an unknown `k=`.
- [ ] Deduplicate on `X-MailVault-Idempotency-Key`.
- [ ] Never deduplicate on `X-MailVault-Delivery`.
- [ ] Answer the `endpoint.verify` challenge by echoing the token.
- [ ] Return `2xx` fast; do the work afterwards.
- [ ] Return `410` only when the endpoint is genuinely retired for good.
- [ ] Keep the age private key off the box that faces the internet if you
      can; the signature check does not need it.

### Health after an edit

Changing the URL clears the previous destination’s success and failure
history. A delivery already in progress can finish, but its result only
updates health if the endpoint still has the version resolved for delivery.
This also applies when a URL changes and then changes back.

In a split deployment upgrade the API first. Until the SMTP process is
upgraded, its reports carry no version. The new API accepts them for
endpoints that have never been edited and ignores them for edited ones.
Delivery continues during the upgrade.
