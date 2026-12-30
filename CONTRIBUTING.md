# Contributing to MailVault

Thank you for wanting to improve MailVault. This page is what you need to
build it, test it and send a change.

Read the [code of conduct](CODE_OF_CONDUCT.md) and [how decisions are made](GOVERNANCE.md).

## Reporting a vulnerability

Do not report a suspected vulnerability in an issue or a pull request: both
are public. Report it privately, as [SECURITY.md](SECURITY.md) describes.

## What you need

- **Go 1.27.5 or later**, the version in `go.mod`.
- **Docker**, for the full test suite and for a local database. The short
  suite needs neither.
- **golangci-lint v2.16.0**, installed from
  [its releases](https://golangci-lint.run/docs/welcome/install/). `make lint`
  refuses any other version, because a different version reports different
  findings from the ones CI reports.

`govulncheck` is built for you, at the version the `Makefile` names, the
first time a target needs it.

## Build and run

```bash
make build      # build/mailvaultd, the server, and build/mailvault, the CLI
```

The README's [quick start](README.md#run-it-locally) takes it from there to
a running server and a first CLI command. To build the image:

```bash
docker build -t mailvault .
```

## The checks

CI runs these same targets, so a change that passes them here passes there.

| Command | What it checks | Needs Docker |
|---|---|---|
| `make test` | The short suite, with the race detector. Skips every test that needs a database. | no |
| `make test-full` | Everything, with the race detector, against throwaway PostgreSQL 16 containers the tests start and remove themselves. Writes `coverage.out` and prints the total. | yes |
| `make lint` | `golangci-lint run ./...` with `.golangci.yml`. | no |
| `make modules` | `go mod verify`, and that `go.mod` and `go.sum` are what `go mod tidy` would write. | no |
| `make vuln` | Builds both executables, as `make build` does and as a release does, and scans all four with `govulncheck`. Any finding fails. | no |
| `make vuln-source` | Scans the source, tests included. Findings are printed and do not fail; a scan that cannot run does. | no |
| `make consumer` | The Go client and both executables, fetched and built the way a module outside this repository does: `go get` and `go install` in an empty module with a module cache of its own, against this tree packed as a module proxy serves it. It also compiles the example program of [docs/api.md](docs/api.md). Needs no network. | no |
| `make demo` | The walkthrough of [examples/local](examples/local/README.md), from start to finish: three containers, a server, an account, a verified domain, a message forwarded and one kept in an inbox. It removes what it made. | yes |
| `make check` | All of the above. | yes |

The three scans answer different questions, and can disagree about the same
dependency:

- **An executable from `make build`** has its symbol table. `govulncheck`
  reports a vulnerability only when the function that has it was linked in,
  so a finding is code that runs.
- **An executable built as a release is** (`-s -w`) has none. `govulncheck`
  then reports every known vulnerability of every module in the binary,
  whether anything calls it or not. This is what anybody sees who scans a
  downloaded release, so it is part of the gate: a dependency with a known
  vulnerability is upgraded even when the first scan says the fault is out
  of reach.
- **The source scan** follows calls from the code, tests included, and so
  also covers modules that only tests import and no executable carries.

One test, while you work on it:

```bash
go test ./domain/routing/ -run TestListAddresses -v
```

A test that needs PostgreSQL skips itself under `-short`, so `make test`
passing says nothing about the repositories or the end-to-end tests: run
`make test-full` before you open a pull request.

Tests sit beside the code, one file for each thing the package does, named
for it: in `app/smtpd`, `session_test.go` is the SMTP conversation,
`listener_test.go` the connection limits and `require_tls_test.go` the TLS
requirement. A regression test goes in the file of the behaviour it
protects, in the same commit as the fix. What several of a package's test
files share (fakes, a server to talk to) is in the one named for the
package, such as `api_test.go`, or in a `_harness_test.go`.

A test that depends on timing is worth running many times, with the machine
busy, before it is trusted:

```bash
go test ./app/cli/ -run TestInboxWait_RetriesTooManyRequestsInsideTheBudget -count=100
```

A test that fails one time in a few hundred has a cause. Find it before
changing a deadline: a longer one usually hides the race.

`internal/mailaddr` has fuzz targets. `make test` runs them on their saved
inputs; to let one search for new ones:

```bash
go test ./internal/mailaddr -run '^$' -fuzz FuzzNormalizeDomain -fuzztime 1m
```

## Where things are

```
cmd/            the two executables: mailvaultd and mailvault
app/api         the HTTP API
app/smtpd       the SMTP listener
app/daemon      configuration and wiring of the server
app/cli         the mailvault command
domain/         the rules, one package per use case, with the interfaces they need
gateways/       what implements those interfaces: PostgreSQL, the relay, HTTP
pkg/mailvault   the Go client for the API, which the CLI is built on
internal/       helpers shared by the above, and test support
docs/           the guides: running a server, the CLI, the API, each feature in depth
examples/local  a database, a DNS server and a mailbox to run the server against
```

To watch a change handle real mail, [examples/local](examples/local/README.md)
is the short way: it needs Docker and no domain of your own.

A rule belongs in `domain/`; `app/` translates a protocol into a call to it
and `gateways/` gives it somewhere to store or send. The database schema is
in `gateways/repository/pg/migrations`, embedded in the server and applied
when it starts. A migration that has shipped is never edited: add a new one,
with `make migration/create NAME=what_it_does`, which needs the
[`migrate` CLI](https://github.com/golang-migrate/migrate).

## What has to stay true

These are the properties the rest is built on. A change may move the code
that keeps one of them; it may not stop keeping it.

- **`250` after `DATA` means every sink of every recipient took the
  message.** The server has no queue: it delivers inside the SMTP
  transaction, and that one reply is all that decides whether the sender
  tries again. Inboxes and endpoints go first and the relay last, because
  only the first two can recognise a repeat. Anything that may work later is
  a `451`, never a `250` with the failure logged.
  [docs/delivery.md](docs/delivery.md), `forward.Deliver`.
- **What each sink keeps.** Forwarding and endpoints keep no mail: the
  message is gone when the transaction ends, and what an endpoint leaves is
  its health, not its payload. An inbox keeps ciphertext it cannot read,
  encrypted in the process that received the message, until it expires. No
  path stores a message in the clear.
  [docs/inbox.md](docs/inbox.md), [docs/webhooks.md](docs/webhooks.md).
- **A retry must be safe.** A sender that gets `451` sends the whole message
  again, so storing it in an inbox twice keeps one copy, and a post to an
  endpoint carries the same idempotency key every time. The same goes for
  what the server repeats itself: a verification recorded twice, a domain
  recheck, a migration run again.
- **A write decides on the row it writes, not on what was read before.**
  Addresses and endpoints carry a `version`, and an edit based on an old one
  is refused with `409` and writes nothing. Whatever depends on a slow step,
  a DNS answer or an endpoint's handshake, is written only if the row is
  still the one the step looked at, in the same statement. A check followed
  by a separate write, with nothing holding the row in between, is a race,
  and the PostgreSQL tests in `gateways/repository/pg` run the two sides at
  once to show it.
- **Both ends of a contract change in one commit, with a test where they
  meet.** `pkg/mailvault` and the CLI are tested against the real router
  (`internal/apitest`), and the `smtp` role against the real internal API.
  What a receiver of a webhook depends on, the payload and its signature, is
  pinned in `internal/hookpayload` and `internal/websign` and described in
  [docs/webhooks.md](docs/webhooks.md). Error codes, CLI exit codes and JSON
  field names are part of the contract: a test that pins one is changed on
  purpose, with the documentation, and with a line in the changelog.
- **Logs name things by id.** No message content, no API key or
  verification token, no email address of a sender or a recipient (a refused
  recipient is logged by its domain alone) and no endpoint URL. An error
  whose text could carry one of those is logged as a label from a fixed list
  instead (`internal/safecause`), or not at all.

## Sending a change

1. For a change to behaviour or to the API, an issue first is worth the
   time: it settles the approach before the work is done. A fix for an
   obvious bug needs none.
2. Branch from `main` and keep the pull request to one change.
3. For a bug, start with a test that fails because of it, and keep that test:
   it is what stops the bug coming back. For a feature, the tests say what it
   does.
4. Run `make check`.
5. Update what the change makes untrue: `README.md`, `docs/`,
   `.env.example` for a setting. If someone who runs or uses MailVault would
   notice the change, add a line under "Unreleased" in
   [CHANGELOG.md](CHANGELOG.md).
6. Write the commit subject the way the history does, a type and a scope and
   then what the change does: `fix(smtp): keep one source from holding every
   connection by default`.
7. In the pull request, say what was wrong or missing, what you changed, and
   how you checked it.

## Releases

A release is a tag on `main`: `vMAJOR.MINOR.PATCH`, or
`vMAJOR.MINOR.PATCH-rc.N` for a candidate. `.goreleaser.yaml` says what it
is made of: `mailvaultd` and `mailvault` for Linux and macOS, on amd64 and
arm64, one archive each, with `checksums.txt` and notes listing the commits
since the previous tag.

To see all of it before there is a tag, with
[goreleaser v2.13.3](https://goreleaser.com/getting-started/install/)
installed:

```bash
make release-snapshot     # builds into dist/, publishes nothing
```

It builds once and then checks the files it built, which is
`make release-verify` on what is in `dist/`: there are eight archives and
`checksums.txt` names exactly those, every sum holds, every archive has its
executable and the documents with no link leading out of it, every
executable was built for the system its archive names, the ones for your
machine run and say their version, and `govulncheck` finds nothing in any of
the eight. `scripts/release-verify.sh` is the list.

The release workflow does the same for a pushed tag, in three jobs:

1. **ci** runs everything a pull request has to pass, on the tag's commit.
2. **build** runs `make release-tag-check` and `make release-build`: the
   same build, for the tag, checked the same way. It can read the
   repository and nothing more.
3. **draft** takes the files the build job checked, sees that they arrived
   whole, and uploads them to a **draft** release. It is the only job that
   can write, and it runs no code from the repository.

Nothing is built after the check, so what was checked is what is uploaded.
Nothing is public until a maintainer reads the draft and publishes it. Only
maintainers push tags.

### Cutting one

```bash
git switch main && git pull --ff-only
make check                              # what CI runs
make release-snapshot                   # the release, built and checked; try dist/*/mailvault
make release-tag-check TAG=vX.Y.Z       # the tag may be pushed
git tag -s vX.Y.Z -m vX.Y.Z
make release-build                      # what the workflow will build; read dist/CHANGELOG.md
git push origin vX.Y.Z                  # cannot be taken back: see below
```

`make release-build` is the one step that writes the release notes, so it is
where they are read before they are public. It needs the tag and a tree
with nothing uncommitted. A tag that is wrong at this point is still only
on this machine: `git tag -d vX.Y.Z`.

Before the tag of a release that is not a candidate, move what is under
"Unreleased" in [CHANGELOG.md](CHANGELOG.md) to a section for the version,
headed `## vX.Y.Z - YYYY-MM-DD`, in a change of its own. `make
release-tag-check` refuses the tag until that heading is there. A candidate
leaves the changelog as it is.

When the workflow has finished, read the draft: the notes, eight archives
and `checksums.txt`. The notes are the commits since the previous tag and
how to install: put the changelog's section for the version above them. Download one archive, check it against `checksums.txt`
as the notes say, and run it. Then publish the draft, and check what a user
now gets:

```bash
make consumer-published VERSION=vX.Y.Z   # go get and go install, from the public proxy
make consumer-published VERSION=latest   # after a release that is not a candidate
```

### What cannot be taken back

**Pushing the tag publishes the Go module.** The first `go get` of the
version, by anyone, makes the module proxy keep that commit under that
version for good. Deleting the tag, moving it or deleting the release does
not change what `go get` gives. So a version is used once: when something is
wrong with it, the next one is cut (`-rc.2` after `-rc.1`, `vX.Y.Z+1` after
`vX.Y.Z`), and the tag stays where it is. `make release-tag-check` refuses a
version the proxy already serves from another commit. That is also why
`v0.1.0`, the implementation this one replaced, is never tagged here.

The archives are different: they are public only when the draft is
published.

| What happened | What to do |
|---|---|
| The workflow failed for a reason outside the code: a runner, the network, the vulnerability database unreachable. | Run the failed jobs again. On one machine, two builds of a tag give the same checksums. |
| It failed in **ci** or **build** because of the code, or `govulncheck` found something. | There is no draft and no archive is public. Fix it on `main` and tag the next version. Leave the tag. |
| The draft exists and is wrong. | Delete the draft: `gh release delete vX.Y.Z` (the tag stays). Then the same: fix, and tag the next version. The **draft** job refuses to write over a release that exists. |
| A published release is bad. | Do not replace its files: people have checked them against its `checksums.txt`. Say so at the top of its notes, cut the next version with the fix, and add `retract vX.Y.Z` with the reason to `go.mod` in that version, so that `go get` skips the bad one and tells whoever has it. |

Someone who installed a bad release goes back by running the executable of
the release before it. A server that has already started on the bad one may
have migrated its database: [docs/running.md](docs/running.md) says what a
migration does and how to go back.

### The first regular release

The first candidate, `v0.2.0-rc.1`, is public. After publishing each new
candidate, update the download links and pinned commands and run
`make consumer-published VERSION=<tag>` against the public proxy.
For `v0.2.0`, make changes 2 and 3 in the last commit before tagging,
alongside the dated changelog section. `make release-tag-check` refuses
the tag while the README still says "Status: pre-release".

1. **The release badge.** Once the regular release is public, add this to the README:

   ```markdown
   [![Release](https://img.shields.io/github/v/release/mailvault/mailvault)](https://github.com/mailvault/mailvault/releases/latest)
   ```
2. **Installing without building.** Replace the "Status: pre-release" note
   in the README and update the archive names and links in [docs/cli.md](docs/cli.md):

   ```bash
   # the CLI, from a release (Linux and macOS, amd64 and arm64)
   curl -LO https://github.com/mailvault/mailvault/releases/download/vX.Y.Z/mailvault_X.Y.Z_linux_amd64.tar.gz
   tar -xzf mailvault_X.Y.Z_linux_amd64.tar.gz && ./mailvault version

   # or with Go
   go install github.com/mailvault/mailvault/cmd/mailvault@latest
   ```

   The server is `mailvaultd_X.Y.Z_<os>_<arch>.tar.gz` on the same page, with
   `.env.example` and the guides inside.
3. **Pinned install commands.** The README, [docs/cli.md](docs/cli.md)
   and [docs/api.md](docs/api.md) pin the candidate because
   `@latest` is `v0.1.0`, the implementation this one replaced. That stops
   being true when `v0.2.0` is published, and not before: a candidate such
   as `v0.2.0-rc.1` is a pre-release, which `@latest` never prefers to a
   release, so for a candidate the commands name its tag. Check with
   `make consumer-published VERSION=latest`, which fails until `@latest`
   is this implementation.

The project is under the [MIT license](LICENSE).
