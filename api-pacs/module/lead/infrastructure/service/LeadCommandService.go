package service

import (
	"context"
	"errors"
	"sync"
	"time"

	cloudflareAPITypes "api-pacs/infrastructures/providers/api/cloudflare/types"
	mailchimpAPITypes "api-pacs/infrastructures/providers/api/mailchimp/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/lead/infrastructure/service/types"
)

// LeadCommandService handles the lead command service logic
type LeadCommandService struct {
	mailchimpAPITypes.MailchimpAPIInterface
	cloudflareAPITypes.CloudflareAPIInterface

	mu            sync.Mutex
	writeCounters map[string]leadWriteCounter
}

// AddContactForm adds a contact form to the mailchimp list
func (service *LeadCommandService) AddContactForm(ctx context.Context, data types.AddContactForm) error {
	if err := service.authorizeLeadWrite(ctx, data.Token, data.Email, data.ClientIP); err != nil {
		return err
	}

	err := service.MailchimpAPIInterface.AddContactForm(ctx, mailchimpAPITypes.AddContactFormRequest{
		Name:    data.Name,
		Email:   data.Email,
		Message: data.Message,
	})
	if err != nil {
		return err
	}

	return nil
}

// Subscribe adds a subscriber to the mailchimp list
func (service *LeadCommandService) Subscribe(ctx context.Context, data types.Subscribe) error {
	if err := service.authorizeLeadWrite(ctx, data.Token, data.Email, data.ClientIP); err != nil {
		return err
	}

	err := service.MailchimpAPIInterface.Subscribe(ctx, data.Email)
	if err != nil {
		return err
	}

	return nil
}

func (service *LeadCommandService) authorizeLeadWrite(ctx context.Context, token, email, clientIP string) error {
	res, err := service.CloudflareAPIInterface.ValidateTurnstileToken(ctx, token)
	if err != nil {
		return err
	}

	if !res.Success {
		return errors.New(apiError.UnauthorizedAccess)
	}

	if retryAfter := service.reserveLeadWrite(time.Now(), email, clientIP); retryAfter > 0 {
		return &apiError.LeadRateLimitError{RetryAfterSeconds: int((retryAfter + time.Second - 1) / time.Second)}
	}

	return nil
}
