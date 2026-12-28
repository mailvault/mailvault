# Receiving mail in an encrypted inbox

An inbox is a third place an address can deliver to, next to a mailbox it
forwards to and an [HTTP endpoint](webhooks.md). Mail delivered to an inbox is
encrypted to the inbox's public key and kept for a limited time. You read it
through the API and decrypt it on your own machine with the `mailvault` CLI.

This guide is for whoever reads an inbox, and for whoever runs the server.

---

## 1. What we retain, stated honestly

**The claim: mail in an inbox is stored encrypted to a key only you hold; we
cannot decrypt what we store.**

The claim is about what is stored. Mail arrives over STARTTLS and is decrypted
inside the server's process, and the SPF, DKIM and DMARC checks read it before
it is encrypted. That window is the same one [webhook delivery](webhooks.md)
has.

*Nothing is retained* is true of forwarding and webhooks only. An inbox does
retain mail: as ciphertext, until you delete it or until it is older than the
server's retention (`INBOX_RETENTION`, 7 days by default).

Each stored message has these fields in the clear beside the ciphertext:

| Stored | Why it is not inside the ciphertext |
|---|---|
| the inbox it belongs to | ownership and quota |
| its sequence number | ordering, and where a reader resumes |
| the envelope recipient (`RCPT TO`, lowercased) | so a reader can wait for mail to one address |
| when it was received | ordering, retention |
| the ciphertext's size | quota |
| a SHA-256 over recipient and message bytes | storing a sender's retransmission only once |

The sender, the subject, the bodies and the authentication verdict are inside
the ciphertext.

The hash lets someone with access to the database confirm a guess only if they
already have the whole message, byte for byte. It does not reveal content to
anyone who does not.

The inbox itself is stored as its name, its public key, its owner and the
sequence number the next message will take. The local part of a recipient is
never written to a log.

**Backups.** A server whose database backups do not exclude inbox mail
(`pg_dump --exclude-table-data=inbox_messages`) keeps inbox mail, including mail since deleted, for as long as its
backups live (§8).

---

## 2. Setting up

```bash
mailvault domain add example.com      # then publish the records it prints, and the MX record
mailvault domain verify example.com
mailvault inbox add main              # makes a key here, uploads the public half
mailvault addr add @example.com --inbox main
```

The catch-all above accepts any address of the domain, so there is nothing to
register per address. A catch-all may deliver to an inbox or an endpoint, and
never to a mailbox. A single address takes an inbox the same way:

```bash
mailvault addr add any-name@example.com --inbox main
mailvault addr set any-name@example.com --inbox main    # an existing address
mailvault addr set any-name@example.com --no-inbox      # detach
```

An address has at most one inbox. It may also have destinations and endpoints;
each gets the message.

Other management commands:

```bash
mailvault inbox list
mailvault inbox show main
mailvault inbox rm main               # asks first; --force to skip
```

An inbox name is 1-64 characters of letters, digits, `-` and `_`, unique within
your account. Wherever a command takes `<name|id>`, either works.

`inbox rm` deletes the inbox and its mail on the server and detaches it from
every address. The local key file stays where it is. An address left with no
destination, endpoint or inbox is deferred with `451` (§6).

---

## 3. Reading

```bash
SINCE=$(mailvault inbox cursor main)
# ... something sends mail to any-name@example.com ...
mailvault inbox wait main --to any-name@example.com --since "$SINCE" --wait 2m --output json
```

| Command | What it does | Needs the key |
|---|---|---|
| `mailvault inbox cursor <name\|id>` | prints the highest sequence number the inbox has given out, `0` for a new inbox | no |
| `mailvault inbox wait <name\|id>` | waits for a message, decrypts and prints it | yes |
| `mailvault inbox messages <name\|id>` | lists messages, oldest first: sequence number, recipient, time, size | no |
| `mailvault inbox read <name\|id> <seq>` | decrypts and prints one message | yes |
| `mailvault inbox drop <name\|id> <seq>` | deletes one message | no |

Sequence numbers only increase within an inbox and are never reused. They have
gaps: a deleted or expired message leaves one. Take the cursor **before**
causing mail to be sent, and the wait can neither return an older message nor
miss one that arrives before it starts.

### `inbox wait`

| Flag | Default | Meaning |
|---|---|---|
| `--to` | any | only a message received for this address |
| `--since` | `0` | only a message after this sequence number |
| `--wait` | `2m` | how long to wait in all; `0` checks once |
| `--consume` | off | delete the message once it is printed |
| `--identity` | see §5 | read the secret key from this file |

It prints the first message that matches. With the default `--since 0` that is
the oldest one the inbox still holds.

