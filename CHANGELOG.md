# Changelog

What changed for someone who runs or uses MailVault, newest first. The
format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and
versions are `vMAJOR.MINOR.PATCH`. The page of each release also lists every
commit in it.

## Unreleased

This will be `v0.2.0`, the first release of this implementation, after one
or more candidates. [v0.2.0-rc.2](https://github.com/mailvault/mailvault/releases/tag/v0.2.0-rc.2)
is available for testing.

### Since v0.2.0-rc.1

- `examples/webhook-go` adds a local Go receiver for signed, age-encrypted
  webhooks, with tests using synthetic keys and messages.

- The local demo checks a synthetic password reset notification by recipient,
  cursor and subject without logging the message body.

- The local demo now checks a sign-in notification over SMTP and opens the
  encrypted message with the Go SDK. Install jq alongside curl to run it.
  The example uses a fixed test message and no external login service.
- When a DNS server reports a temporary error, domain checks and mail
  verification stop searching additional suffixes. A negative answer for
  another name can no longer mask that temporary failure.
- The daemon waits for inbox expiry and domain rechecks on shutdown and
  interrupts pending TXT reads. SMTP drains before HTTP, with separate
  deadlines for the two servers.
- The API uses the Go HTTP mux through gox. Routing errors retain their JSON
  format. The liveness response now ends in a newline.
- The SMTP connection limiter reclaims idle entries incrementally instead
  of scanning every host while a new connection waits.

- The daemon warns when the configured inbox message size may exceed what
  the CLI and Go client can read.
- The daemon drains SMTP and HTTP on listener failure as well as shutdown.
  During shutdown, an existing SMTP session can finish its current delivery.
  A new `MAIL FROM` receives `421 4.3.2` so the sender can retry later.
- The Go client gives fractional inbox waits the full second it asks the server for.
- The Go client accepts named fields with `CreateAddress(ctx, AddAddressInput)`
  and `ReplaceAddress(ctx, id, UpdateAddressInput, opts...)`. The positional
  `AddAddress` and `UpdateAddress` methods still work.
- Changing a webhook URL clears its health history. Late delivery reports
  from earlier configurations no longer change the current status.
- `SDKVersion()` and the default `mailvault-go/` User-Agent use the module
  version recorded by Go, falling back to `dev` for a local build.

### Replaces v0.1.0

`v0.1.0`, of June 2026, is an earlier MailVault that was published under
this same module path. This implementation replaces it and shares no code,
no API and no database schema with it. It is a different program with the
same purpose, and there is no upgrade in place: a new installation is set up
beside the old one, and domains and addresses are added again.

| | `v0.1.0` | From `v0.2.0` |
|---|---|---|
| Executables | `service`, `smtpd` and `worker` | One server, `mailvaultd`, which runs as `ROLE=all`, `api` or `smtp`, and the `mailvault` CLI |
| API | `/api/v1/…`, a password and a JWT session, a key per domain for sending | `/v1/…`, with an account's API keys as the only credential. No route carries over |
| Go client | `github.com/mailvault/mailvault-go-sdk` | `github.com/mailvault/mailvault/pkg/mailvault`, in this module |
| CLI | `github.com/mailvault/mailvault-cli`, with a local copy of the mail | `cmd/mailvault`, in this module, which keeps no mail |
| Received mail | Stored for every address, encrypted to a key of the domain | Forwarded or posted and not kept. Kept only in an inbox, encrypted to a key the server never has, until it expires |
| Sending | `POST /api/v1/send` | None: MailVault receives and forwards, and does not send mail on your behalf |
| Webhooks | Configured for a domain | An endpoint, attached to addresses, verified by a handshake |
| Metrics | Prometheus, with a Grafana stack | None. The log is what the server says about what it did |
| Database | Its own schema | Another schema. `mailvaultd` does not start against a `v0.1.0` database: give it an empty one |

The repositories of the earlier client and CLI are archived, and neither
works with this server.

For Go, `v0.1.0` stays on the module proxy, as every published version
does, and is retracted from `v0.2.0` on: `go get` and `go install` then skip
it, and a build that still requires it is told so. Until `v0.2.0` is out,
`@latest` still selects `v0.1.0`, which has none of this implementation's
packages: name `@main`, a commit or a candidate's tag
([docs/cli.md](docs/cli.md#installing)).

### Changed on main since the repository became public

Before the first candidate, these changes affected builds made from `main` in
December 2026:

- **Creating an endpoint says whether to encrypt.** `POST /v1/endpoints`
  refuses a body with no `encrypt`, and refuses `encrypt: true` with no key
  and `encrypt: false` with one. In `pkg/mailvault`,
  `AddEndpointInput.Encrypt` is a `*bool`: `new(true)` or `new(false)`.
- **Lists come a page at a time.** `GET /v1/domains`, `/v1/addresses`,
  `/v1/endpoints` and `/v1/keys` take `limit` and `cursor`. A request with
  neither is still answered whole, and is refused once the list no longer
  fits in one response. `pkg/mailvault` and the CLI always page.
- **A server outside development says who may register.** With
  `REGISTRATION_TOKEN` empty, `ROLE=all` and `ROLE=api` no longer start
  unless `ENVIRONMENT` is `development`: set the token, or set
  `REGISTRATION_OPEN=true` to let anyone who reaches the API register, as
  an empty token alone used to. Setting both is refused. A development
  server and the `smtp` role are as before.
- **A message's header has a size limit.** A header over
  `SMTP_MAX_HEADER_BYTES`, 102400 bytes unless set, or of more fields than
  `SMTP_MAX_HEADER_FIELDS`, 1000 unless set, is refused with `552` before
  it is verified. Until now a header could be as large as the message, and
  verifying a large one could hold a processor for a long time.

### Added

- **Forwarding.** Aliases on your own domains that relay accepted mail to up
  to 10 mailboxes through a smart host, with the message body untouched.
- **HTTP endpoints.** Mail posted to your own server, signed with Ed25519
  and encrypted to an age key, after a verification handshake
  ([docs/webhooks.md](docs/webhooks.md)).
- **Encrypted inboxes.** Mail stored as ciphertext only the holder of the
  key can read, kept for a limited time, read from the CLI or the API
  ([docs/inbox.md](docs/inbox.md)).
- **Message verification.** SPF, DKIM, DMARC, DNS blocklists and optional
  rspamd decide whether a message is accepted, quarantined or rejected
  ([docs/verification.md](docs/verification.md)).
- **Domains.** Ownership proved by a DNS TXT record. A record that goes
  missing takes nothing away; a domain passes to another account only after
  a contest its holder did not answer ([docs/domains.md](docs/domains.md)).
- **Catch-alls**, delivering to endpoints and inboxes.
- **Roles.** One process, or an `api` process and an `smtp` process that
  holds no database credentials ([docs/running.md](docs/running.md)).
- **The `mailvault` CLI**, with stable exit codes and JSON output for
  scripts ([docs/cli.md](docs/cli.md)), and the Go client `pkg/mailvault`
  ([docs/api.md](docs/api.md)).
- **Accounts.** API keys as the only credential; the last key of an account
  is not revoked unless forced, and whoever runs the server can issue a key
  to an account that has none (`mailvaultd issue-key`).
- **Release archives** of `mailvaultd` and `mailvault` for Linux and macOS,
  on amd64 and arm64, with `checksums.txt`, and a `Dockerfile` to build a
  container image from. No image is published.
