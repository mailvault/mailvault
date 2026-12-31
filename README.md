<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mailvault-white.png">
    <img src="docs/assets/mailvault.png" width="176" alt="MailVault">
  </picture>
</p>

# MailVault

[![CI](https://github.com/mailvault/mailvault/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/mailvault/mailvault/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/mailvault/mailvault?include_prereleases&label=release)](https://github.com/mailvault/mailvault/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/mailvault/mailvault)](https://github.com/mailvault/mailvault/blob/main/go.mod)
[![Go Reference](https://pkg.go.dev/badge/github.com/mailvault/mailvault/pkg/mailvault.svg)](https://pkg.go.dev/github.com/mailvault/mailvault/pkg/mailvault)
[![License](https://img.shields.io/github/license/mailvault/mailvault)](LICENSE)

**Programmable email for developers and AI agents.**

Receive email on your own domains. Forward it to a mailbox, deliver it as a
signed and encrypted webhook, or read it from an encrypted inbox with the
CLI, REST API or Go SDK. Self-host MailVault with Go and PostgreSQL.

[Website](https://mailvault.sh) · [Try it locally](#try-mailvault-locally) · [Use cases](docs/use-cases.md) ·
[Architecture](docs/architecture.md) · [Documentation](#documentation)

> **Status: pre-release.** [Download v0.2.0-rc.2 for Linux or macOS](https://github.com/mailvault/mailvault/releases/tag/v0.2.0-rc.2)
> (amd64 and arm64) to test the CLI and server. The API, CLI and settings
> may still change. For [installation with Go](docs/cli.md#installing), pin
> `@v0.2.0-rc.2`: `@latest` still selects the earlier implementation, `v0.1.0`.

## Wait for an email in a test

With the CLI signed in and a test domain verified, create an inbox and
give it an address. Record the cursor before asking your app to send mail.

```bash
mailvault inbox add checks
mailvault addr add login@example.com --inbox checks
before=$(mailvault inbox cursor checks)
# Trigger a sign-in email in your test app here.
mailvault inbox wait checks --to login@example.com --since "$before" --wait 30s
```

The CLI decrypts the message locally. For an agent, keep credentials and
mail in a trusted helper and return only the test result. API keys currently
cover the entire account. See [agent workflows](docs/use-cases.md#give-an-agent-a-single-task).

## What it does

```
                                       ┌─ relay ──▶ your mailbox (Gmail, Fastmail, …)
sender ──▶ SMTP ──▶ SPF · DKIM · DMARC ─┼─ HTTPS ──▶ your endpoint, signed and encrypted
                    DNSBL · rspamd      └─ store ──▶ an inbox only your key can read
```

- **Forwards** mail for an alias to up to 10 mailboxes, through the relay you
  configure. The message body is never rewritten.
- **Posts** mail to your own HTTP endpoint, signed with Ed25519 and encrypted
  to an [age](https://age-encryption.org) key you provide, after the endpoint
  has answered a verification challenge. See [docs/webhooks.md](docs/webhooks.md).
- **Keeps** mail in an inbox encrypted to your public key, for you to
  fetch from the CLI or the API. Useful for tests that wait for an email, and
  for processing mail without a public callback. See [docs/inbox.md](docs/inbox.md).
- **Filters** before any of that: each message is accepted, quarantined or
  rejected on SPF, DKIM, DMARC and blocklists. See
  [docs/verification.md](docs/verification.md).
- **Aliases and catch-alls** on as many domains as you verify with a DNS TXT
  record. See [docs/domains.md](docs/domains.md).
- **One process or two.** API and SMTP run together, or apart so that the
  internet-facing SMTP process holds no database credentials. See
  [docs/running.md](docs/running.md).
- **A CLI and a Go client** for all of it: [docs/cli.md](docs/cli.md),
  [docs/api.md](docs/api.md).

It is not a mailbox server: there is no IMAP or POP, and no authenticated
submission, so it does not send mail on your behalf.

Forwarding and webhooks alone retain no message body. An inbox keeps
ciphertext for seven days by default. MailVault processes plaintext during
delivery and stores some [metadata](docs/inbox.md) alongside ciphertext.

## Try MailVault locally

Receive and forward your first email without a public domain or an external
SMTP provider. [examples/local](examples/local/README.md) runs a database, a
DNS server and a mailbox beside the server, on this machine only, with
Docker Compose. In four steps you add a made-up domain, verify it against
that DNS, send `hi@example.test` a message with `curl`, and read it in the
mailbox's web page with the headers the server added on the way. Run `make demo` to also check a
sign-in notification with the [agent helper](examples/agent-login/README.md)
and [Go consumer](examples/inbox-go/README.md), then verify the subject of a
[password reset notification](examples/local/check-reset.sh).

## Quick start

There are two ways to run MailVault, and they ask for different things.
Started with nothing set, the daemon is in `ENVIRONMENT=development`: it
starts without a relay, a certificate or a signing key, and says in its log
what does not work as a result. `ENVIRONMENT=production` refuses to start
until each of those is configured: that is
[docs/running.md](docs/running.md). Try it locally first.

### Run it locally

You need Go 1.27.5 or later (the version in `go.mod`) and a PostgreSQL
database. The tests run against PostgreSQL 16, and Docker is the short way to
get one:

```bash
docker run -d --name mailvault-postgres \
  -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=mailvault \
  -p 127.0.0.1:5432:5432 postgres:16
```

That is the database the default `DATABASE_URL` points at
(`postgres://postgres:postgres@localhost:5432/mailvault?sslmode=disable`). If
port 5432 is taken, publish another and set `DATABASE_URL` to match. The
schema needs no setup: the daemon applies its migrations when it starts.

Build both binaries and start the server:

```bash
make build          # build/mailvaultd, the server, and build/mailvault, the CLI
HTTP_ADDRESS=127.0.0.1:3000 SMTP_ADDRESS=127.0.0.1:2525 ./build/mailvaultd
```

`SMTP_ADDRESS` is set because the default, `0.0.0.0:25`, is a port an
ordinary user cannot bind. The HTTP API listens on `HTTP_ADDRESS`, default
`0.0.0.0:3000`, which is every interface, and a development server lets
anyone who reaches the API register: so it is set here to this machine
alone. From another terminal:

```bash
curl http://localhost:3000/healthz
# => {"status":"ok"}

./build/mailvault register --api-url http://localhost:3000 --email you@example.com
./build/mailvault domain add example.com
```

`register` prints an API key once and stores it, with the URL, for the
commands that follow.

What a development server does not do, each with a warning in its log:

- **Forward mail.** With no `RELAY_ADDRESS` there is nowhere to send it, so
  a message that would be forwarded to a mailbox is deferred with a 451.
- **Encrypt SMTP.** `SMTP_TLS_MODE` is `off`, so mail is accepted in
  plaintext.
- **Deliver to HTTP endpoints.** With no `WEBHOOK_SIGNING_KEY`,
  `/v1/endpoints` is not served at all.
- **Restrict registration.** With no `REGISTRATION_TOKEN`, anyone who can
  reach the API can register an account.

Receiving real mail also needs a domain whose DNS you control: a domain is
verified by a TXT record, and mail reaches the server through its MX record.
[examples/local](examples/local/README.md), above, is how to see mail flow
without one.

When you are done, stop the server with Ctrl-C and remove the database:
`docker rm -f -v mailvault-postgres`.

### Use it

The commands from here on say `mailvault`: that is `./build/mailvault`, or
put it on your `PATH`. With a domain added and its TXT record published:

```bash
mailvault domain verify example.com
mailvault addr add hi@example.com --to you@gmail.com     # forward to a mailbox

mailvault endpoint add prod --url https://hooks.example.com/mail --key age1...
mailvault addr add @example.com --endpoint prod          # a catch-all, posted to your server

mailvault inbox add main                                 # makes a key here, uploads the public half
mailvault addr add otp@example.com --inbox main
mailvault inbox wait main --to otp@example.com --output json
```

[docs/cli.md](docs/cli.md) has every command, the exit codes scripts can
rely on, and the settings. The same steps over HTTP, and from Go, are in
[docs/api.md](docs/api.md):

```go
client, err := mailvault.New("https://mail.example.com",
	mailvault.WithAPIKey(os.Getenv("MAILVAULT_API_KEY")))
if err != nil {
	log.Fatal(err)
}
domain, err := client.AddDomain(context.Background(), "example.com")
```

### Run it in production

[Deploy on a VPS with your own domain](docs/vps.md) walks through provider selection, DNS, TLS and a real delivery test.

`ENVIRONMENT=production` starts only with a database, a hostname, a relay, a
TLS certificate, a signing key and a registration token, and names the
setting that is missing.
[docs/running.md](docs/running.md) lists them, runs the server from the
image, splits it into an API process and an SMTP process, and covers TLS,
MTA-STS and recovering an account that lost its keys.
[`.env.example`](.env.example) has every setting with its default.

## Documentation

| Guide | For |
| ----- | --- |
| [docs/running.md](docs/running.md) | Running a server that receives real mail: required settings, Docker, the `api` and `smtp` roles, the database, DNS, TLS and MTA-STS, memory under load, backups, upgrading, reading the log, recovering an account. |
| [docs/cli.md](docs/cli.md) | The `mailvault` command: first run, every command, exit codes for scripts, settings. |
| [docs/api.md](docs/api.md) | The REST API with `curl`, replacing and listing addresses, and the Go client. |
| [docs/domains.md](docs/domains.md) | Who holds a domain: why the TXT record stays published, what happens when it goes missing, and how a domain passes to another account. |
| [docs/webhooks.md](docs/webhooks.md) | Receiving mail at your own HTTP endpoint: the payload, its signature, decrypting it, and what your reply means. |
| [docs/inbox.md](docs/inbox.md) | Keeping mail in an encrypted inbox and reading it from the CLI or the API. |
| [docs/verification.md](docs/verification.md) | How a message is accepted, quarantined or rejected, and the `VERIFY_*` settings. |
| [docs/delivery.md](docs/delivery.md) | One message for several recipients: what each one gets when a delivery fails, where duplicates come from, and what `SMTP_MAX_RECIPIENTS=1` costs. |
| [docs/smtp.md](docs/smtp.md) | Every SMTP reply the server gives and what it means to the sender, and what a forwarded message looks like. |
| [examples/local](examples/local/README.md) | Trying all of it on one machine, with no public DNS. |

## Versions and platforms

Releases are `vMAJOR.MINOR.PATCH`, and until `v1.0.0` they keep these rules:

- A **minor** version (`v0.3.0`) may change the API, the CLI, the Go client
  or the settings in a way that breaks what worked, and
  [CHANGELOG.md](CHANGELOG.md) says so under that version. A **patch**
  version (`v0.2.1`) does not.
- The server, the CLI and the Go client are one repository and are tested
  together: use the CLI and the client of the version of the server you run.
- The database is upgraded when a newer server starts, and there is no way
  back but a backup: [docs/running.md](docs/running.md#upgrading).

Release archives are built for Linux and macOS, on amd64 and arm64. The
tests run on Linux, against PostgreSQL 16. Building from source needs the Go
version in `go.mod`.

## Roadmap

Scoped keys come first, followed by read-only agent access and temporary
inboxes. See the [roadmap](docs/roadmap.md) for the proposed order and
the [changelog](CHANGELOG.md) for shipped changes.

## Contributing

Website changes belong in [mailvault/mailvault-site](https://github.com/mailvault/mailvault-site).

Bug reports and changes are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) has
the build, the checks CI runs and how to send a change.

To report a vulnerability, follow [SECURITY.md](SECURITY.md): privately,
never in a public issue.

## License

[MIT](LICENSE)