`--wait` is the whole wait. It is rounded up to whole seconds per request, so
it can overrun by up to a second. The root `--timeout` flag is something else:
the timeout of one API request.

`--consume` is the alternative to tracking a cursor, for a single reader per
inbox. If the message is printed but cannot be deleted, the command says so and
exits non-zero.

### `inbox messages`

`--to`, `--since` and `--limit` narrow the list. The server returns 20 messages
unless asked for more, and at most 100. With `--output json` it prints
`{"messages": [...], "cursor": N}`; pass `cursor` as the next `--since`.

An empty `--to`, as from an unset shell variable, is a usage error on both
`wait` and `messages`.

### Exit codes

| Code | Meaning here |
|---|---|
| `0` | success |
| `7` | retryable: network or server error, or the server refused with `429` (too many concurrent waits) for the whole of `--wait` |
| `9` | nothing arrived before `--wait` passed |

The other codes are the CLI's usual ones (see [cli.md](cli.md#scripting)):
`2` includes a missing or unusable key file, and `1` includes a key that does
not belong to the inbox.

---

## 4. The message

`inbox read` and `inbox wait` print the decrypted payload. With `--output json`
it is the object described in [webhooks.md §2, format `json`](webhooks.md#format-json),
with two fields added at the top level:

| Field | Value |
|---|---|
| `seq` | the message's sequence number |
| `inbox` | the inbox's name |

A message the anti-spam pipeline quarantined is delivered too, and says so in
`authentication.action`.

In text mode:

```
recipient: any-name@example.com
from:      A Sender <sender@example.com>
subject:   Hello
date:      Thu, 11 Sep 2026 12:00:00 +0000

The text body.
```

The HTML body and attachments are only in the JSON form. All of these values are
chosen by the sender, so text mode shows control characters escaped (`\x1b`,
`\n` and so on). JSON output is not altered.

---

## 5. Keys

`mailvault inbox add <name>` generates an age X25519 key on your machine and
writes it, mode `0600`, to `inboxes/<name>.key` beside the config file
(`~/.config/mailvault/inboxes/main.key` by default). Only the public half is
sent. The file is written before the inbox is created. If a key file for that
name already exists it is used as it is and never overwritten. If `inbox add`
fails after writing a new key file, the file is kept and the command says where
it is.

**Back the key up. If it is lost, the stored mail cannot be read by anyone.**

To use a key made elsewhere, register its public half. No file is written:

```bash
mailvault inbox add main --recipient age1...
```

`--recipient` accepts only an age X25519 public key (`age1…`). Anything else,
including a secret key or the path of a key file, is refused before any request
is made.

`inbox read` and `inbox wait` take the secret key from the first of these that
is given:

1. `--identity <file>`
2. `MAILVAULT_INBOX_IDENTITY`, which holds the `AGE-SECRET-KEY-1…` string
   itself, not a path
3. the inbox's key file

A source that is given but unusable is an error; the next one is not tried. A
key file readable by group or others is refused. Both commands check that the
key matches the inbox's public key before they request any message, and fail at
once if it does not.

The key file is a standard age identity file, so `age` opens the stored
ciphertext without MailVault's CLI:

```bash
curl -s -H "Authorization: Bearer $API_KEY" \
  "https://mail.example.com/v1/inboxes/$INBOX_ID/messages/$SEQ" \
  | jq -r .ciphertext | base64 -d \
  | age -d -i ~/.config/mailvault/inboxes/main.key
```

An inbox's key cannot be changed.

---

## 6. Limits and what the sender sees

The defaults are the server's and its operator can change them (§8).

| Case | What the sender sees |
|---|---|
| stored, or already stored | `250` |
| the inbox holds 1000 messages or 100 MiB | `451`; it retries |
| the message is over the per-message limit, 5 MiB | `554`; a bounce |
| the message could not be stored for now (database or API unreachable, inbox just deleted) | `451`; it retries |
| the address has nowhere to deliver to | `451` at `RCPT TO`, for that recipient alone |

- **A full inbox never evicts.** Older mail is not removed to make room. New
  mail is deferred until messages are deleted or expire.
- **The size limit is on the stored, encrypted message.** That is the JSON
  payload, with attachments in base64, so it is larger than the raw message.
  A message whose payload is already over the limit is refused before it is
  encrypted. `SMTP_MAX_MESSAGE_BYTES` applies first, with `552`.
- **One reply covers the whole message.** A full or oversize inbox defers or
  refuses the transaction, including its other recipients.
- **Retransmissions are stored once, best-effort.** A sender that retries with
  the same bytes to the same recipient adds nothing while the first copy is
  still stored. A sender that regenerates the message on retry defeats this.
  The same holds for any message identical byte for byte to a stored one for the
  same recipient, such as one test message sent twice: it is accepted with `250`
  and not stored again. It gets no new sequence number, so a reader waiting from
  a cursor sees nothing new. Once the stored copy is deleted or has expired, the
  same bytes are stored again, as a new message.
- **One copy per address and transaction.** Mail addressed to several local
  parts of one catch-all in a single SMTP transaction is stored once, under the
  first recipient. A reader waiting with `--to` for the second does not see it.
  Catch-all webhooks behave the same way.
- **Retention.** A message older than the retention, 7 days by default, is
  deleted. The job runs every 5 minutes, so a message can outlive the retention
  by that much. There is no trash.
- **Nowhere to deliver.** An address whose inbox was deleted and that has no
  other sink, or whose only endpoint is not yet verified, is deferred with
  `451` until it has somewhere to deliver to. This applies to forwarding and
  webhooks too.

An account may own 10 inboxes and hold 20 waits open at once.

---

## 7. API

All routes under `/v1` take `Authorization: Bearer <api key>` and see only your
own inboxes. Another account's inbox is `404`.

| Route | Success |
|---|---|
| `POST /v1/inboxes` with `{"name", "age_recipient"}` | `201`, the inbox |
| `GET /v1/inboxes` | `200`, an array of inboxes, by name |
| `GET /v1/inboxes/{id}` | `200`, the inbox |
| `DELETE /v1/inboxes/{id}` | `204`; deletes its mail |
| `GET /v1/inboxes/{id}/messages` | `200`, `{"messages": [...], "cursor": N}` |
| `GET /v1/inboxes/{id}/messages/{seq}` | `200`, one message with its ciphertext |
| `DELETE /v1/inboxes/{id}/messages/{seq}` | `204` |

An inbox:

```json
{
  "id": "…",
  "name": "main",
  "age_recipient": "age1…",
  "last_seq": 42,
  "messages": 3,
  "bytes": 12345,
  "created_at": "2026-12-22T12:00:00Z",
  "updated_at": "2026-12-22T12:00:00Z"
}
```

`last_seq` is what `inbox cursor` prints. `messages` and `bytes` are what the
inbox holds now.

A message in a list is `seq`, `recipient`, `received_at` and `size` (bytes of
ciphertext). Fetching one adds `ciphertext`: a binary age file in standard
base64. A list never carries it.

### Listing and waiting

| Query parameter | Default | Meaning |
|---|---|---|
| `since` | `0` | only messages with a higher `seq`, ascending |
| `to` | any | only this recipient |
| `limit` | `20` | at least 1; values above 100 are treated as 100 |
| `wait` | `0` | whole seconds to hold the request when nothing matches |

`cursor` is the highest `seq` returned, or `since` when nothing matched. Passing
it back as `since` resumes without loss or repetition.

A held request returns when a matching message is stored, or after `wait` with
an empty list and `200`. A `wait` above the server's maximum (30 seconds by
default) is shortened to it, so a client that wants longer asks again. A request
may also come back empty early when the server is shutting down.

