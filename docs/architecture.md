# From SMTP to an inbox

```text
sender ── SMTP ──► recipient lookup ──► verification ─┬─► relay
                                                     ├─► HTTPS endpoint
                                                     └─► encrypted inbox
                                                               │
reader ◄── local decryption ◄── CLI or Go SDK ◄── REST API ◄───┘
```

## One process or two

The default process owns SMTP and the HTTP API. In a split deployment,
the SMTP role asks the API to resolve recipients, report webhook delivery
health and deposit inbox mail. Only the API role needs PostgreSQL access.
Keep the internal routes private, protect the shared token and secure
transport between the roles. See [deployment](running.md).

## What each party sees

- The receiving process handles plaintext for [verification](verification.md).
  SMTP transport encryption does not hide mail from that process.
- Forwarding hands the message to the configured relay. A webhook receives
  a signed, encrypted payload. Neither path stores a message in an inbox
  unless the address also specifies one. External recipients control their copies.
- An inbox stores ciphertext. The server can still see the recipient, time,
  size, sequence number and a deduplication hash. Ownership and route data
  also remain in the database. [Inbox storage](inbox.md) covers retention
  and the lifetime of backups.
- The reader needs both API access and the local private key. Losing the key
  makes old messages unreadable. Back it up separately from the database.

## Where to change behavior

The daemon wires listeners and workers in `app/daemon`. HTTP and SMTP
adapters live in `app/api` and `app/smtpd`. Routing, verification, delivery
and retention rules live in `domain`. PostgreSQL and external transports
live in `gateways`. The public Go client lives in `pkg/mailvault`; its
optional `inboxcrypt` package handles local decryption.
