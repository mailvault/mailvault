package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/signal"
	"syscall"
	"time"

	"github.com/guilhermebr/gox/postgres/pgpool"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/gateways/repository/pg"
)

// CommandIssueKey is the first argument that makes mailvaultd issue a key
// and exit, where with no argument it serves.
const CommandIssueKey = "issue-key"

// recoveryKeyName is what an issued key is called unless the operator names
// it. The holder reads it in `mailvault keys list`, next to the keys they
// made themselves, and it should say this one came from somewhere else.
const recoveryKeyName = "recovery"

const issueKeyUsage = "usage: mailvaultd " + CommandIssueKey + " <email> [key-name]"

// IssueKey is `mailvaultd issue-key <email> [key-name]`: it adds an API key
// to the account registered under the email and prints it.
//
// It is the only way back into an account that has no usable key, because
// the server has no other hold on who its holder is: no password, and no
// mail of its own to send a link by. That is also why it is a command and
// not a route. Whoever can run it can already read the database, so it
// grants nothing new; checking that the person asking is the account's
// holder is the operator's to do, by whatever means they have.
//
// The key goes to stdout and nothing else does, so the output can be piped
// to where the key is going. What is said about it goes to stderr. No key
// the account already had is revoked.
func IssueKey(ctx context.Context, cfg Config, args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New(issueKeyUsage)
	}
	email, name := args[0], recoveryKeyName
	if len(args) == 2 {
		name = args[1]
	}

	if !cfg.roleServesAPI() {
		return fmt.Errorf("ROLE=%s holds no database: run this where the api role runs", cfg.role())
	}

	pool, err := pgpool.Open(ctx, cfg.DatabaseURL, pgpool.WithPingTimeout(5*time.Second))
	if err != nil {
		return fmt.Errorf("connecting to database: %w", err)
	}
	defer pool.Close()
	// From here on a key may exist that only this process can show. A
	// write to a pipe nobody reads would end it with SIGPIPE before it
	// could say so; ignored, the write fails with an error instead and the
	// report below is made.
	signal.Ignore(syscall.SIGPIPE)

	// The use case's own records of what happened, beside the notes below:
	// they carry the ids an audit wants and never the key.
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	user, key, plaintext, err := account.New(pg.NewAccountRepository(pool), log).IssueKey(ctx, email, name)
	switch {
	case errors.Is(err, account.ErrInvalidEmail):
		return fmt.Errorf("%q is not an email address", email)
	case errors.Is(err, account.ErrUserNotFound):
		return fmt.Errorf("no account is registered as %q", email)
	case errors.Is(err, account.ErrInvalidKeyName):
		return errors.New("the key name must be 1-100 characters, none of them a control character")
	case err != nil:
		return err
	}

	_, _ = fmt.Fprintf(stderr, "Issued key %s (%q) for %s.\n", key.ID, key.Name, user.Email)
	_, _ = fmt.Fprintln(stderr, "It is shown once, below, and cannot be shown again. No other key was revoked.")
	if _, err := fmt.Fprintln(stdout, plaintext); err != nil {
		// The key is in the database whether or not it reached anyone. It
		// is not repeated on stderr, which is where logs are kept.
		return fmt.Errorf("key %s was issued, but it could not be written to the output and cannot be shown again: %w. "+
			"Run the command again for another key; the account's holder can then revoke %s with: mailvault keys revoke %s",
			key.ID, err, key.ID, key.ID)
	}
	return nil
}
