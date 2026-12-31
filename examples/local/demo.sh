#!/usr/bin/env bash
# The walkthrough of README.md in this directory, run from start to finish
# without a keystroke: start the containers and a server, register, verify
# example.test against the local DNS, forward one message to the mailbox,
# read an inbox, check sign-in and password reset fixtures, and remove everything.
#
#   examples/local/demo.sh
#
# It leaves nothing behind and touches nothing of yours. The containers run
# in a Compose project of their own, the CLI's config file and the inbox key
# live in a temporary directory, and a port whose default is taken moves to
# the next free one. The API key the server issues is stored in that
# directory and never printed.
#
# Needs Docker with Compose, jq and curl, and Go unless the executables are
# already built. From a release archive it uses the ones unpacked there.
# It exits non-zero, having removed everything, if any step fails.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

project=mailvault-demo
compose=(docker compose -p "$project" -f examples/local/compose.yaml)

# The first port from $1 up that nothing on this machine answers on.
free_port() {
  local port=$1
  while (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; do
    port=$((port + 1))
  done
  echo "$port"
}

# The variables compose.yaml reads. One that is already set is used as it is.
export POSTGRES_PORT=${POSTGRES_PORT:-$(free_port 5432)}
export DNS_PORT=${DNS_PORT:-$(free_port 5354)}
export MAILBOX_SMTP_PORT=${MAILBOX_SMTP_PORT:-$(free_port 1025)}
export MAILBOX_WEB_PORT=${MAILBOX_WEB_PORT:-$(free_port 8025)}
api_port=${API_PORT:-$(free_port 3000)}
smtp_port=${SMTP_PORT:-$(free_port 2525)}
api=http://127.0.0.1:$api_port

tmp=$(mktemp -d)
server_pid=

cleanup() {
  local status=$?
  trap - EXIT INT TERM
  if [ -n "$server_pid" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  if [ "$status" -ne 0 ] && [ "$status" -ne 130 ] && [ -s "$tmp/mailvaultd.log" ]; then
    echo "demo: failed; the server's last lines were:" >&2
    tail -n 5 "$tmp/mailvaultd.log" >&2
  fi
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# The caller's own CLI setup is neither read nor written: the config file
# and the inbox key beside it go to the temporary directory.
unset MAILVAULT_API_URL MAILVAULT_API_KEY MAILVAULT_OUTPUT \
  MAILVAULT_INSECURE MAILVAULT_INBOX_IDENTITY
export MAILVAULT_CONFIG=$tmp/config.json

if [ -z "${BIN:-}" ]; then
  if [ -x "$root/mailvaultd" ] && [ -x "$root/mailvault" ]; then
    BIN=$root                  # a release archive
  else
    BIN=$root/build
    [ -x "$BIN/mailvaultd" ] && [ -x "$BIN/mailvault" ] || make build
  fi
fi
mailvault() { "$BIN/mailvault" "$@"; }

# DEMO_PAUSE=2 leaves two seconds before each step, for a recording.
step() {
  sleep "${DEMO_PAUSE:-0}"
  printf '\n== %s\n' "$*"
}
run() { printf '$ %s\n' "$*"; "$@"; }

# wait_for <what> <seconds> <command...>: until the command succeeds.
wait_for() {
  local what=$1 tries=$(($2 * 5))
  shift 2
  until "$@" >/dev/null 2>&1; do
    tries=$((tries - 1))
    if [ "$tries" -le 0 ]; then
      echo "demo: $what did not come up" >&2
      return 1
    fi
    sleep 0.2
  done
}

send() {
  run curl -sS "smtp://127.0.0.1:$smtp_port/sender.test" \
    --mail-from ada@sender.test --mail-rcpt "$1" \
    --upload-file examples/local/hello.eml
}

step "Start a database, a DNS server and a mailbox, then the server"
echo "ports: database $POSTGRES_PORT, DNS $DNS_PORT, mailbox $MAILBOX_SMTP_PORT (SMTP)" \
  "and $MAILBOX_WEB_PORT (web), API $api_port, SMTP $smtp_port"
run "${compose[@]}" up -d
# Over TCP: while the image sets the database up it answers on its Unix
# socket only, and that is too early.
wait_for "the database" 60 "${compose[@]}" exec -T postgres \
  pg_isready -h 127.0.0.1 -U postgres -d mailvault

# Started in the temporary directory so that a .env in this one, which the
# server would load, cannot change what the demo runs with.
(
  cd "$tmp"
  ENVIRONMENT=development \
    DATABASE_URL="postgres://postgres:postgres@127.0.0.1:$POSTGRES_PORT/mailvault?sslmode=disable" \
    HTTP_ADDRESS=127.0.0.1:$api_port \
    SMTP_ADDRESS=127.0.0.1:$smtp_port \
    VERIFY_DNS_RESOLVER=127.0.0.1:$DNS_PORT \
    RELAY_ADDRESS=127.0.0.1:$MAILBOX_SMTP_PORT RELAY_TLS_MODE=off \
    exec "$BIN/mailvaultd" >"$tmp/mailvaultd.log" 2>&1
) &
server_pid=$!
wait_for "the server" 30 curl -fsS "$api/healthz"
run curl -fsS "$api/healthz"
echo

step "Register an account"
echo "$ mailvault register --api-url $api --email you@example.test"
mailvault register --api-url "$api" --email you@example.test >/dev/null 2>&1
echo "(the API key it prints is hidden here; it is stored for the commands below)"
run mailvault whoami

step "Add a domain and prove it is yours"
run mailvault domain add example.test
txt=$(mailvault domain show example.test --output json |
  sed -n 's/.*"txt_value": *"\([^"]*\)".*/\1/p')
echo "$ MAILVAULT_TXT='$txt' docker compose up -d dns     # publish it in the local DNS"
MAILVAULT_TXT=$txt "${compose[@]}" up -d dns >/dev/null 2>&1
# The DNS container was just replaced. A question that reaches it before it
# listens is lost, and the server waits five seconds before asking again:
# a second here saves those five. Should it still be too early, 8 is "the
# record is not there yet" and 7 "DNS did not answer", and both are worth
# another try. Anything else is a failure.
sleep 1
tries=20
until run mailvault domain verify example.test; do
  code=$?
  tries=$((tries - 1))
  if { [ "$code" -ne 7 ] && [ "$code" -ne 8 ]; } || [ "$tries" -le 0 ]; then
    exit 1
  fi
  sleep 0.5
done

step "Forward hi@example.test to a mailbox and send it a message"
run mailvault addr add hi@example.test --to you@mailbox.test
send hi@example.test

step "The message as the mailbox received it, with the headers the server added"
mailbox=http://127.0.0.1:$MAILBOX_WEB_PORT/api/v1/message/latest/raw
wait_for "the forwarded message" 10 curl -fsS "$mailbox"
received=$(curl -fsS "$mailbox")
printf '%s\n' "$received"
printf '%s\n' "$received" | grep -q '^Authentication-Results:'

step "Keep mail in an encrypted inbox and read it with the key made here"
run mailvault inbox add notes
run mailvault addr add @example.test --inbox notes
since=$(mailvault inbox cursor notes)
send otp@example.test
run mailvault inbox wait notes --to otp@example.test --since "$since" --wait 30s

step "Check a local sign-in notification and return only the result"
bash examples/agent-login/check.sh "$BIN/mailvault" "$smtp_port"

# The source checkout has a Go module. Binary archives need no Go toolchain.
if [ -f go.mod ]; then
  step "Open the same notification with the Go SDK"
  id=$(mailvault inbox show notes --output json | jq -er .id)
  MAILVAULT_API_URL="$api" MAILVAULT_API_KEY="$(jq -er .api_key "$MAILVAULT_CONFIG")" \
    go run ./examples/inbox-go "$id" login@example.test "$since" < "$tmp/inboxes/notes.key"
fi

step "Check a local password reset notification by recipient and subject"
bash examples/local/check-reset.sh "$BIN/mailvault" "$smtp_port"

step "Done. Removing the server, the containers and the temporary directory"
