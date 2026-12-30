# Check a sign-in notification from a local app

From the repository root, run `examples/local/demo.sh` with Docker Compose,
curl, jq and Go installed. The demo starts MailVault, verifies example.test
and creates a temporary account and inbox. It calls [check.sh](check.sh)
with the CLI path and the local SMTP port. Success prints `email_received`.

The script stands in for the notification step of a test login. It sends
a fixed email on loopback. The public example code cannot sign in to any
service. The helper decrypts locally and checks the exact fixture. The
earlier demo message goes to another recipient on the same catch-all.

For a browser test, take the cursor before clicking **Sign in** and replace
the curl block with the action in your own test app. Isolate runs by address.
Keep the helper outside the agent's workspace and expose only its result.
Never pass the raw email, CLI config or private key to the agent. API keys
cover the whole account. Use a dedicated test account and trust only the
test app's own session state to confirm a successful login.

A timeout, a quarantined message or a different fixture fails the check.
See [inbox wait](../../docs/inbox.md#inbox-wait) for flags and exit codes.