### Errors

Errors are `{"error": "<code>", "message": "..."}`.

| Status | Code | When |
|---|---|---|
| 400 | `validation` | bad name or `age_recipient`; the account has as many inboxes as it may; a malformed query string or an undecodable `since`, `limit`, `wait` or `to`; a body with unknown fields |
| 401 | `unauthorized` | missing or refused API key |
| 404 | `not_found` | no such inbox or message |
| 409 | `conflict` | an inbox with that name already exists |
| 429 | `too_many_requests` | too many waits held at once |
| 500 | `internal` | server error |

### Addresses

`POST /v1/addresses` and `PUT /v1/addresses/{id}` take `inbox_id`, and addresses
are returned with it (`null` for none). `PUT` replaces the whole address: a body
that omits `inbox_id` or sends `null` detaches the inbox. An `inbox_id` that is
not yours is `404`.

### The internal deposit route

`POST /internal/v1/inbox-messages` is how an `smtp`-role process stores a
message it has already encrypted. It exists only when `INTERNAL_TOKEN` is set,
and takes that token as the bearer credential.

```json
{
  "inbox_id": "…",
  "recipient": "any-name@example.com",
  "received_at": "2026-12-22T12:00:00Z",
  "idempotency_key": "<64 lowercase hex characters>",
  "ciphertext": "<base64 age file>"
}
```

| Status | Body |
|---|---|
| 201 | `{"stored": true}` |
| 200 | `{"stored": false}`, already stored |
| 400 | `validation`: malformed, or not an age file |
| 404 | `not_found`: no such inbox |
| 409 | `inbox_full` |
| 413 | `too_large` |
| 401, 500 | `unauthorized`, `internal` |

