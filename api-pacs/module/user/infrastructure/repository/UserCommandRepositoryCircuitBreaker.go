package repository

import (
	"context"

	"github.com/afex/hystrix-go/hystrix"

	hystrix_config "api-pacs/configs/hystrix"
	"api-pacs/module/user/domain/entity"
	"api-pacs/module/user/domain/repository"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
)

// UserCommandRepositoryCircuitBreaker circuit breaker for user command repository
type UserCommandRepositoryCircuitBreaker struct {
	repository.UserCommandRepositoryInterface
}

var config = hystrix_config.Config{}

// DeleteTenantUser is the decorator for the user repository to delete tenant user
func (repository *UserCommandRepositoryCircuitBreaker) DeleteTenantUser(ctx context.Context, tenantID, id string) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("delete_tenant_user", config.Settings())
	errors := hystrix.Go("delete_tenant_user", func() error {
		err := repository.UserCommandRepositoryInterface.DeleteTenantUser(ctx, tenantID, id)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// DeleteTenantUserEmailInvite is the decorator for the user repository to delete tenant user email invite
func (repository *UserCommandRepositoryCircuitBreaker) DeleteTenantUserEmailInvite(ctx context.Context, ID string) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("delete_tenant_user_email_invite", config.Settings())
	errors := hystrix.Go("delete_tenant_user_email_invite", func() error {
		err := repository.UserCommandRepositoryInterface.DeleteTenantUserEmailInvite(ctx, ID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// InsertTenantUser is the decorator for the user repository to insert tenant user
func (repository *UserCommandRepositoryCircuitBreaker) InsertTenantUser(ctx context.Context, data repositoryTypes.CreateTenantUser) (string, error) {
	output := make(chan string, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("insert_tenant_user", config.Settings())
	errors := hystrix.Go("insert_tenant_user", func() error {
		id, err := repository.UserCommandRepositoryInterface.InsertTenantUser(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- id
		return nil
	}, nil)

	select {
	case out := <-output:
		return out, nil
	case err := <-errChan:
		return "", err
	case err := <-errors:
		return "", err
	}
}

// InsertUserPolicyAcceptances decorates append-only policy acceptance persistence.
func (repository *UserCommandRepositoryCircuitBreaker) InsertUserPolicyAcceptances(ctx context.Context, acceptances []entity.UserPolicyAcceptance) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("insert_user_policy_acceptances", config.Settings())
	errors := hystrix.Go("insert_user_policy_acceptances", func() error {
		if err := repository.UserCommandRepositoryInterface.InsertUserPolicyAcceptances(ctx, acceptances); err != nil {
			errChan <- err
			return nil
		}
		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// GenerateTenantUserEmailVerificationLink is the decorator for generating a Firebase email verification link.
func (repository *UserCommandRepositoryCircuitBreaker) GenerateTenantUserEmailVerificationLink(ctx context.Context, tenantID, email string) (string, error) {
	output := make(chan string, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("generate_tenant_user_email_verification_link", config.Settings())
	errors := hystrix.Go("generate_tenant_user_email_verification_link", func() error {
		link, err := repository.UserCommandRepositoryInterface.GenerateTenantUserEmailVerificationLink(ctx, tenantID, email)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- link
		return nil
	}, nil)

	select {
	case out := <-output:
		return out, nil
	case err := <-errChan:
		return "", err
	case err := <-errors:
		return "", err
	}
}

// InsertTenantUserEmailInvite is the decorator for the user repository to insert tenant user email invite
func (repository *UserCommandRepositoryCircuitBreaker) InsertTenantUserEmailInvite(ctx context.Context, data repositoryTypes.CreateTenantUserEmailInvite) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("insert_tenant_user_email_invite", config.Settings())
	errors := hystrix.Go("insert_tenant_user_email_invite", func() error {
		err := repository.UserCommandRepositoryInterface.InsertTenantUserEmailInvite(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// UpdateTenantUser decorator pattern to update tenant user
func (repository *UserCommandRepositoryCircuitBreaker) UpdateTenantUser(ctx context.Context, data repositoryTypes.UpdateTenantUser) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("update_tenant_user", config.Settings())
	errors := hystrix.Go("update_tenant_user", func() error {
		err := repository.UserCommandRepositoryInterface.UpdateTenantUser(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// UpdateTenantUserConsent decorator pattern to update tenant user consent
func (repository *UserCommandRepositoryCircuitBreaker) UpdateTenantUserConsent(ctx context.Context, data repositoryTypes.UpdateTenantUserConsent) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("update_tenant_user_consent", config.Settings())
	errors := hystrix.Go("update_tenant_user_consent", func() error {
		err := repository.UserCommandRepositoryInterface.UpdateTenantUserConsent(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// ChangeTenantUserEmailInvite decorator pattern to change a tenant user email invite
func (repository *UserCommandRepositoryCircuitBreaker) ChangeTenantUserEmailInvite(ctx context.Context, tenantID, ID string, change func(invite *entity.UserEmailInvite) error) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("change_tenant_user_email_invite", config.Settings())
	errors := hystrix.Go("change_tenant_user_email_invite", func() error {
		err := repository.UserCommandRepositoryInterface.ChangeTenantUserEmailInvite(ctx, tenantID, ID, change)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// UpdateTenantUserPassword decorator pattern to update tenant user password
func (repository *UserCommandRepositoryCircuitBreaker) UpdateTenantUserPassword(ctx context.Context, data repositoryTypes.UpdateTenantUserPassword) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("update_tenant_user_password", config.Settings())
	errors := hystrix.Go("update_tenant_user_password", func() error {
		err := repository.UserCommandRepositoryInterface.UpdateTenantUserPassword(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// UpdateUserViewerTourCompletedAt decorator pattern to set or clear the viewer tour completion time
func (repository *UserCommandRepositoryCircuitBreaker) UpdateUserViewerTourCompletedAt(ctx context.Context, data repositoryTypes.UpdateUserViewerTourCompletedAt) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("update_user_viewer_tour_completed_at", config.Settings())
	errors := hystrix.Go("update_user_viewer_tour_completed_at", func() error {
		err := repository.UserCommandRepositoryInterface.UpdateUserViewerTourCompletedAt(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}

// UpsertUserMetadata decorator pattern to upsert user metadata
func (repository *UserCommandRepositoryCircuitBreaker) UpsertUserMetadata(ctx context.Context, data repositoryTypes.UpsertUserMetadata) error {
	output := make(chan bool, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("upsert_user_metadata", config.Settings())
	errors := hystrix.Go("upsert_user_metadata", func() error {
		err := repository.UserCommandRepositoryInterface.UpsertUserMetadata(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- true
		return nil
	}, nil)

	select {
	case <-output:
		return nil
	case err := <-errChan:
		return err
	case err := <-errors:
		return err
	}
}
