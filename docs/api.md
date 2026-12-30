# The API: over HTTP and from Go

Everything the [CLI](cli.md) does, it does through a small REST API under
`/v1`, authenticated with a bearer API key. This page walks through it with
`curl`, describes the two things about addresses a client has to get right
(replacing one, and reading a long list), and shows the Go client.

Each resource has its own guide for the rest: endpoints in
[webhooks.md](webhooks.md), inboxes in [inbox.md](inbox.md) §7, and what a
domain's fields mean in [domains.md](domains.md).

Errors are JSON, `{"error": "<code>", "message": "<text>"}`. The code is
stable and is what a client branches on; the message is for a person.

## Walkthrough

The same steps as [the CLI's](cli.md), as the HTTP requests underneath. The
examples call a server [run locally](../README.md#run-it-locally), on port
3000; the image serves the same API on 8888.

Register an account and get an API key:

```bash
curl -X POST http://localhost:3000/v1/register \
  -H 'Content-Type: application/json' \
  -d '{"email": "you@example.com"}'
# => {"user": {...}, "api_key": "..."}
```

Save the `api_key` and use it as a bearer token for everything else:

```bash
API_KEY=...
```

Add a domain you control:

```bash
curl -X POST http://localhost:3000/v1/domains \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"domain": "example.com"}'
# => {"id": "...", "domain": "example.com", "status": "pending",
#     "dns": {"txt_name": "_mailvault.example.com",
#              "txt_value": "mailvault-verify=<token>"}, ...}
```

Publish the `dns.txt_name` / `dns.txt_value` pair from the response as a TXT
record at your DNS provider, then ask MailVault to check it:

```bash
curl -X POST http://localhost:3000/v1/domains/{id}/verify \
  -H "Authorization: Bearer $API_KEY"
# => {"status": "verified", ...} once the record is visible
```

Keep the record published afterwards. A verified domain's object carries
`txt_missing_since` and `contested_until`, both `null` while the record is
where it should be; [domains.md](domains.md) says what they mean
and how a domain can pass to another account.

Add an alias (or a catch-all, with `local_part: null` and `endpoint_ids` or
`inbox_id` instead of `destinations`):

```bash
curl -X POST http://localhost:3000/v1/addresses \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
        "domain_id": "...",
        "local_part": "hello",
        "destinations": ["you@gmail.com"]
      }'
```

Finally, point the domain's MX record at `SMTP_HOSTNAME`. Once mail arrives
for `hello@example.com`, MailVault forwards it to every address in
`destinations`.

## Changing an address

An address delivers to any mix of three things: mailboxes (`destinations`,
up to 10), HTTP endpoints (`endpoint_ids`, up to 3, see
[webhooks.md](webhooks.md)) and one inbox (`inbox_id`, see
[inbox.md](inbox.md)). It needs at least one of them. A catch-all
takes endpoints and an inbox only.

`PUT /v1/addresses/{id}` replaces the whole alias. `enabled` is required,
and a body without it is rejected with 400. `destinations`, `endpoint_ids`
and `inbox_id` say what the address delivers to from now on, and one that is
left out is taken away, not kept. There is no partial update, so send
everything the address should keep:

```bash
curl -X PUT http://localhost:3000/v1/addresses/{id} \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
        "destinations": ["you@gmail.com", "backup@example.net"],
        "endpoint_ids": [],
        "inbox_id": null,
        "enabled": true,
        "version": 1
      }'
```

`"enabled": false` switches the address off without deleting it: mail for it
is refused as if it did not exist, and its settings are kept for when it is
switched back on. To deliver somewhere other than a mailbox, send
`"destinations": []` with the `endpoint_ids` or `inbox_id` that replace it.

Because it replaces everything, a client that reads an address, changes one
field and sends the rest back as it read it would undo any edit made in
between. Every address and endpoint therefore carries a `version` that counts
its edits. Send the version you read in the body of `PUT /v1/addresses/{id}`
or `PATCH /v1/endpoints/{id}` and the edit is refused with `409 conflict`,
writing nothing, if it is no longer current: read again and retry. `version`
is optional; without it the request replaces whatever is stored. The CLI
always sends it, and exits 5 on that conflict.

## Listing and finding addresses

`GET /v1/addresses` answers with a JSON array, oldest address first. An
account can hold more addresses than one response carries, so the list is
read a page at a time:

```bash
curl -i "http://localhost:3000/v1/addresses?limit=500" \
  -H "Authorization: Bearer $API_KEY"
# => HTTP/1.1 200 OK
#    Next-Cursor: MTc4ODc3...
#    [ {"id": "...", "local_part": "hello", ...}, ... ]

curl -i "http://localhost:3000/v1/addresses?limit=500&cursor=MTc4ODc3..." \
  -H "Authorization: Bearer $API_KEY"
```

A page holds at most `limit` addresses, 1000 at the most, and ends sooner
when the addresses on it are large: a response stays under 512 KiB. Whether
there is another page is said by the `Next-Cursor` response header and by
nothing else. Send its value back as `cursor`, unchanged and with the same
filters, until a response comes without it. Read that way, every address
that exists throughout is returned exactly once, whatever is added or
deleted in the meantime.

Three filters narrow the list, alone or together: `domain=<id>`,
`local_part=<name>` and `catch_all=true|false`. A domain and a local part
name one alias, and a domain and `catch_all=true` its catch-all, so finding
an address is one request for one address:

```bash
curl "http://localhost:3000/v1/addresses?domain=$DOMAIN_ID&local_part=hello&limit=1" \
  -H "Authorization: Bearer $API_KEY"
# => [ {"id": "...", "local_part": "hello", ...} ]   or   []
```

A request with neither `limit` nor `cursor` is the one clients made before
pages existed, and it still means the whole list in one response. Once the
list no longer fits in one, it is refused with `400 validation` instead of
being cut to a first page that such a client would take for all of it. The
CLI and `pkg/mailvault` always page: `ListAddresses` reads every page,
`ListAddressesPage` one, and `FindAddress` looks one address up by name.

A method that reads every page returns the whole list or an error, never
part of it. It has no maximum number of pages, so an account of any size is
listed. It stops, with an `*Error` whose code is `internal`, when a page
leads back to a cursor already read or brings an item already listed, and
with the context's error when the context it was given ends: bound a
listing with a deadline on the context, as any other call.

## Listing and finding domains

`GET /v1/domains` is read the same way: oldest claim first, `limit` and
`cursor`, the `Next-Cursor` header, a page of at most 1000 and under
512 KiB, and the request with neither answered whole or refused.

It takes one filter, `name=<domain>`, which finds a domain without reading
the list. An account has at most one claim on a name, so the answer is that
claim or an empty array:

```bash
curl "http://localhost:3000/v1/domains?name=example.com&limit=1" \
  -H "Authorization: Bearer $API_KEY"
# => [ {"id": "...", "domain": "example.com", "status": "verified", ...} ]   or   []
```

The name is taken in any spelling `POST /v1/domains` takes: in either case,
with a root dot, in Unicode or as Punycode. A domain is stored in lower
case, without the dot and as Punycode, and the answer's `Normalized-Name`
header is the name asked for, written that way:

```bash
curl -i "http://localhost:3000/v1/domains?limit=1" --get --data-urlencode "name=Bücher.example" \
  -H "Authorization: Bearer $API_KEY"
# Normalized-Name: xn--bcher-kva.example
# => [ {"id": "...", "domain": "xn--bcher-kva.example", ...} ]   or   []
```

A client that is about to act on the domain it found compares its `domain`
with that header, which also shows the filter was applied: something
between the client and the server that dropped it would answer with other
domains and no header. A name no domain could have is a `400` with
`validation`, as it is when adding one.

In `pkg/mailvault`, `ListDomains` reads every page, `ListDomainsPage` one,
and `FindDomain` looks one domain up by name and makes that comparison. The
CLI takes a domain by name or by id everywhere, and looks a name up this
way, so `bücher.example`, `BÜCHER.EXAMPLE` and `xn--bcher-kva.example` are
one domain to every command.

## Listing endpoints and API keys

`GET /v1/endpoints` and `GET /v1/keys` are read the same way again: oldest
first, `limit` and `cursor`, the `Next-Cursor` header, a page of at most
1000 and under 512 KiB, and the request with neither answered whole or
refused. Nothing limits how many endpoints or keys an account creates, so
neither list is promised to fit in one response.

The list of endpoints takes one filter, `name=<name>`, compared exactly as
the name was written when the endpoint was added. Names are unique within
an account, so the answer is that endpoint or an empty array:

```bash
curl "http://localhost:3000/v1/endpoints?name=prod&limit=1" \
  -H "Authorization: Bearer $API_KEY"
# => [ {"id": "...", "name": "prod", "state": "verified", ...} ]   or   []
```

In `pkg/mailvault`, `ListEndpoints` and `ListKeys` read every page,
`ListEndpointsPage` and `ListKeysPage` one, and `FindEndpoint` looks one
endpoint up by name. The CLI takes an endpoint by name or by id everywhere
and looks a name up this way; `mailvault endpoint list` shows the endpoints
by name, whatever order the pages came in.

The list of inboxes is one response with no pages: an account holds at most
`INBOX_MAX_PER_USER` of them, 10 unless the server says otherwise.

## Go client

`pkg/mailvault` is the Go client for this API, and what the CLI is built on.
It imports the standard library and nothing else, so it adds no module but
this one to a program that uses it.

```bash
go get github.com/mailvault/mailvault/pkg/mailvault@v0.2.0-rc.2
```

Pin the candidate for the example below. To follow development, use
`@main`, or name a specific revision with `@<commit>`. With `@latest`, or
with no version, `go get` selects `v0.1.0`, an earlier implementation that
does not have this package, and fails: see
[Installing](cli.md#installing) in the CLI guide.

```go
// Command forward claims a domain and sets up one address on it, which
// forwards mail once the domain is verified.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/mailvault/mailvault/pkg/mailvault"
)

func main() {
	client, err := mailvault.New("https://mail.example.com",
		mailvault.WithAPIKey(os.Getenv("MAILVAULT_API_KEY")))
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	domain, err := client.AddDomain(ctx, "example.com")
	var apiErr *mailvault.Error
	if errors.As(err, &apiErr) {
		// Code is the API's stable error code: branch on it, not on the message.
		log.Fatalf("the server refused: %s (%d): %s", apiErr.Code, apiErr.StatusCode, apiErr.Message)
	}
	if err != nil {
		log.Fatal(err) // the request never got an answer
	}
	fmt.Println("publish this TXT record:", domain.DNS.TXTName, domain.DNS.TXTValue)

	// An address can be added before the domain is verified. It receives
	// nothing until then: mail for a domain that is still pending is
	// refused.
	alias := "hello"
	address, err := client.AddAddress(ctx, domain.ID, &alias, []string{"you@example.org"}, nil, "")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s@%s is set up to forward to %v, and %s is %s\n",
		*address.LocalPart, address.Domain, address.Destinations, domain.Domain, domain.Status)

	// Once DNS shows the record, ask the server to look. Until it does this
	// fails with CodeVerificationFailed, which says the record was not
	// found, not that anything is wrong with the claim: run it again later.
	verified, err := client.VerifyDomain(ctx, domain.ID)
	if errors.As(err, &apiErr) && apiErr.Code == mailvault.CodeVerificationFailed {
		log.Fatalf("%s is not published yet: nothing is forwarded until it is", domain.DNS.TXTName)
	}
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s is %s: mail for %s@%s is now forwarded\n",
		verified.Domain, verified.Status, *address.LocalPart, address.Domain)
}
```

The program stops at the `VerifyDomain` step the first time it is run, since
the record it has just printed cannot be published yet. Adding a domain that
the account already has is a `conflict`, so a second run needs the domain
looked up instead of added: `FindDomain` does that by name.

Give `New` an `https` URL. It refuses plain `http` to any host but this
machine, because the API key goes out with every request;
`mailvault.WithInsecureHTTP()` lifts that for a connection something else
already protects. The package documentation has runnable examples
(`example_test.go`, beside the package's source) and every method.

| Client | Paths it calls | With this server |
|---|---|---|
| `github.com/mailvault/mailvault/pkg/mailvault` | `/v1/…` | Yes. Client and server are in one repository and tested together at every commit: use the client from the version of the server you run. |
| `github.com/mailvault/mailvault-go-sdk` v0.1.0 | `/api/v1/…` | No. It was written for an earlier API, this server serves none of those paths, and its repository is archived. |