A `received_at` in the future is replaced by the time of receipt.

`GET /internal/v1/resolve` returns `inbox` (`id` and `age_recipient`, or
`null`). It answers `409 capability_required` for an address with an inbox
unless the caller sends `caps=inbox`.

---

## 8. Running your own server

### Configuration

| Variable | Default | Meaning |
|---|---|---|
| `INBOX_MAX_MESSAGE_BYTES` | `5242880` | Largest ciphertext one message may be. Over it: a bounce. At most `INBOX_MAX_BYTES`. |
| `INBOX_MAX_MESSAGES` | `1000` | Messages one inbox may hold. |
| `INBOX_MAX_BYTES` | `104857600` | Ciphertext bytes one inbox may hold. |
| `INBOX_RETENTION` | `168h` | Age at which a message is deleted. |
| `INBOX_MAX_WAIT` | `30s` | Longest a listing is held. At least `1s`. |
| `INBOX_POLL_INTERVAL` | `1s` | How often a held listing re-checks the database. At most `INBOX_MAX_WAIT`. |
| `INBOX_MAX_WAITS_PER_USER` | `20` | Held listings one user may have at once, per process. |
| `INBOX_MAX_PER_USER` | `10` | Inboxes one user may own. |

All must be positive.

- **Set `INBOX_MAX_MESSAGE_BYTES` to the same value on both roles.** The `smtp`
  role refuses messages above it and the `api` role sizes the internal deposit
  body from it. If the `api` value is lower, larger messages bounce.
- **Keep it at or below about `24000000`** (an approximate figure) if mail is read with this CLI or
  `pkg/mailvault`: the client accepts at most 32 MiB for one message response,
  which carries the ciphertext in base64. Above 24000000 the daemon warns
  at startup and keeps the configured limit.
- **`INBOX_RETENTION` is a Go duration** (`168h`). `m` means minutes, not
  months, and there is no unit for days. A small value deletes existing mail at
  the first expiry run after start.
- **Keep `INBOX_MAX_WAIT` under the idle timeout of any proxy in front of the
  API** (commonly 60s). Otherwise the proxy cuts the request and the reader sees
  a gateway error instead of an empty list.

### Accounts

An API key is not scoped: a key that can read an inbox can also change domains,
addresses and endpoints. For a program that only reads an inbox, use a dedicated
account that owns that inbox and the domain whose mail goes to it.

### The internal token

Whoever holds `INTERNAL_TOKEN` can write messages of their own making into any
inbox. A reader cannot tell them from real mail, because the authentication
verdict is inside the payload. They can fill an inbox so that real mail is
deferred. If they know a message's exact bytes and recipient, they can deposit
under its deduplication key first, so that the real message is answered as a
duplicate and never stored; the response also tells them whether a message they
know is already there. The token cannot read, list or delete stored mail, or
keep a message past the retention.

### Logs

A failed deposit is logged with a `cause` from a fixed set
(`deadline_exceeded`, `canceled`, `invalid_deposit`, `not_ciphertext`,
`sqlstate_<code>`, `other`), never with the recipient or the error text.

### Backups and restore

[running.md](running.md#backups-and-restoring) has the whole procedure. What
an inbox adds to it is this. Exclude inbox mail from your dumps:

```bash
pg_dump -Fc --exclude-table-data=inbox_messages "$DATABASE_URL" > mailvault.dump
```

The table definition and the inboxes themselves are still dumped. The mail is
not backed up: losing the database loses whatever the inboxes held. A server
backed up without this option keeps deleted and expired mail for as long as
those backups live.

**After any restore, before the server receives mail again**, advance every
inbox's sequence:

```sql
UPDATE inboxes SET next_seq = next_seq + 1000000;
```

The dump holds older sequence numbers than readers may have seen. Without this,
new mail reuses them and a reader holding a cursor skips it.

### Upgrades and rollbacks

With separate roles, an `smtp` image from before inboxes cannot deposit, and the
`api` role will not give it a route that has an inbox: that mail is deferred
with `451` until an `smtp` role that can deposit is running.

**Rolling back the `api` role.** This release applies database migration
`000004`. An `api` build from before this release does not start against that
schema while `DATABASE_MIGRATE=true`, which is the default: it has no migration
matching the database's version. Starting it needs `DATABASE_MIGRATE=false`.
While such a build runs:

- there is no inbox API;
- nothing expires, so stored mail is kept past `INBOX_RETENTION` until the newer
  build is back;
- an address that has an inbox **and** another sink delivers to the other sink,
  and the mail is accepted with no copy stored in the inbox. Detach inboxes from
  such addresses first.

The down migration of `000004` is not part of a rollback: it drops the inbox
tables and the mail in them.
