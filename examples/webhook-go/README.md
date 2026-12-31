# Receive encrypted webhooks with Go

Run the local test with synthetic keys and messages:

```bash
go test -race -v ./examples/webhook-go
```

The test verifies the `endpoint.verify` challenge, one age-encrypted delivery
(without logging private keys, addresses, or message content), duplicate
handling via `X-MailVault-Idempotency-Key`, key rotation, and rejected
requests.

To run the receiver locally, pass the age identity on stdin so the private key
stays out of command arguments and history:

```bash
MAILVAULT_KEYS_URL=https://api.mailvault.sh/.well-known/mailvault-webhook-keys \
LISTEN_ADDR=127.0.0.1:8080 \
go run ./examples/webhook-go < key.txt
```

The [receiver](main.go) listens on `POST /mailvault`, checks the Ed25519
signature (5-minute window, refetching on unknown `k=`) before decryption, and
keeps deduplication keys in memory for demonstration only. See
[receiving webhooks](../../docs/webhooks.md).
