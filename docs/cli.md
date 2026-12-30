# The `mailvault` CLI

`mailvault` is the command-line client for a running server. It manages
domains, forwarding addresses, inboxes and API keys over the same REST API the server
exposes — it never talks to the database.

## Installing

Download `checksums.txt` and the archive for your system from
[v0.2.0-rc.2](https://github.com/mailvault/mailvault/releases/tag/v0.2.0-rc.2).
Choose `mailvault` for the CLI or `mailvaultd` for the server. Both are
available for Linux and macOS on amd64 and arm64. In a fresh directory,
verify the download before extracting it. For example, on Linux amd64:

```bash
sha256sum --check --ignore-missing checksums.txt
tar -xzf mailvault_0.2.0-rc.2_linux_amd64.tar.gz
./mailvault version
```

On macOS use `shasum -a 256 --check --ignore-missing checksums.txt`.
With Go 1.27.5 or later you can also install the same candidate from source:

```bash
go install github.com/mailvault/mailvault/cmd/mailvault@v0.2.0-rc.2
```

or build it in a checkout of this repository:

```bash
make build          # builds build/mailvaultd and build/mailvault
```

The examples below call it `mailvault`: `go install` puts it in `$(go env
GOPATH)/bin`, which has to be on your `PATH`; from a checkout, put
`build/mailvault` there or write `./build/mailvault`.

Until `v0.2.0` is released, the version has to be named:

- **`@main`** follows development. Pin a tag or `@<commit>` for repeatable builds.
- **`@latest`, or no version at all, does not work.** It selects `v0.1.0`,
  an earlier implementation published under this module path that has no
  `cmd/mailvault` and no `pkg/mailvault`, and the command fails with `does
  not contain package`. [CHANGELOG.md](../CHANGELOG.md) says how the two
  differ. A release candidate, `v0.2.0-rc.2`, also has to be asked for by
  name: `@latest` never selects a pre-release over a release.

`mailvault version` says which build it is, and `mailvaultd --version` does
the same for the server.

## First run

Register an account on your server, or log in with a key you already have:

```bash
mailvault register --api-url https://mail.example.com --email you@example.com
# or
mailvault login --api-url https://mail.example.com
```

Either one stores the API URL and key in `$XDG_CONFIG_HOME/mailvault/config.json`
(`~/.config/mailvault/config.json` by default), created `0600`. Later commands
need no flags. If the file's permissions ever widen, the CLI refuses to read
it rather than use a key other local users can see.

A server with `REGISTRATION_TOKEN` set needs `--token` on `register`.

The server shows a key once, so `register` treats storing it and printing it
as two separate things. It stores the key first, before it writes anything,
and prints it whatever happened to the first. If the config file cannot be
written, the key is still on stdout (exit 2). If stdout cannot be written, a
closed pipe or a full disk behind a redirect, the key is already stored and
later commands use it (exit 1): the account exists, and registering again is
refused (exit 5) with a note on how to reach it. If both fail the key is
gone and the email is taken: whoever runs the server can issue the account
another with [`mailvaultd issue-key`](running.md). `keys new` stores
nothing, so when its output cannot be written it exits 1 and names the key
to revoke. No command writes a key to stderr.

These commands, and `mailvaultd issue-key`, are not ended by a pipe whose
reader has gone, as a listing is: they report the write that failed and
exit 1.

## Forwarding your first address

```bash
mailvault domain add example.com
```

That prints the TXT record to publish:

```
domain:  example.com
id:      <id>
status:  pending

Publish this DNS TXT record to prove the domain is yours:

  name:   _mailvault.example.com
  value:  mailvault-verify=<token>

Then run:  mailvault domain verify example.com
```

Once DNS has propagated:

```bash
mailvault domain verify example.com
mailvault addr add hi@example.com --to you@gmail.com
```

Leave the TXT record in your zone after the domain is verified. Removing it
breaks nothing by itself, but it is what answers another account that claims
your domain: see [domains.md](domains.md).

Mail to `hi@example.com` now forwards to your real mailbox. A catch-all is
written the way you would send to it, and delivers to endpoints and inboxes,
never to a mailbox, because it accepts every local part anyone invents (see
[webhooks.md](webhooks.md)):

```bash
mailvault addr add @example.com --endpoint prod
```

## Reading mail from an inbox

```bash
mailvault inbox add main                        # makes a key here, uploads the public half
mailvault addr add @example.com --inbox main
SINCE=$(mailvault inbox cursor main)
# ... mail is sent to any-name@example.com ...
mailvault inbox wait main --to any-name@example.com --since "$SINCE" --output json
```

Mail in an inbox is stored encrypted to a key only you hold; we cannot decrypt
what we store. It is kept for a limited time, 7 days by default. Back up the key
file: without it the mail cannot be read by anyone.
[inbox.md](inbox.md) is the guide.

## Every command

```
mailvault register --email <you@example.com> [--token <registration token>]
mailvault login [--api-key <key>] | logout | whoami | version
mailvault keys list | new <name> | revoke <key-id> [--force]
mailvault domain add <domain> | list | show <domain> | verify <domain> | rm <domain>
mailvault addr add <address> --to <dest> | list [--domain <domain>] | show <address>
mailvault addr set <address> [--to <dest>] [--enable|--disable] | rm <address>
mailvault addr add <address> --inbox <name|id>
mailvault addr set <address> --inbox <name|id> | --no-inbox
mailvault addr add <address> --endpoint <name|id>
mailvault endpoint add <name> --url <url> [--key age1...] [--format json|raw] [--no-encrypt]
mailvault endpoint list | show <name|id> | verify <name|id> | rm <name|id>
mailvault endpoint update <name|id> [--url <url>] [--key age1...] [--format json|raw]
mailvault inbox add <name> [--recipient age1...] | list | show <name|id> | rm <name|id> [--force]
mailvault inbox cursor <name|id>
mailvault inbox messages <name|id> [--to <address>] [--since <seq>] [--limit <n>]
mailvault inbox read <name|id> <seq> [--identity <file>]
mailvault inbox wait <name|id> [--to <address>] [--since <seq>] [--wait 2m] [--consume] [--identity <file>]
mailvault inbox drop <name|id> <seq>
```

`mailvault <command> --help` has each one's flags, and `mailvault completion`
prints a completion script for your shell. Endpoints are covered in
[webhooks.md](webhooks.md) §9, inboxes in [inbox.md](inbox.md).

Domains and addresses are named, not addressed by UUID: `example.com` and
`hi@example.com` work wherever an id does. API keys are the exception — they
are revoked by id, because key names are not unique.

A domain's name can be written any way it can be added: `Example.COM.` is
`example.com`, and an international name is the same domain in Unicode and
in the Punycode the server stores and prints, so `bücher.example` and
`xn--bcher-kva.example` name one domain in every command.

`keys list` shows when each key was last used, to the minute: a key in
constant use is recorded once a minute, not once a request, so the time shown
can be up to a minute behind.

An account has no password, so its keys are the only way in. Revoking the
last one would leave nobody able to sign in to it, and the server refuses:
`DELETE /v1/keys/{id}` answers `409 last_key` and revokes nothing. `keys
revoke` then asks before going ahead, or takes `--force` where there is no
terminal to ask on; over HTTP the same choice is `?force=true`. That is there
for a leaked key that happens to be the only one. To replace a key, create the
new one with `keys new`, `login` with it, and revoke the old one last. An
account left with no key is [recovered by whoever runs the
server](running.md#recovering-an-account).

## Scripting

`--output json` prints the API's own JSON to stdout and nothing else; every
message, prompt and error goes to stderr. The exception is `inbox read` and
`inbox wait`: the API returns ciphertext, so what they print is the decrypted
payload (the `json` format of [webhooks.md](webhooks.md) §2) with
`seq` and `inbox` added. Exit codes are stable:

| Code | Meaning |
|---|---|
| 0 | success |
| 1 | unexpected error |
| 2 | bad usage, or an unusable config file — nothing was sent |
| 3 | the API key was missing or refused |
| 4 | no such domain, address, key, inbox or message |
| 5 | it already exists, or it was changed by someone else while the command ran — nothing was written |
| 6 | the server rejected the input |
| 7 | network failure, server error, or DNS lookup unavailable — retryable |
| 8 | the domain's verification TXT record was not found |
| 9 | nothing arrived in the inbox before `--wait` passed |
| 10 | the endpoint did not complete its verification handshake |
| 11 | the domain's TXT record was found, but another account holds the domain and its record is missing: keep yours published and verify again after the time in the message |

Code 8 is separate from 6 so a script polling `domain verify` can tell "DNS
has not propagated yet" from "that domain name is wrong":

```bash
until mailvault domain verify example.com; do
  [ $? -eq 8 ] || exit 1   # anything but "record not found yet" is fatal
  sleep 60
done
```

Code 10 is separate from 8 for the same reason: `endpoint verify` failing
means your own HTTP endpoint was unreachable or did not echo the challenge,
which waiting for DNS will not fix. With `--output json` the two are
`verification_failed` and `endpoint_not_verified`.

Code 11 (`domain_contested`) is a wait of days, not minutes, and the loop
above stops on it. [domains.md](domains.md) explains what is being
waited for.

Removing a domain or address asks for confirmation on a terminal and requires
`--force` without one, so a script has to state its intent.

## Settings

| Flag | Environment | Default |
|---|---|---|
| `--api-url` | `MAILVAULT_API_URL` | from the config file |
| `--api-key` | `MAILVAULT_API_KEY` | from the config file |
| `--config` | `MAILVAULT_CONFIG` | `$XDG_CONFIG_HOME/mailvault/config.json` |
| `--output` | `MAILVAULT_OUTPUT` | `text` |
| `--timeout` | — | `30s` |
| `--insecure` | `MAILVAULT_INSECURE` | `false` |

A flag beats the environment, which beats the config file, so CI never needs
to write to disk.

`MAILVAULT_INBOX_IDENTITY` holds an inbox's secret key itself
(`AGE-SECRET-KEY-1…`), for `inbox read` and `inbox wait` where there is no key
file. `--identity <file>` beats it, and it beats the key file in
`inboxes/<name>.key` beside the config file.

Plain `http` to anything but localhost is refused: the API key is a bearer
credential, and sending one in the clear is how it leaks. `--insecure` lifts
that when the connection is already protected by something else, such as a
tunnel. `MAILVAULT_INSECURE` is read as a boolean rather than tested for
presence, so `MAILVAULT_INSECURE=false` leaves the refusal in place, and an
explicit `--insecure=false` overrides the environment.
