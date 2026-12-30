#!/usr/bin/env bash
# Only the local demo calls this. Its temporary config and inbox key live together.
set -euo pipefail
cli=${1:?path to the demo CLI}
port=${2:?demo SMTP port}
to=login@example.test
before=$("$cli" inbox cursor notes)

# Stand in for the local test app's notification. This fixture is public
# and grants no access to anything.
curl -fsS "smtp://127.0.0.1:$port/sender.test" --crlf \
  --mail-from app@sender.test --mail-rcpt "$to" --upload-file - <<'MAIL'
From: Local App <app@sender.test>
To: login@example.test
Subject: Test sign-in
Message-ID: <login-fixture@sender.test>
Content-Type: text/plain

Your test code is 123456.
MAIL

# Only a matching, accepted fixture produces a success event. Never send
# the JSON payload to the job log or the agent.
"$cli" inbox wait notes --to "$to" --since "$before" --wait 30s --output json |
  jq -e --arg to "$to" '
    .recipient == $to and .authentication.action == "accept" and
    .message.subject == "Test sign-in" and
    (.message.text_body | gsub("[\\r\\n]+$"; "") == "Your test code is 123456.")
  ' >/dev/null
echo email_received
