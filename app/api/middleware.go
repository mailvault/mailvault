package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/internal/safecause"
)

// ctxKey is unexported so nothing outside this package can plant a user in a
// request context; UserFrom is the only way to read one back out.
type ctxKey int

const userCtxKey ctxKey = iota

// UserFrom returns the authenticated user carried by ctx. It reports false
// on any request that did not pass through requireAuth.
func UserFrom(ctx context.Context) (account.User, bool) {
	u, ok := ctx.Value(userCtxKey).(account.User)
	return u, ok
}

// bearerToken extracts the credential from an Authorization header value.
//
// The grammar accepted is exactly `Bearer <token>`: a case-insensitive
// scheme, one space, and a non-empty token with no spaces in it. Anything
// looser (multiple spaces, a trailing token fragment) would let two
// different header strings authenticate as the same key, which makes the
// header harder to reason about for no benefit.
func bearerToken(header string) (string, bool) {
	const scheme = "bearer "
	if len(header) <= len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return "", false
	}
	token := header[len(scheme):]
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", false
	}
	return token, true
}

// requireAuth authenticates the bearer key and puts the user in the request
// context.
//
// Every credential failure — missing header, malformed header, unknown key, revoked key
// — produces the identical 401 body, so the response cannot be used to probe
// which keys exist. On success the key's last use is recorded, in the
// background and at most once a minute: it is bookkeeping, and it must never
// add latency to, or fail, the request that triggered it. See lastUsed.
func requireAuth(accounts Accounts, log *slog.Logger) func(http.Handler) http.Handler {
	used := newLastUsed(accounts)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				writeError(w, http.StatusUnauthorized, codeUnauthorized, msgUnauthorized)
				return
			}

			user, key, err := accounts.Authenticate(r.Context(), token)
			if errors.Is(err, account.ErrUnauthorized) {
				writeError(w, http.StatusUnauthorized, codeUnauthorized, msgUnauthorized)
				return
			}
			if err != nil {
				log.ErrorContext(r.Context(), "api key lookup failed", "cause", safecause.Label(err))
				writeError(w, http.StatusInternalServerError, codeInternal, msgInternal)
				return
			}

			used.record(key)

			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
		})
	}
}

// registrationGate guards POST /v1/register when the deployment configures a
// registration token. An empty token leaves registration open, which is the
// single-user default; a non-empty one must match X-Registration-Token
// exactly, compared in constant time so the header can't be brute-forced a
// byte at a time.
func registrationGate(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token != "" {
				got := r.Header.Get("X-Registration-Token")
				if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
					writeError(w, http.StatusForbidden, codeForbidden,
						"a valid X-Registration-Token header is required to register on this host")
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireInternalToken guards /internal/v1/* with a single shared secret
// instead of accounts.Authenticate: the caller is the SMTP role, which has no
// account of its own, and the credential spaces must never overlap in either
// direction — an account API key must not work here, and this token must not
// work on the public routes (there it is just another string accounts.
// Authenticate fails to find, per requireAuth above).
//
// The failure mode is identical to requireAuth's on purpose: same status,
// same code, same message, so the response can never be used to tell "wrong
// internal token" apart from "this is the public route".
func requireInternalToken(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				writeError(w, http.StatusUnauthorized, codeUnauthorized, msgUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// recoverer turns a panic in a handler into the same JSON envelope every
// other failure uses.
func recoverer(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				// ErrAbortHandler is the standard library's way of saying
				// "drop this connection silently"; re-panic so net/http
				// handles it as intended.
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(rec)
				}
				log.ErrorContext(r.Context(), "panic serving request",
					"path", r.URL.Path,
					"panic", fmt.Sprint(rec),
					"stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, codeInternal, msgInternal)
			}()
			next.ServeHTTP(w, r)
		})
	}
}
