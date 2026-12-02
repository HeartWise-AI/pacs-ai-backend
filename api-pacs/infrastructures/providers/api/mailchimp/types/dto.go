package types

type MailchimpStatus string

const (
	// PendingStatus makes Mailchimp send the double opt-in confirmation; the
	// address is not on the audience until its owner confirms.
	PendingStatus       MailchimpStatus = "pending"
	TransactionalStatus MailchimpStatus = "transactional"
)

type AddContactFormRequest struct {
	Name    string
	Email   string
	Message string
}

type Config struct {
	BaseURL string
	ListID  string
	APIKey  string
}
