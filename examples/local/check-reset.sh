#!/usr/bin/env bash
# Run by demo.sh with its temporary account and the notes inbox.
set -euo pipefail
cli=${1:?path to the demo CLI}
port=${2:?demo SMTP port}
to=reset@example.test

# Take a new cursor just before the test app requests a reset.
before=$("$cli" inbox cursor notes)
curl -fsS "smtp://127.0.0.1:$port/sender.test" --crlf \
  --mail-from app@sender.test --mail-rcpt "$to" --upload-file - <<'MAIL'
From: Local App <app@sender.test>
To: reset@example.test
Subject: Test password reset
Message-ID: <reset-fixture@sender.test>
Content-Type: text/plain

A password reset was requested for your test account.
MAIL

# Check delivery only. The message body stays out of the job log.
"$cli" inbox wait notes --to "$to" --since "$before" --wait 30s --output json |
  jq -e --arg to "$to" '
    .recipient == $to and .authentication.action == "accept" and
    .message.subject == "Test password reset"
  ' >/dev/null
echo reset_notification_received
