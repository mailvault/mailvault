# What the SMTP side says and sends

Two things an operator ends up looking for: what each reply a sending server
gets from MailVault means, and what MailVault does to a message on its way
to the mailbox it is forwarded to.

What is decided for each recipient of one message, and what happens when one
of several deliveries fails, is in [delivery.md](delivery.md). How a message
comes to be accepted, quarantined or rejected is in
[verification.md](verification.md).

## SMTP replies

| Code | Enhanced code(s) | When | Meaning to the sender |
| ---- | ----------------- | ---- | ---------------------- |
| 250  | — | `RCPT TO` accepted, or `DATA` delivered | The recipient exists (or resolves via catch-all) and the message was relayed, posted to its endpoints, stored in its inbox, or any combination of these. |
| 421  | 4.3.2 | `MAIL FROM` during shutdown | "Server shutting down, try again later" — reconnect and retry later. |
| 421  | 4.7.0 | Too many invalid `RCPT TO` in one connection (`maxFailedRecipients`, 20) | "Too many invalid recipients" — back off; this connection has hit its bad-recipient limit. |
| 451  | 4.3.0 | `RCPT TO`: the address has nowhere to deliver to, or resolution failed for an unrecognised reason; `DATA`: an inbox is full, reading the message failed for a reason with no more specific code (see 552 below for the one that has one), the verification pipeline temp-failed, timed out, or returned an unrecognised action, or delivery failed transiently | "Temporary failure, try again later" — nothing here is a permanent rejection. |
| 451  | 4.7.1 | `RCPT TO`: the recipient's domain is contested — another account has proved its TXT record and the holder's is missing ([domains.md](domains.md)) | "Domain ownership is being confirmed, try again later" — keep the message and retry; the domain's mail is delivered to nobody until the contest is settled. |
| 452  | 4.5.3 | `RCPT TO`: the transaction already has `SMTP_MAX_RECIPIENTS` recipients (50 by default) | "Maximum limit of N recipients reached" — send the remaining recipients in another transaction. The limit is advertised as `LIMITS RCPTMAX` (RFC 9422). See [delivery.md](delivery.md). |
| 530  | 5.7.0 | `MAIL FROM` sent without negotiated TLS, when `SMTP_REQUIRE_TLS=true` (the default) | "Must issue a STARTTLS command first" — negotiate TLS, or connect on the implicit-TLS port, and retry; nothing about the sender or recipient was evaluated yet. |
| 550  | 5.1.1 · 5.1.2 · 5.7.1 · 5.1.3 · 5.7.1 | `RCPT TO`: no such recipient (5.1.1), domain not configured here (5.1.2), domain not verified (5.7.1), or invalid address (5.1.3); `DATA`: the anti-spam pipeline rejected the message outright (5.7.1, the one DATA-stage 550 — the rest are all RCPT-stage) | "No such recipient" / "Domain not configured here" / "Domain not verified" / "Invalid recipient address" / "Message rejected", respectively — this mailbox is not going to accept mail here, or this message specifically was refused; do not retry. |
| 552  | 5.3.4 | `DATA`: the message body exceeds `SMTP_MAX_MESSAGE_BYTES` — go-smtp's own `ErrDataTooLarge`, raised while reading the body, before this server's own code sees it | "Maximum message size exceeded" — permanent failure; shorten the message and retry, or ask the operator to raise the limit. |
| 552  | 5.3.4 | `DATA`: the message's header, everything before its first blank line, exceeds `SMTP_MAX_HEADER_BYTES` (102400 by default) or has more fields than `SMTP_MAX_HEADER_FIELDS` (1000 by default). It is refused before it is verified, because a header costs more to verify than its size | "Message header too large" / "Message header has too many fields" — permanent failure; the same header is refused on every retry. The log has `WARN message refused: header over the limit` with `header_bytes`, or `WARN message refused: header has too many fields` with `header_fields`, and `limit`. |
| 554  | 5.5.1 · 5.4.4 | `DATA`: no valid recipients survived `RCPT` (5.5.1), or forwarding failed permanently — a relay 5xx, the loop guard tripped, or the message is over the inbox size limit (5.4.4) | "No valid recipients" / "Forwarding failed permanently", respectively — permanent failure; do not retry. |

The pipeline never reports which specific check failed (SPF, DKIM, a DMARC
policy, a blocklist) — every rejection uses the same fixed text, so a sender
can't use the reply to tune around the filter. The 530 TLS refusal is the
same shape: one fixed message, checked before anything else in the
transaction runs.

## What a forwarded message looks like

MailVault never rewrites the message body. It prepends a `Received:` trace
line (RFC 5321 §4.4) recording the HELO name, source IP, and this server's
`SMTP_HOSTNAME`, followed by an `Authentication-Results` header carrying the
SPF, DKIM and DMARC verdicts (any pre-existing header claiming this
deployment's identity is renamed out of the way first, so a forged one can't
be mistaken for the real one). A message the pipeline quarantines instead of
rejecting is still forwarded, tagged with `X-MailVault-Action: quarantine`
so the destination mailbox can filter on it — there is no server-side
quarantine folder to hide it in. That field is this server's alone: one a
message arrives with is renamed `X-Original-MailVault-Action`. So that
neither field of ours can be added to or imitated, a message whose first
line begins with a space or a tab, which would be read as the end of the
field above it, is forwarded as a body with no header, and a bare CR or LF
in a header is made a CRLF. Both renamings are done whether or not
verification is enabled. How a message comes to be accepted,
quarantined or rejected, and the `VERIFY_*` settings that change it, are in
[verification.md](verification.md). The envelope sender (`MAIL FROM`) on the
outbound relay leg is rewritten to `FORWARD_BOUNCE_ADDRESS` (or
`bounces@`+`SMTP_HOSTNAME` if unset; never `mailer-daemon@`, which Postfix
rewrites to the null sender), not the original sender. This is
a known gap: without SRS, a bounce from a downstream MTA comes back to that
bounce address, which MailVault always refuses at `RCPT TO` — even if you
host that domain here with a catch-all — so the bounce disappears rather than
reaching the original sender. The one exception to the rewrite is a message
that arrived with a null reverse-path (`MAIL FROM:<>`, which is what a bounce
itself looks like): that stays null on the way out, as RFC 5321 §4.5.5
requires, so forwarding a bounce can never provoke another one.

Byte identity is exact for everything that arrives over SMTP, dot-stuffed
lines included. There is one caveat, and it is not reachable from the SMTP
listener: the outbound leg is written through Go's `net/textproto` dot
writer, which rewrites a bare `LF` to `CRLF` and terminates a final line that
has none. A message received over SMTP always ends in `CRLF` and carries no
bare `LF` the sender did not already send as `CRLF`, so in practice the
relayed bytes match the received ones exactly — but a caller driving the
relay client directly should know the normalisation exists.
