// Command inbox-go waits for one message and opens it locally.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/mailvault/mailvault/pkg/mailvault"
	"github.com/mailvault/mailvault/pkg/mailvault/inboxcrypt"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: inbox-go INBOX_ID RECIPIENT CURSOR < identity.key")
	}
	since, err := strconv.ParseInt(os.Args[3], 10, 64)
	if err != nil || since < 0 || os.Args[1] == "" || os.Args[2] == "" {
		log.Fatal("provide an inbox ID, a recipient and a non-negative cursor")
	}
	client, err := mailvault.New(os.Getenv("MAILVAULT_API_URL"), mailvault.WithAPIKey(os.Getenv("MAILVAULT_API_KEY")))
	if err != nil {
		log.Fatal(err)
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		log.Fatal(err)
	}
	key, err := inboxcrypt.ParseIdentityFile(data)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	seq, err := receive(ctx, client, os.Args[1], os.Args[2], since, key)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Opened message %d locally.\n", seq)
}

func receive(ctx context.Context, client *mailvault.Client, id, to string, since int64, key string) (int64, error) {
	page, err := client.ListInboxMessages(ctx, id, mailvault.ListInboxMessagesOptions{Since: since, To: to, Limit: 1, Wait: 30 * time.Second})
	if err != nil {
		return 0, err
	}
	if len(page.Messages) == 0 {
		return 0, errors.New("no matching message in 30 seconds")
	}
	msg, err := client.GetInboxMessage(ctx, id, page.Messages[0].Seq)
	if err != nil {
		return 0, err
	}
	plain, err := inboxcrypt.Decrypt(msg.Ciphertext, key)
	if err != nil {
		return 0, err
	}
	payload, err := inboxcrypt.Parse(plain)
	if err != nil {
		return 0, err
	}
	if payload.Recipient != to || payload.Authentication.Action != "accept" {
		return 0, errors.New("unexpected recipient or authentication verdict")
	}
	// Process payload.Message here. Keep message content out of logs.
	return msg.Seq, nil
}
