package mailgun

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/mailgun/mailgun-go/v4"

	"api-pacs/infrastructures/providers/sdk/mailgun/types"
)

// MailgunSDK mailgun sdk
type MailgunSDK struct {
	MailgunImpl *mailgun.MailgunImpl
}

// NewMailgun creates a new mailgun client instance
func NewMailgun(config types.Config) (*MailgunSDK, error) {
	mailgunImpl := mailgun.NewMailgun(config.Domain, config.APIKey)

	return &MailgunSDK{
		MailgunImpl: mailgunImpl,
	}, nil
}

// SendEmail sends a plain-text email using mailgun. Bodies carry user-supplied
// names and addresses, so no HTML part is ever sent.
func (m *MailgunSDK) SendEmail(ctx context.Context, data types.MailgunSendEmailRequest) error {
	message := m.MailgunImpl.NewMessage(os.Getenv("MAILGUN_SENDER_EMAIL"), data.Subject, data.PlainTextBody, data.Recipient)

	ctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	resp, _, err := m.MailgunImpl.Send(ctx, message)
	if err != nil {
		return err
	}

	log.Printf("Email Resp: %s\n", resp)

	return nil
}
