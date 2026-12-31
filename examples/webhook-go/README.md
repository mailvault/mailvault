# Receive encrypted webhooks with Go

Run the local test with synthetic keys and messages:

```bash
go test -race -v ./examples/webhook-go
```

The test verifies the `endpoint.verify` challenge, age-encrypted deliveries in
both formats (without logging private keys, addresses, or message content),
duplicate handling via `X-MailVault-Idempotency-Key`, key rotation, and
rejected requests.

To run the receiver locally, pass the age identity on stdin so the private key
stays out of command arguments and history:

```bash
MAILVAULT_KEYS_URL=https://api.mailvault.sh/.well-known/mailvault-webhook-keys \
LISTEN_ADDR=127.0.0.1:8080 \
MAILVAULT_VERIFY_ENDPOINT=prod \
MAILVAULT_RECIPIENTS=hi@example.com \
go run ./examples/webhook-go < key.txt
```

| Variable | Meaning |
|---|---|
| `MAILVAULT_KEYS_URL` | Where to fetch the signing keys. Defaults to the URL above. |
| `LISTEN_ADDR` | Defaults to `127.0.0.1:8080`. |
| `MAILVAULT_VERIFY_ENDPOINT` | Name of the endpoint whose challenge is answered. Unset, every challenge is refused. |
| `MAILVAULT_RECIPIENTS` | Comma-separated addresses to accept deliveries for. Unset, any recipient is accepted. |

Set `MAILVAULT_VERIFY_ENDPOINT` only while you add and verify the endpoint,
and restart without it once `mailvault endpoint verify prod` succeeds. One key
signs for every account on a MailVault server, so a correctly signed challenge
can be for an endpoint that someone else pointed at your URL. Echoing its
token would let their mail reach your handler. A name can be guessed, so the
receiver also answers a single token per run: the first one it sees for that
name. If `endpoint verify` fails with the variable set, someone else's
challenge got there first. Restart and verify again, and restart as well after
changing the endpoint's URL, which mints a new token.

`MAILVAULT_RECIPIENTS` is the second check: a delivery for any other address
gets `403`. A `raw` delivery is the message alone and names no recipient, so
it is refused too while the list is set. Leave the list unset for an endpoint
that uses `--format raw`.

The [receiver](main.go) listens on `POST /mailvault` and:

- checks the signature header and its 5-minute window before reading the
  body, and the Ed25519 signature before decryption;
- refetches the keys on an unknown `k=`, at most once a minute, and when its
  copy is over an hour old, so a retired key stops verifying. An answer with
  no usable key never replaces the keys it has. If refetching keeps failing,
  the old keys are used, and logged as such, for at most a day;
- accepts both formats and hands `raw` deliveries to the handler as RFC822
  bytes;
- answers `503` to an attempt that arrives while another with the same
  idempotency key is still being handled, so the sender retries and a failed
  first attempt loses nothing;
- holds each signature to the idempotency key it first arrived with, so a
  captured request resent under another key inside the window is a duplicate.

Deduplication keys are kept in memory, for demonstration only. See
[receiving webhooks](../../docs/webhooks.md).
