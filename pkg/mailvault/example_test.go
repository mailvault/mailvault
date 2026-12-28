package mailvault_test

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/mailvault/mailvault/internal/apitest"
	"github.com/mailvault/mailvault/pkg/mailvault"
)

// exampleServer stands in for a deployment, so the examples run as tests:
// it is an in-memory server, and what it returns is where a program of yours
// has its own server's https URL.
func exampleServer() (apiURL string, stop func()) {
	srv, _ := apitest.New(apitest.Config{})
	return srv.URL, srv.Close
}

// Register an account, claim a domain and set up one address on it. The
// address forwards nothing yet: the domain is pending until the TXT record
// in domain.DNS is published and VerifyDomain finds it.
func Example() {
	apiURL, stop := exampleServer() // yours: "https://mail.example.com"
	defer stop()
	ctx := context.Background()

	// Registering needs no key and returns the account's first one, the only
	// time its plaintext is shown.
	anonymous, err := mailvault.New(apiURL)
	if err != nil {
		log.Fatal(err)
	}
	user, key, err := anonymous.Register(ctx, "you@example.org", "")
	if err != nil {
		log.Fatal(err)
	}

	client, err := mailvault.New(apiURL, mailvault.WithAPIKey(key))
	if err != nil {
		log.Fatal(err)
	}

	domain, err := client.AddDomain(ctx, "example.com")
	if err != nil {
		log.Fatal(err)
	}

	// An address can be added before the domain is verified.
	alias := "hello"
	address, err := client.CreateAddress(ctx, mailvault.AddAddressInput{
		DomainID: domain.ID, LocalPart: &alias, Destinations: []string{"you@example.org"},
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(user.Email)
	fmt.Println(domain.Domain, domain.Status)
	fmt.Printf("%s@%s -> %v\n", *address.LocalPart, address.Domain, address.Destinations)

	// Output:
	// you@example.org
	// example.com pending
	// hello@example.com -> [you@example.org]
}

// A failure the API reported is an *Error carrying the API's stable code,
// which is what to branch on: the message is for people.
func ExampleError() {
	apiURL, stop := exampleServer() // yours: "https://mail.example.com"
	defer stop()
	ctx := context.Background()

	client, err := mailvault.New(apiURL, mailvault.WithAPIKey("not-a-key"))
	if err != nil {
		log.Fatal(err)
	}

	_, err = client.Me(ctx)

	var apiErr *mailvault.Error
	if errors.As(err, &apiErr) {
		fmt.Println(apiErr.StatusCode, apiErr.Code)
	}

	// Output:
	// 401 unauthorized
}
