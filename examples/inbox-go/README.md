# Open an encrypted message with Go

Run from a source checkout with the CLI configured for your test account.
Supply `MAILVAULT_API_URL` and `MAILVAULT_API_KEY` to the Go client through
your secret manager. Keep the key out of command history. Use a verified
domain, an inbox named notes and an alias pointing to it.

```bash
id=$(mailvault inbox show notes --output json | jq -er .id)
before=$(mailvault inbox cursor notes)
# Have your test app send a message to the alias now.
go run ./examples/inbox-go "$id" login@example.com "$before" \
  < ~/.config/mailvault/inboxes/notes.key
```

Use the actual identity path if your CLI config lives elsewhere. The
[consumer](main.go) waits up to 30 seconds for metadata, fetches one
ciphertext and decrypts it locally. It prints only the sequence number.
Keep that number after processing succeeds to resume later. The server
still retains the message until deletion or expiry.

Run `make demo` to try this against disposable local services with no
external credentials. See [inbox storage](../../docs/inbox.md).
