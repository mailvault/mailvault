# Choosing a delivery path

## Test an email sign-in

Give a test run its own address on a verified test domain. A catch-all such as
`@example.test` lets parallel jobs use different recipients in the same inbox.
Take a cursor before triggering the email. Otherwise a fast delivery could
arrive before the test starts waiting, or yesterday's message could pass today.

```bash
mailvault inbox add checks
mailvault addr add @example.test --inbox checks
before=$(mailvault inbox cursor checks)
# Ask your local application to send a test message to run-42@example.test.
mailvault inbox wait checks --to run-42@example.test --since "$before" --wait 30s --output json
```

The [local demo](../examples/local/README.md) provides DNS for example.test.
Use an isolated account. The JSON includes decrypted content, so keep it
out of job logs. A timeout is distinct from a failed API request.
See [exit codes](inbox.md#exit-codes).

## Give an agent a single task

For a browser test, let a trusted helper own the CLI config and the private
inbox key. Have it check one fixture sent to the run's address and return
only a result such as `email_received`. An agent can use that result to
continue the test. A prompt, URL or attachment in an email is untrusted input.

API keys currently have account-wide access. A separate address or an inbox
key alone does not limit what the API key can change. Use a dedicated test
account, keep credentials out of prompts and avoid production mail. A match
on the recipient alone does not authenticate a sender.

## Route customer mail

Use [forwarding](domains.md) when people read the messages in their existing
mailboxes. Use a [webhook](webhooks.md) when an application should process
each delivery as it arrives. Verify the signature before decryption. Make
processing idempotent because SMTP senders can retry.

Use an [inbox](inbox.md) when a reader needs to pull later without exposing
an HTTP endpoint. The default retention is seven days. An alias can have
several delivery targets. Check [partial delivery](delivery.md) before
combining them.
