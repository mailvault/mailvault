package pg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/domain/forward"
)

// ForwardRepository implements forward.Repository over PostgreSQL.
type ForwardRepository struct {
	pool *pgxpool.Pool
}

// Compile-time proof that the gateway satisfies the domain's interface.
// Without this, a signature drift would only surface at the wiring site in
// app/daemon.
var _ forward.Repository = (*ForwardRepository)(nil)

// NewForwardRepository builds the repository.
func NewForwardRepository(pool *pgxpool.Pool) *ForwardRepository {
	return &ForwardRepository{pool: pool}
}

// forwardResolveRecipientSQL answers all the RCPT TO outcomes in one round
// trip: unknown domain (no rows), unverified domain (verified = false), a
// registered address (exact.*), or the domain's enabled catch-all
// (ca.*).
//
// Both joins are LEFT joins from domains so that "the domain exists but the
// mailbox does not" stays distinguishable from "the domain does not exist" —
// they map to different SMTP replies and different operator diagnoses.
//
// The catch-all join filters on ca.enabled directly, so a disabled catch-all
// never surfaces here at all: it is treated as though it did not exist,
// rather than as a disabled row a caller could fall back from.
//
// The query is strictly read-only. An unknown local part must never create
// an addresses row, or a dictionary attack against a catch-all domain would
// inflate the table without bound.
//
// `WHERE d.domain = $1` can match several rows: the domain column is unique
// per user, and globally unique only among verified claims (see the
// migration's idx_domains_one_verified). The ORDER BY is what makes that
// safe — the verified claim, if there is one, is the row mail routes
// through; the losing claims are only ever visible as "not verified". A bare
// LIMIT 1 with no ORDER BY would let Postgres hand back a squatter's pending
// row and reject mail for a domain whose real owner had verified it.

// endpointsAggSQL builds the json_agg of the verified endpoints attached to
// the address named by addressCol (either "exact.id" or "ca.id"). Only
// verified endpoints: an endpoint that has never answered a verification
// challenge must receive nothing, and this is the single place that rule is
// enforced — every delivery path (in-process and the /internal/v1/resolve
// hop alike) inherits it from here. The JSON keys are exactly the field
// names forward.Endpoint's tags expect: that type is the wire contract for
// both this aggregate and the resolve HTTP response, so the two can never
// drift apart.
func endpointsAggSQL(addressCol string) string {
	return `COALESCE((
		SELECT json_agg(json_build_object(
			'id',            e.id::text,
 'version', e.config_version,
			'url',           e.url,
			'age_recipient', COALESCE(e.age_recipient, ''),
			'format',        e.format::text,
			'encrypt',       e.encrypt
		) ORDER BY e.name)
		FROM address_endpoints ae
		JOIN endpoints e ON e.id = ae.endpoint_id
		WHERE ae.address_id = ` + addressCol + `
		  AND e.state = 'verified'
	), '[]')`
}

var forwardResolveRecipientSQL = `
SELECT
    d.verification_status = 'verified'  AS verified,
    d.contested_until IS NOT NULL       AS contested,
    exact.id::text, exact.destinations, exact.enabled,
    ` + endpointsAggSQL("exact.id") + `,
    exact_inbox.id::text, exact_inbox.age_recipient,
    ca.id::text,    ca.destinations,
    ` + endpointsAggSQL("ca.id") + `,
    ca_inbox.id::text,    ca_inbox.age_recipient
FROM domains d
LEFT JOIN addresses exact ON exact.domain_id = d.id AND exact.local_part = $2
LEFT JOIN addresses ca    ON ca.domain_id = d.id AND ca.local_part IS NULL AND ca.enabled
LEFT JOIN inboxes exact_inbox ON exact_inbox.id = exact.inbox_id
LEFT JOIN inboxes ca_inbox    ON ca_inbox.id = ca.inbox_id
WHERE d.domain = $1
ORDER BY (d.verification_status = 'verified') DESC
LIMIT 1`

// ResolveRecipient looks up an already-normalised domain and local part.
//
// Normalisation is the caller's job precisely because it must match routing
// exactly; see mailaddr.Split.
func (r *ForwardRepository) ResolveRecipient(ctx context.Context, domain, localPart string) (forward.Route, error) {
	var (
		verified          bool
		contested         bool
		exactID           *string
		exactDests        []string
		exactEnabled      *bool
		exactEndpoints    []byte
		exactInboxID      *string
		exactInboxKey     *string
		catchAllID        *string
		catchAllDests     []string
		catchAllEndpoints []byte
		catchAllInboxID   *string
		catchAllInboxKey  *string
	)

	err := r.pool.QueryRow(ctx, forwardResolveRecipientSQL, domain, localPart).
		Scan(&verified, &contested, &exactID, &exactDests, &exactEnabled, &exactEndpoints,
			&exactInboxID, &exactInboxKey,
			&catchAllID, &catchAllDests, &catchAllEndpoints,
			&catchAllInboxID, &catchAllInboxKey)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return forward.Route{}, forward.ErrDomainNotFound
	case err != nil:
		return forward.Route{}, fmt.Errorf("resolving recipient: %w", err)
	}

	if !verified {
		return forward.Route{}, forward.ErrDomainNotVerified
	}
	// Before any look at the addresses: while who holds the domain is not
	// settled, not even whether an address exists on it is anyone's to
	// learn or to receive at.
	if contested {
		return forward.Route{}, forward.ErrDomainContested
	}

	// An exact match takes priority over the catch-all whether it is
	// enabled or not: a disabled exact-match alias must not fall through to
	// the catch-all.
	if exactID != nil {
		if exactEnabled == nil || !*exactEnabled {
			return forward.Route{}, forward.ErrRecipientNotFound
		}
		endpoints, err := unmarshalEndpoints(exactEndpoints)
		if err != nil {
			return forward.Route{}, fmt.Errorf("decoding endpoints: %w", err)
		}
		return forward.Route{
			AddressID:    *exactID,
			Destinations: exactDests,
			Endpoints:    endpoints,
			Inbox:        routeInbox(exactInboxID, exactInboxKey),
			ViaCatchAll:  false,
		}, nil
	}

	if catchAllID != nil {
		endpoints, err := unmarshalEndpoints(catchAllEndpoints)
		if err != nil {
			return forward.Route{}, fmt.Errorf("decoding endpoints: %w", err)
		}
		return forward.Route{
			AddressID:    *catchAllID,
			Destinations: catchAllDests,
			Endpoints:    endpoints,
			Inbox:        routeInbox(catchAllInboxID, catchAllInboxKey),
			ViaCatchAll:  true,
		}, nil
	}

	return forward.Route{}, forward.ErrRecipientNotFound
}

// routeInbox builds one branch's inbox from its LEFT JOIN, whose columns are
// both NULL when the address has none and both set otherwise.
func routeInbox(id, ageRecipient *string) *forward.Inbox {
	if id == nil || ageRecipient == nil {
		return nil
	}
	return &forward.Inbox{ID: *id, AgeRecipient: *ageRecipient}
}

// unmarshalEndpoints decodes one branch's json_agg aggregate (see
// endpointsAggSQL). COALESCE guarantees raw is always valid JSON — "[]" when
// no verified endpoint is attached — so the only failure mode is a
// contract mismatch between this and the SQL above, not absent data.
func unmarshalEndpoints(raw []byte) ([]forward.Endpoint, error) {
	var out []forward.Endpoint
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
