# MailVault roadmap

## Before v0.2.0

Test the second candidate with a fresh install and an upgrade from the
first. Check inbox waits, split-role shutdown, forwarding and encrypted
webhooks. Report the OS, architecture and version, and redact mail and
credentials. The [changelog](../CHANGELOG.md) tracks shipped work.

## Next priorities

1. **Scoped keys.** Restrict a client to specific inboxes and operations.
   Test that another inbox, account settings and key management stay out
   of reach. Support expiration and immediate revocation.
2. **Read-only MCP integration.** Build on scoped access. Limit what an
   agent can retrieve and keep message bodies out of logs and prompts by
   default. Treat message content as untrusted input.
3. **Temporary inboxes.** Make expiry explicit for the address, message
   data and associated credentials. Explain what happens to backups.
4. **More consumers.** Start with webhook and Python examples. Use feedback
   on those workflows to decide which integrations need a maintained SDK.

SRS, outbound DKIM signing and direct-to-MX delivery remain deferred.
There is no release date for these items. See [governance](../GOVERNANCE.md)
and [contributing](../CONTRIBUTING.md) to propose a change.
