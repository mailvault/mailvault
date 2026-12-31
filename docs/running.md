# Running a MailVault server

For a step-by-step installation on Ubuntu, follow the [VPS guide](vps.md).

The [README](../README.md#quick-start) starts a server on your own machine,
in development mode, to try it. This page is for the one that receives real
mail: what it has to be given before it starts, how to run it from the image,
how to split it into two processes, how its TLS behaves, and how much memory
it needs.

The settings that decide what happens to a message once it is accepted are
in [verification.md](verification.md), and those of inboxes in
[inbox.md](inbox.md) §8. Every setting, with its default, is in
[`.env.example`](../.env.example).

## What production requires

Set `ENVIRONMENT=production`. The daemon then starts only when all of this
is configured, and names the missing setting when it is not:

| Setting | What it is |
|---|---|
| `DATABASE_URL` | The PostgreSQL database. Needed by the roles that serve the API. |
| `SMTP_HOSTNAME` | The name the server gives in `EHLO` and in `Received:` headers: the host your MX records point at. |
| `RELAY_ADDRESS` | The smart host (`host:port`) accepted mail is forwarded through, with `RELAY_USERNAME` and `RELAY_PASSWORD` if it asks for `AUTH`. `RELAY_TLS_MODE` defaults to `starttls`. |
| `SMTP_TLS_MODE`, `SMTP_TLS_CERT`, `SMTP_TLS_KEY` | `starttls` or `implicit`, and the paths of a certificate and key for `SMTP_HOSTNAME`. `SMTP_REQUIRE_TLS` defaults to `true`, and requiring TLS while offering none is refused at startup: see [TLS](#tls). |
| `WEBHOOK_SIGNING_KEY`, `WEBHOOK_SIGNING_KEY_ID` | The Ed25519 seed that signs what is posted to your HTTP endpoints, and the name receivers know that key by (default `1`). Required wherever mail is accepted, whether or not you use endpoints. Generate one with `head -c 32 /dev/urandom \| base64` and keep it: receivers verify against its public half. |
| `REGISTRATION_TOKEN` | What a client must present to create an account: it sends it as `X-Registration-Token`, or `mailvault register --token`. Without it anyone who can reach the API can register, and the server does not start that way unless you say it is meant, with `REGISTRATION_OPEN=true`. Setting both is refused. |

[`.env.example`](../.env.example) lists every setting with its default. Splitting the server
into an API process and an SMTP process needs `INTERNAL_TOKEN` and `API_URL`
as well: see [Roles](#roles).

Port 25 needs privilege wherever it is bound. Run the binary with
`CAP_NET_BIND_SERVICE`, or listen higher (`SMTP_ADDRESS=0.0.0.0:2525`) and
forward the public port 25 to it. Whatever forwards must preserve the
sender's source IP: SPF, the blocklists and the connection limits all depend
on it.

## With Docker

The `Dockerfile` builds one image that serves every role:

```bash
docker build --build-arg COMMIT=$(git rev-parse --short HEAD) \
  --build-arg BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) -t mailvault .
```

The image serves HTTP on port 8888, not the binary's 3000: it sets
`HTTP_ADDRESS=0.0.0.0:8888`, the one port it exposes. It runs as uid 1000,
so give it an SMTP port it can bind and publish 25 onto that:

```bash
docker run -d --name mailvault \
  -p 8888:8888 -p 25:2525 \
  -v /srv/mailvault/tls:/tls:ro \
  --env-file mailvault.env mailvault

curl http://localhost:8888/healthz
# => {"status":"ok"}
```

`/srv/mailvault/tls` stands for a directory holding the certificate chain
and key for `SMTP_HOSTNAME`, as real files uid 1000 can read: a directory of
symlinks, such as certbot's `live/`, does not survive being mounted alone.
The `mailvault.env` is along these lines:

```
ENVIRONMENT=production
DATABASE_URL=postgres://mailvault:<password>@db.internal:5432/mailvault?sslmode=require
SMTP_HOSTNAME=mx.example.com
SMTP_ADDRESS=0.0.0.0:2525
SMTP_TLS_MODE=starttls
SMTP_TLS_CERT=/tls/fullchain.pem
SMTP_TLS_KEY=/tls/privkey.pem
RELAY_ADDRESS=smtp.relay.example:587
RELAY_USERNAME=<relay user>
RELAY_PASSWORD=<relay password>
WEBHOOK_SIGNING_KEY=<output of: head -c 32 /dev/urandom | base64>
WEBHOOK_SIGNING_KEY_ID=1
REGISTRATION_TOKEN=<a long random string>
```

The API key is a bearer credential, so put TLS in front of port 8888 before
it leaves the host: the CLI refuses plain `http` to anything but localhost.

## What starts

With the default `ROLE=all`, one process serves both the HTTP API and the
SMTP listener — see [Roles](#roles) for `ROLE=api` and `ROLE=smtp`, which
each start only one half.

For any role that serves the API (`all` or `api`), the database schema is
applied on start: `mailvaultd` runs its embedded migrations against
`DATABASE_URL` after checking the connection and before binding the listeners
it owns, so pointing it at an empty database is all the setup there is. A
migration failure stops startup rather than producing a daemon that reports
healthy and fails every query. Set `DATABASE_MIGRATE=false` if you run
migrations out of band instead. The `smtp` role opens no database pool and
never runs migrations.

## Roles

`ROLE` selects which halves of the daemon one process runs. It defaults to
`all`, the single-process behaviour that predates this split, so an existing
deployment that sets nothing keeps both halves.

| Role   | HTTP listener | SMTP listener | Database pool | Migrations | Recipient resolver |
| ------ | ------------- | -------------- | -------------- | ----------- | ------------------- |
| `all`  | `/healthz` + public API + internal routes when `INTERNAL_TOKEN` is set | yes | yes | per `DATABASE_MIGRATE` | `pg.ForwardRepository`, in-process |
| `api`  | `/healthz` + public API + internal routes | **no** | yes | per `DATABASE_MIGRATE` | none needed |
| `smtp` | `/healthz` only | yes | **no** | never | `resolverapi.Client` over HTTP |

The split exists so the internet-facing SMTP daemon can hold no database
credentials at all: an `api`-role process owns `DATABASE_URL` and runs the
migrations, while an `smtp`-role process resolves each recipient with a
bearer-authenticated HTTP call (`INTERNAL_TOKEN`) to the `api` role's
`/internal/v1/resolve` endpoint instead of querying Postgres directly.

An `smtp`-role process also encrypts inbox mail itself and stores the
ciphertext through `POST /internal/v1/inbox-messages` on the `api` role, under
the same token. See [inbox.md](inbox.md) §7 and §8 for that route,
what the token allows, and what to do before rolling the `api` role back.

## Running the two roles apart

[With Docker](#with-docker) covers a single process and the image. To run
the split, start that image twice:

- `ROLE=api`, with `DATABASE_URL` and `INTERNAL_TOKEN`.
- `ROLE=smtp`, with `API_URL` pointing at the api process (its port 8888),
  the same `INTERNAL_TOKEN`, `SMTP_HOSTNAME`, `SMTP_ADDRESS=0.0.0.0:2525`,
  the TLS and `RELAY_*` settings, and no database URL.

If you use webhooks, both roles need the same `WEBHOOK_SIGNING_KEY` and
`WEBHOOK_SIGNING_KEY_ID`. A role checks at startup only the settings it
reads, so the two can also simply be given the same environment.

Publish the MX record last, once the certificate is valid and the SMTP role is
healthy.

## The database

Everything the server stores is in one PostgreSQL database: accounts, the
hashes of API keys, domains, addresses, endpoints, inboxes and the mail in
them. Only the roles that serve the API (`all`, `api`) connect to it.

**Version.** The tests run against PostgreSQL 16. The schema has also been
applied on 17 and 18. Nothing older has been tried.

**The role.** Give the server a role that owns its database. It does not
have to be a superuser:

```sql
CREATE ROLE mailvault LOGIN PASSWORD '<password>';
CREATE DATABASE mailvault OWNER mailvault;
```

The first start creates the `pgcrypto` extension, the tables and a
`schema_migrations` table that records the version of the schema, all in the
`public` schema. A role that does not own the database needs `CREATE` on
that schema to do it, and the first migration still fails for it, at `CREATE
EXTENSION pgcrypto`, unless a superuser created the extension in that
database first. That failure leaves the database marked dirty: see
[Upgrading](#upgrading). Once the schema is current, serving needs only
`SELECT`, `INSERT`, `UPDATE` and `DELETE` on the tables.

**TLS to the database.** `DATABASE_URL` is a pgx connection string, and
`sslmode` in it means what it means to libpq. Left out, it is `prefer`: TLS
if the server offers it and plaintext if it does not, with the certificate
not checked. Use `verify-full` when the database is on another host, or at
least `require`.

**Connections.** Each process that serves the API keeps a pool of up to 4
connections, or one for each CPU where there are more than 4.
`pool_max_conns=<n>` in `DATABASE_URL` sets another size:

```
DATABASE_URL=postgres://mailvault:<password>@db.internal:5432/mailvault?sslmode=verify-full&pool_max_conns=10
```

A process opens one more connection for a moment when it starts, to apply
the schema, and `mailvaultd issue-key` opens its own. Count all of that, for
each replica, against the database's `max_connections`.

**Size.** What the database holds is small, except inbox mail. One inbox
holds at most `INBOX_MAX_BYTES` of ciphertext (100 MiB unless set) and one
account at most `INBOX_MAX_PER_USER` inboxes (10), so one account can fill
1,000 MiB at the defaults, before indexes and before PostgreSQL has
reclaimed the rows of deleted mail. How many accounts there are is yours to
bound, with `REGISTRATION_TOKEN`: a server opened with `REGISTRATION_OPEN`
has as many as people care to register.

## DNS

For the server, once: an `A` or `AAAA` record for `SMTP_HOSTNAME`, pointing
at the address senders reach port 25 on. The certificate in `SMTP_TLS_CERT`
is for this name.

For each domain that receives mail here:

| Record | Value | |
|---|---|---|
| `_mailvault.<domain>` `TXT` | `mailvault-verify=<token>` | Printed by `mailvault domain add`. It stays published: [domains.md](domains.md) says why. |
| `<domain>` `MX` | `SMTP_HOSTNAME` | Publish it last, when the domain is verified and has addresses. |
| `_mta-sts.<domain>`, `mta-sts.<domain>`, `_smtp._tls.<domain>` | See [TLS](#tls). | Optional. |

The CLI prints the MX record, on `domain add` and `domain verify`, only when
the server has `MTA_STS_MX` set, and then it names the first host of that
setting. With it unset the CLI prints the TXT record alone, and the name of
the MX host is yours to tell your users: a wrong MX record loses every
message sent to the domain, so the server does not guess one.

## TLS

`SMTP_REQUIRE_TLS` defaults to `true`: a `MAIL FROM` sent on a connection that
has not negotiated TLS — no STARTTLS completed, and not the implicit-TLS port
— is refused immediately, before anything else in the transaction runs. The
sender sees:

```
530 5.7.0 Must issue a STARTTLS command first
```

No recipient resolution is attempted, the failed-recipient counter is not
incremented, and nothing is logged beyond a fixed reason token, at level
`debug`. A client that
completes STARTTLS, or that connected on the implicit-TLS port
(`SMTP_TLS_MODE=implicit`), is accepted normally on that same connection.

Set `SMTP_REQUIRE_TLS=false` to accept plaintext mail again. The cost: both
the message body and the envelope (`MAIL FROM`/`RCPT TO`) travel unencrypted
to anyone who can observe the connection. Requiring TLS on a listener
configured to offer none (`SMTP_TLS_MODE=off`) is a startup error outside
`ENVIRONMENT=development` — you cannot require what you do not offer — and
only a warning inside it, since that pair is exactly the shipped default.

The certificate the SMTP listener presents hot-reloads: a rewritten
certificate and key (a Kubernetes Secret update from a cert-manager renewal,
most commonly) are picked up on the next TLS handshake, with no restart
needed. A broken or half-written pair is never served — the daemon logs the
reload failure and keeps serving the last good certificate until a complete
replacement appears.

Refusal alone protects only the message body: a downgraded sender is refused
before `DATA`, but `MAIL FROM` and `RCPT TO` are sent first, so the envelope
is still exposed to anyone who can intercept the connection. MTA-STS closes
that gap — a compliant sender fetches the policy over HTTPS first and
declines to connect at all rather than downgrade. Both MTA-STS and TLS-RPT
are published **per recipient domain**; for a domain `<d>` with MX host
`<mx>`:

```
_mta-sts.<d>        TXT   "v=STSv1; id=<YYYYMMDDn>"
https://mta-sts.<d>/.well-known/mta-sts.txt
                          version: STSv1
                          mode: testing
                          mx: <mx>
                          max_age: 604800
_smtp._tls.<d>      TXT   "v=TLSRPTv1; rua=mailto:tls-reports@<d>"
```

Start `mode` at `testing`, as shown, for the first week — publishing
`enforce` before TLS is fully validated makes a compliant sender silently
refuse delivery on any mismatch — then switch to `enforce` once that week
has passed with no unexpected TLS-RPT failure reports.

The `api` role serves the policy at `/.well-known/mta-sts.txt` when
`MTA_STS_MX` is set to your MX hostname. `MTA_STS_MODE` and `MTA_STS_MAX_AGE`
set the rest: `testing` and 86400 seconds, one day, unless set, so the week
shown above is a `MTA_STS_MAX_AGE=604800`. Publishing it takes a `mta-sts.<d>` hostname with a valid
certificate routed to that role, plus the DNS records above. Change the `id`
whenever the policy changes, or senders keep the old one.

## Memory under load

MailVault does not stream a message. From `DATA` to the reply it holds the
whole message in memory, and for an endpoint or an inbox a second time, in
the form that is posted or stored. How much memory the
server needs is therefore the product of three things: how many connections
are in `DATA` at once (`SMTP_MAX_CONCURRENT_CONNECTIONS`, 10 unless set),
how large a message may be (`SMTP_MAX_MESSAGE_BYTES`, 25 MiB unless set),
and where the mail goes.

This is ten senders at once, each connection carrying one message, by where
the recipient delivers and how large the message is:

| Goes to | Message | Messages/s | p50 | p99 | In use | Peak memory |
|---|---|---:|---:|---:|---:|---:|
| a relay | 64 KiB | 3,135 | 3.1 ms | 4.5 ms | 3 MiB | 29 MiB |
| a relay | 1 MiB | 558 | 17 ms | 30 ms | 16 MiB | 53 MiB |
| a relay | 3 MiB | 213 | 45 ms | 68 ms | 38 MiB | 102 MiB |
| a relay | 24 MiB | 27 | 344 ms | 542 ms | 266 MiB | 534 MiB |
| an endpoint | 64 KiB | 2,899 | 3.4 ms | 5.0 ms | 4 MiB | 33 MiB |
| an endpoint | 1 MiB | 512 | 19 ms | 32 ms | 29 MiB | 81 MiB |
| an endpoint | 3 MiB | 215 | 45 ms | 74 ms | 75 MiB | 170 MiB |
| an endpoint | 24 MiB | 27 | 350 ms | 501 ms | 555 MiB | 1,042 MiB |
| an inbox | 64 KiB | 3,395 | 2.9 ms | 4.6 ms | 6 MiB | 36 MiB |
| an inbox | 1 MiB | 722 | 14 ms | 22 ms | 49 MiB | 126 MiB |
| an inbox | 3 MiB | 273 | 35 ms | 67 ms | 123 MiB | 254 MiB |
| an inbox | 24 MiB (refused) | 66 | 144 ms | 270 ms | 266 MiB | 513 MiB |
| all three | 64 KiB | 1,743 | 5.7 ms | 7.5 ms | 6 MiB | 39 MiB |
| all three | 1 MiB | 291 | 34 ms | 52 ms | 44 MiB | 115 MiB |
| all three | 3 MiB | 103 | 95 ms | 139 ms | 109 MiB | 244 MiB |
| all three | 24 MiB (refused) | 26 | 343 ms | 574 ms | 483 MiB | 999 MiB |

Peak memory is the resident memory of the whole process at its highest, and
the figure to size a host by. In use is the most of it that Go's collector
found the server still holding. The difference is memory of messages already
answered, which the collector gives back only as it gets to it. The endpoint
and the inbox encrypt, the endpoint takes the `raw` format, the messages are
plain text with a short header, and the senders said how large each message
was (`SIZE`), as servers that send large mail do.

What it says about sizing:

- **Mail that is only relayed is held once, and costs about twice its size
  in peak memory.** Ten 24 MiB messages were 266 MiB in use and 534 MiB at
  the peak.
- **Mail posted to an endpoint is held twice, and costs about four times its
  size in peak memory**: the body that is posted is held beside the message
  until the endpoint answers. Ten connections of the largest messages come
  to about 1 GiB. A host with 2 GB has room for that and a host with 1 GB
  does not: lower `SMTP_MAX_CONCURRENT_CONNECTIONS` or
  `SMTP_MAX_MESSAGE_BYTES` there, since memory grows with their product.
- **Most mail is small, and small mail is cheap.** At 64 KiB every row stays
  under 50 MiB with ten senders. The large rows are the largest these
  messages get under the limits, not what a server sees day to day.
- **A message an inbox refuses for its size has still been read and
  checked.** An inbox stores at most `INBOX_MAX_MESSAGE_BYTES`; the 24 MiB
  rows of an inbox show what a refusal costs, about twice the message until
  the reply. With all three destinations the inbox's refusal refuses the
  message, as [delivery.md](delivery.md) describes.
- **Destinations are delivered to one after another**, so a message takes
  the sum of their times. When each of them took 200 ms to answer, a 1 MiB
  message took about 225 ms for one destination and about 650 ms for all
  three, and the connection, and the message in memory, were held for that
  long. A destination that does not answer holds them until its timeout
  (`WEBHOOK_TIMEOUT`, `RELAY_TIMEOUT`).

### A sender that does not say the size

A sender that gives no `SIZE` leaves the server to find out how large the
message is as it arrives, in a buffer that grows by copying. With ten such
senders (`make bench-load BENCH=BenchmarkSessionsUndeclaredSize`):

| Goes to | Message | Allocated for each message, with `SIZE` | Without | Peak memory, with `SIZE` | Without |
|---|---|---:|---:|---:|---:|
| a relay | 1 MiB | 1.1 MiB | 2.2 MiB | 53 MiB | 54 MiB |
| a relay | 3 MiB | 3.1 MiB | 6.8 MiB | 102 MiB | 107 MiB |
| a relay | 24 MiB | 24 MiB | 52 MiB | 534 MiB | 589 MiB |
| an endpoint | 24 MiB | 48 MiB | 76 MiB | 1,042 MiB | 1,034 MiB |

It allocates about one more message for each message and holds no more of
it at once: the peak is a tenth higher for the largest relayed mail and
within the run's noise elsewhere. Rates were within a tenth too.

### With a real database

The table above looks recipients up and stores inbox mail in stand-ins that
answer at once. `make bench-load-pg` puts PostgreSQL back, in the throwaway
PostgreSQL 16 container the tests use, so it needs Docker. One run, on the
same laptop, the container's data on its SSD:

| Goes to | Message | Senders | Messages/s | p50 | p99 |
|---|---|---:|---:|---:|---:|
| a relay | 64 KiB | 10 | 3,346 | 2.9 ms | 4.3 ms |
| a relay | 3 MiB | 10 | 203 | 47 ms | 78 ms |
| one inbox | 64 KiB | 1 | 160 | 6.3 ms | 11 ms |
| one inbox | 64 KiB | 10 | 341 | 31 ms | 56 ms |
| one inbox | 1 MiB | 1 | 38 | 27 ms | 43 ms |
| one inbox | 1 MiB | 10 | 112 | 91 ms | 149 ms |
| one inbox | 3 MiB | 1 | 20 | 46 ms | 73 ms |
| one inbox | 3 MiB | 10 | 55 | 169 ms | 372 ms |

- **Looking a recipient up costs nothing that shows.** The relay rows are
  the rows of the first table, with the lookup in PostgreSQL.
- **Storing is what an inbox costs, and one inbox stores one message at a
  time.** Each stored message is a transaction that PostgreSQL writes to
  disk, and deposits to one inbox wait for one another
  ([inbox.md](inbox.md)): ten senders to the same inbox stored about twice
  what one sender did, not ten times. Mail to different inboxes does not
  wait this way, and was not measured.
- A reader emptied the inbox throughout, as whoever reads an inbox does. A
  deposit counts what the inbox holds, so a full inbox is slower than these
  rows, and by how much was not measured either.

### What the tables do not say

They do not say how many processor cores a server needs. The rates are what
one 16-thread laptop answered with every far end on loopback, and the runs
leave out things a real server pays for: TLS on the listener, DNS that takes
time to answer, and DKIM signatures to check, which the messages do not
carry. No figure for cores is given because none has been measured. `make
bench-load` on the host compares it with the laptop.

They do not say what other mail costs. The messages are plain text with a
short header, to one recipient, and the endpoint takes `raw`. An endpoint
that takes `json`, which is what `mailvault endpoint add` makes unless told
otherwise, has the message parsed and a second document built from it, and
a message to many recipients is delivered to each in turn: neither has been
measured, so budget above the table for them.

A row runs for two seconds, which at 24 MiB is about fifty messages: its
p99 is close to its slowest message. And PostgreSQL's own memory is in none
of the figures. Where it shares the host, budget it separately: [The
database](#the-database) says what it holds.

### Measuring it on your own host

The first table is one run of `make bench-load` on a laptop (a
13th-generation Core i7, 16 threads, Linux, Go 1.27.5), with every
destination on loopback. It is for comparing rows with one another, not for
predicting another machine. To get your own:

```bash
make bench-load                  # every row, about six minutes, up to 2 GB of memory
make bench-load BENCHTIME=50x    # 50 messages in every row instead of 2 seconds of them
make bench-load BENCH=BenchmarkSessionsUndeclaredSize   # senders that give no SIZE, about a minute
make bench-load BENCH=BenchmarkWebhookMIME BENCHTIME=30x # encrypted RAW and JSON, five senders
make bench-load-pg               # with PostgreSQL, about a minute, needs Docker
```

`BenchmarkWebhookMIME` sends the same HTML and base64 attachment to both
formats. Sizes include MIME encoding. Check `refused-%` and `deferred-%`
before comparing latency: a rejected message did not complete delivery.

`make bench-load` needs Go and the source, no Docker and no network: the
server it measures is the SMTP half of `mailvaultd` as a default
configuration builds it, with verification, the relay client, the webhook
poster and inbox encryption, and only the far ends replaced by ones that
read what they are sent and discard it. `BenchmarkSessions` in `app/daemon`
says exactly what differs from a default server. None of these runs in CI
or in `make check`: they take minutes and their numbers mean nothing on a
shared runner. Each row is named for what it varies and reports:

| Column | Meaning |
|---|---|
| `dest=fast`, `dest=slow` | Whether each destination answers at once or after 200 ms. |
| `route=` | Where the recipient delivers: `relay`, `webhook`, `inbox` or `all` three. |
| `size=` | The message. 24 MiB is the largest that every destination but an inbox takes. |
| `sessions=` | Senders at once: 1, 5 or 10. |
| `msgs/s` | Messages answered each second, all senders together. |
| `p50-ms`, `p95-ms`, `p99-ms` | How long one message took, from connecting to the reply after `DATA`. |
| `deferred-%`, `refused-%` | Messages answered `4xx` and `5xx`. Deferred is 0 unless something timed out or an inbox was full. |
| `peak-heap-MiB` | The most the Go heap held, garbage not yet collected included. |
| `peak-live-MiB` | The most of the Go heap that a collection found still in use: what the server was holding on to, without that garbage. "In use" above. |
| `peak-rss-MiB` | The most resident memory the process had. Linux only. "Peak memory" above. |
| `gc-cpu-ms/msg` | Processor time spent collecting garbage, for each message, as the Go runtime estimates it. |
| `B/op`, `allocs/op` | Memory allocated for each message, over its whole life, not held at once. |

For a short comparison before a rollout, hold the message size and number
of senders fixed. Run the shutdown test separately so the race detector
does not affect the timing measurements.

```sh
go test ./app/daemon -run '^$' -benchtime=30x -benchmem \
  -bench '^BenchmarkSessions$/dest=(fast|slow)/route=(relay|webhook|inbox|all)/size=1MiB/sessions=10$'
go test -race ./app/daemon -run '^TestRunDrainsActiveDelivery$' -count=10
```

Compare the slowest route you use with the time you allow for shutdown.
With all three destinations, the three 200 ms delays add up within a
single delivery. Repeat with larger messages and your own destination
latencies before choosing a grace period. The shutdown test holds one or
four deliveries open until the listener closes. It checks that each one
gets its final reply and that every subsequent transaction gets 421,
both on cancellation and on HTTP listener failure.

The memory columns are of the whole process, and the benchmark's own sender
and destinations run in it: about 25 MiB before any mail, and the same for
a small message as for a large one.

Four of the columns are memory, and they answer different questions.
`B/op` is everything allocated for one message over its life, most of it
free again a moment later: it says how hard the collector works, not how
much memory the server needs. `peak-live-MiB` is what a collection found in
use, the part it could not free; it is known only as of a collection, so a
peak between two of them is missed. `peak-heap-MiB` adds the garbage the
collector had not reached yet. `peak-rss-MiB` is what the operating system
had given the process, and it is the one a memory limit is compared with:
size a host by it.

## Backups and restoring

Everything the server stores is in the database, so a backup is a `pg_dump`.
It can be taken while the server runs.

```bash
pg_dump -Fc --exclude-table-data=inbox_messages "$DATABASE_URL" > mailvault.dump
```

`--exclude-table-data=inbox_messages` leaves the mail in inboxes out and
keeps the inboxes. [inbox.md](inbox.md#backups-and-restore) says why you
want that. Without it the dump holds the mail too, as ciphertext.

Use the `pg_dump` of the server's own major version. A newer one writes a
dump that an older `pg_restore` refuses (`unsupported version in file
header`) and that an older server rejects in part (`unrecognized
configuration parameter "transaction_timeout"`, from a version 18 client
into a version 16 server). Running it inside the database's container gets
the right one:

```bash
docker exec <postgres> pg_dump -U mailvault -Fc --exclude-table-data=inbox_messages mailvault > mailvault.dump
```

The dump does not hold what is in the server's environment. Keep these with
it:

| Keep | Why |
|---|---|
| `WEBHOOK_SIGNING_KEY`, `WEBHOOK_SIGNING_KEY_ID` | Receivers verify what is posted to them against the public half of this key. |
| `INTERNAL_TOKEN`, `REGISTRATION_TOKEN`, the relay's credentials | They can be replaced, but both roles and your users hold the old ones. |
| The TLS certificate and key | Unless you can have them issued again. |

Inbox keys are not on the server. Each is on the machine that made the
inbox, and its holder backs it up.

### Restoring

Restore into an empty database owned by the server's role, **before** any
`mailvaultd` is started against it. A daemon pointed at an empty database
creates the schema, and the restore then fails with `type
"domain_verification_status" already exists`.

```bash
psql -U postgres -c "CREATE ROLE mailvault LOGIN PASSWORD '<password>'"
psql -U postgres -c "CREATE DATABASE mailvault OWNER mailvault"
pg_restore -U mailvault -d mailvault --exit-on-error --single-transaction mailvault.dump
```

If a daemon did run first, add `--clean --if-exists`.

Then, before the server receives mail, move every inbox's sequence past what
readers may have seen ([inbox.md](inbox.md#backups-and-restore)):

```sql
UPDATE inboxes SET next_seq = next_seq + 1000000;
```

Start the build that took the backup, or a newer one. The dump carries the
version of its schema: a newer build migrates it forward when it starts, and
an older build refuses to start ([Upgrading](#upgrading)). `mailvault
whoami`, with a key from before the backup, shows that it worked.

A restore takes the server back to the moment of the dump. Of what happened
since:

- Accounts, domains and addresses added since are gone. Mail for them is
  refused with `550`, which a sender does not retry.
- API keys revoked since are valid again. Revoke them again.
- A domain that changed hands since is back with the account that held it.
- Inbox mail received since is gone, and with the option above all inbox
  mail is.
- Mail that was forwarded or posted is unaffected: none of it was stored.

## Upgrading

Back up first. The only way back from a migration is a restore.

The schema is upgraded by the first `all` or `api` process of the new build
to start. It holds a lock in the database while it does, so replicas started
together wait for one another and each migration is applied once. A
migration is one transaction: it is applied whole or not at all.

**Two roles.** Upgrade the `api` role first, then the `smtp` role: only the
`api` role migrates. While the `api` role is down the `smtp` role answers
`451` to every recipient and senders retry, so mail is delayed and not lost.

**Stopping a server.** On `SIGTERM`, `SIGINT` or a listener failure, the
daemon drains SMTP first, then HTTP. SMTP stops accepting connections and
answers new `MAIL FROM` commands on existing connections with `421 4.3.2`.
Transactions already started can finish within `SHUTDOWN_TIMEOUT` (15 seconds
unless set). A delivery that
is still under way at that moment is cut off before its reply, so the sender
keeps the message and sends it again, and what had already been delivered
is delivered twice: [delivery.md](delivery.md#duplicates) says what a
duplicate is for each destination. A delivery may take as long as
`SMTP_DELIVER_TIMEOUT` (90 seconds unless set). To stop without cutting one
off, set `SHUTDOWN_TIMEOUT` above it, and give the process that long to
exit: the HTTP server gets the same time again after the SMTP one, so allow
twice `SHUTDOWN_TIMEOUT` in `docker stop -t` or systemd's `TimeoutStopSec`.

**Two versions at once.** A process that is already running is not stopped
by a migration, and does not look at the version of the schema again.
Whether an older build keeps working against a newer schema depends on what
the migration changed, and no release promises it. Stop the old `all` or
`api` processes before the new one starts.

**An older build against a newer database** does not start:

```
applying migrations: running migrations up: no migration found for version 8: ...
```

`DATABASE_MIGRATE=false` starts it anyway, with no check of the schema at
all. [inbox.md](inbox.md#upgrades-and-rollbacks) says what that costs across
one migration.

**A migration that fails.** The daemon logs `daemon failed`, with the SQL of
the migration and PostgreSQL's own error at the end of the line, and exits.
The migration's changes are undone, but `schema_migrations` is left at the
version that failed with `dirty = true`, and every later start stops with:

```
Dirty database version 7. Fix and force version.
```

`mailvaultd` has no command for that. Remove what made the migration fail,
then set the row back by hand to the last version that was applied, here 6,
and start again:

```sql
UPDATE schema_migrations SET version = 6, dirty = false;
```

If it was the first migration that failed (version 1), delete the row
instead: `DELETE FROM schema_migrations;`.

**Going back.** There is no downgrade. The `*.down.sql` files in
`gateways/repository/pg/migrations` are for tests: the daemon never runs
them, and several destroy data. `000004` drops the inbox tables with the
mail in them, `000002` deletes every address that forwards to no mailbox,
and `000007` turns `superseded` claims into `failed` ones and drops open
contests. To go back, restore the backup taken before the upgrade and start
the old build.

**From `v0.1.0`.** This is not an upgrade: `v0.1.0` is another program with
another schema, and `mailvaultd` does not start against its database. Give
it an empty one. [CHANGELOG.md](../CHANGELOG.md) says how the two differ.

### What the migrations do

No version has been released, so a new installation applies all of these to
an empty database, where they take no time. The last column is for a
database that followed `main` and already has data.

| Migration | Adds | On a database that already has data |
|---|---|---|
| `000001` | The `pgcrypto` extension, accounts, API keys, domains, addresses | |
| `000002` | Endpoints | Reads every address once, with the table locked. |
| `000003` | A rule that a catch-all does not forward to a mailbox | The same. It fails if such a catch-all exists: change those addresses first. |
| `000004` | Inboxes and the mail in them | Builds an index on addresses, and writes to them wait. |
| `000005`, `000006` | An edit counter on endpoints and on addresses | Nothing is rewritten. |
| `000007` | The `superseded` status and the record checks on domains | Reads every domain once, with the table locked. |

None of them rewrites a table or changes what is stored. None sets a lock
timeout: a migration that needs a table waits behind any long transaction
on it, and other queries wait behind the migration.

## Reading the log

The log is the only place the server says what it did with a message. There
are no metrics and no delivery history. It is written to stdout as
`key=value` text at level `info`; `LOGGING_TYPE=json`, `LOGGING_LEVEL` and
`LOGGING_STDERR` change that ([`.env.example`](../.env.example)).

No line carries the content of a message, the local part of a recipient or
the URL of an endpoint. No id ties the lines of one message together: the
lines of one SMTP session have the same `remote_ip` where they have one, and
follow one another.

### A sender was answered 451

| At | Line | Fields | What happened |
|---|---|---|---|
| `RCPT TO` | `WARN recipient rejected` with `reason=no_live_sink`, after `WARN recipient has no live sink` | `domain`; `address_id` | The address has no mailbox to forward to, no inbox and no verified endpoint. Its owner has to give it one. |
| `RCPT TO` | `WARN recipient rejected` with `reason=internal` | `domain` | The lookup failed: the database did not answer, or for the `smtp` role the `api` role did not (`API_URL`, `INTERNAL_TOKEN`). |
| `RCPT TO` | `WARN recipient rejected` with `reason=domain_contested` | `domain` | A contest is open ([domains.md](domains.md)). The reply is `451 4.7.1`. |
| `DATA` | `WARN message tempfailed by verification` | `score` | A check could not finish. The `INFO verify: pipeline complete` line above it has `spf`, `dkim`, `dmarc`, `dnsbl` and `rspamd`: look for `temperror`. It is usually DNS. |
| `DATA` | `ERROR delivery failed` | `routes`, `error` | A delivery failed. `error` says `temporary` for a `451` and `permanent` for a `554`, and names the relay or `endpoint or inbox`. The lines above it say which one: see below. |
| `DATA` | `ERROR reading message failed` | `error` | The connection broke or timed out while the message was being sent. |

The other values of `reason` (`recipient_not_found`, `domain_not_found`,
`domain_not_verified`, `invalid_address`) are `550` replies.

A sender that is not answered at all was refused when it connected, and the
connection was closed without a reply: `WARN smtp connection refused: ...`,
which names the rate limit, the connection cap or the cap for one address.

A sender refused for not using TLS (`530`) leaves a line only at
`LOGGING_LEVEL=debug`: `mail from refused: tls required`.

### An endpoint, an inbox or the relay failed

| Line | Fields | What happened |
|---|---|---|
| `WARN endpoint post failed` | `endpoint_id` | The endpoint could not be reached: DNS, connect, TLS or the timeout. |
| `WARN endpoint rejected delivery` | `endpoint_id`, `status` | The endpoint answered, and not with `2xx` or `410`. |
| `WARN endpoint outcome failed` | `endpoint_id`, `status` if it answered | Written once for each endpoint that failed, `410` included. |
| `WARN inbox deposit failed` | `inbox_id`, `reason`, `cause`, `size` | `reason` says why: the inbox is full, the message is over the inbox's limit, the inbox is gone, or storage did not answer. [inbox.md](inbox.md#logs) lists `cause`. |
| `WARN relay outcome failed` | `destination_index`, `code` | The relay refused one destination with that SMTP code. |
| `ERROR delivery failed` with `relay temporary failure: relay: ...` | `error` | The relay could not be reached or the transaction broke. The text has the reason, such as `connection refused`. |

An endpoint also keeps its own count. `mailvault endpoint list` shows the
failures in a row and the last error to the account that owns it, and `GET
/v1/endpoints` returns `consecutive_failures`, `last_failure_at`,
`last_success_at` and `last_error`. Nothing disables an endpoint that keeps
failing. An API key sees one account only, so for every account at once, ask
the database:

```sql
SELECT id, user_id, name, consecutive_failures, last_failure_at, last_error
FROM endpoints WHERE consecutive_failures > 0 ORDER BY last_failure_at DESC;
```

The relay has no such record. Its failures are in the log and nowhere else.

## Recovering an account

An account's API keys are the only way in to it, and each is shown once, when
it is made. Someone who never received the answer to `register`, or who lost
or revoked every key, cannot get back in through the API: there is no
password, and the email cannot be registered a second time. Whoever operates
the server can issue that account a new key:

```bash
mailvaultd issue-key you@example.com              # the key is named "recovery"
mailvaultd issue-key you@example.com "new laptop" # or as you name it
```

Run it with the server's own configuration in the environment, where `ROLE`
is `all` or `api`: it checks that configuration as the server does when it
starts, and of it uses `DATABASE_URL` alone. In a container
that is `docker exec <container> mailvaultd issue-key you@example.com`. The
key is printed on stdout and nothing else is, so it can be piped to where it
is going; what is said about it goes to stderr. It shows up in `mailvault keys
list` like any other key, and nothing the account already had is revoked: a
key that leaked still has to be revoked by its holder. If the key cannot be
written to stdout the command fails and names the key it made, which nobody
has: run it again, and have the holder revoke the first.

The command does not check who is asking. Confirming that the request comes
from the account's holder is yours to do before you run it.
