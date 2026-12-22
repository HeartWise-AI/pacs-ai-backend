package repository

import (
	iamEntity "api-pacs/module/iam/domain/entity"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/user/domain/entity"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
)

// UserCommandRepository handles the user command repository logic
type UserCommandRepository struct {
	FirebaseAdminSDK *firebaseadmin.FirebaseAdminSDK
	userCreator      tenantUserCreator
}

const registrationRollbackTimeout = 10 * time.Second

type tenantUserCreator interface {
	CreateAuthUser(context.Context, repositoryTypes.CreateTenantUser) (string, error)
	CreateProfile(context.Context, string, repositoryTypes.CreateTenantUser) error
	DeleteAuthUser(context.Context, string) error
}

type firebaseTenantUserCreator struct {
	tenantAuth      *auth.TenantClient
	firestoreClient *firestore.Client
}

func (creator *firebaseTenantUserCreator) CreateAuthUser(ctx context.Context, data repositoryTypes.CreateTenantUser) (string, error) {
	params := (&auth.UserToCreate{}).
		Email(data.Email).
		EmailVerified(data.IsEmailVerified).
		Password(data.Password).
		DisplayName(data.Name).
		Disabled(false)

	authUser, err := creator.tenantAuth.CreateUser(ctx, params)
	if err != nil {
		return "", err
	}

	return authUser.UID, nil
}

func (creator *firebaseTenantUserCreator) CreateProfile(ctx context.Context, userID string, data repositoryTypes.CreateTenantUser) error {
	now := int(time.Now().Unix())
	user := entity.User{
		TenantID:       data.TenantID,
		Role:           data.Role,
		AccessState:    entity.AccountAccessActive,
		LicenseNo:      data.LicenseNo,
		Specialty:      data.Specialty,
		IsAdminCreated: data.IsAdminCreated,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	collectionPath := fmt.Sprintf("%s/%s", user.GetModelName(), userID)
	_, err := creator.firestoreClient.Doc(collectionPath).Create(ctx, user)
	return err
}

// UpdateTenantUserAccessState synchronizes the durable Firestore state with
// Firebase Auth. Firebase is disabled first so a suspended user cannot mint a
// new ID token while the profile update is in flight.
func (repository *UserCommandRepository) UpdateTenantUserAccessState(ctx context.Context, data repositoryTypes.UpdateTenantUserAccessState) error {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(data.TenantID)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}
	authUser, err := tenantAuth.GetUser(ctx, data.ID)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	disabled := data.AccessState == entity.AccountAccessSuspended
	if _, err = tenantAuth.UpdateUser(ctx, data.ID, (&auth.UserToUpdate{}).Disabled(disabled)); err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err == nil {
		var user entity.User
		_, err = firestoreClient.Doc(fmt.Sprintf("%s/%s", user.GetModelName(), data.ID)).Update(ctx, []firestore.Update{
			{Path: "access_state", Value: data.AccessState},
			{Path: "updated_at", Value: int(time.Now().Unix())},
		})
	}
	if err != nil {
		log.Println(err)
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registrationRollbackTimeout)
		defer cancel()
		if _, rollbackErr := tenantAuth.UpdateUser(rollbackCtx, data.ID, (&auth.UserToUpdate{}).Disabled(authUser.Disabled)); rollbackErr != nil {
			log.Printf("[security] severity=critical event=account_access_firebase_rollback_failed tenant_id=%s user_id=%s error=%v", data.TenantID, data.ID, rollbackErr)
		}
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

func (creator *firebaseTenantUserCreator) DeleteAuthUser(ctx context.Context, userID string) error {
	return creator.tenantAuth.DeleteUser(ctx, userID)
}

// DeleteTenantUser delete tenant user for tenant
func (repository *UserCommandRepository) DeleteTenantUser(ctx context.Context, tenantID, id string) error {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	// tenant auth
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(tenantID)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	// delete user in firebase auth
	err = tenantAuth.DeleteUser(ctx, id)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	// delete user in firestore
	var user entity.User

	collectionPath := fmt.Sprintf("%s/%s", user.GetModelName(), id)
	docRef := firestoreClient.Doc(collectionPath)

	_, err = docRef.Delete(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// DeleteTenantUserEmailInvite deletes a tenant user email invite
func (repository *UserCommandRepository) DeleteTenantUserEmailInvite(ctx context.Context, ID string) error {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	var emailInvite entity.UserEmailInvite

	collectionPath := fmt.Sprintf("%s/%s", emailInvite.GetModelName(), ID)
	docRef := firestoreClient.Doc(collectionPath)

	_, err = docRef.Delete(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// InsertTenantUser creates a new tenant user for tenant
func (repository *UserCommandRepository) InsertTenantUser(ctx context.Context, data repositoryTypes.CreateTenantUser) (string, error) {
	creator, err := repository.tenantUserCreatorFor(ctx, data.TenantID)
	if err != nil {
		return "", err
	}

	userID, err := creator.CreateAuthUser(ctx, data)
	if err != nil {
		if strings.Contains(err.Error(), "already exist") {
			return "", errors.New(apiError.DuplicateRecord)
		}

		log.Println(err)
		return "", errors.New(apiError.FirebaseAuthError)
	}

	if err := creator.CreateProfile(ctx, userID, data); err != nil {
		log.Println(err)
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registrationRollbackTimeout)
		defer cancel()
		if cleanupErr := creator.DeleteAuthUser(cleanupCtx, userID); cleanupErr != nil {
			log.Printf("[security] severity=critical event=registration_auth_rollback_failed tenant_id=%s user_id=%s error=%v", data.TenantID, userID, cleanupErr)
		} else {
			log.Printf("[security] event=registration_auth_rollback_completed tenant_id=%s user_id=%s", data.TenantID, userID)
		}
		return "", errors.New(apiError.FirestoreError)
	}

	return userID, nil
}

// InsertUserPolicyAcceptances atomically creates append-only acceptance records.
// Deterministic document IDs make retries idempotent without overwriting history.
func (repository *UserCommandRepository) InsertUserPolicyAcceptances(ctx context.Context, acceptances []entity.UserPolicyAcceptance) error {
	if len(acceptances) == 0 {
		return nil
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	var model entity.UserPolicyAcceptance
	err = firestoreClient.RunTransaction(ctx, func(ctx context.Context, transaction *firestore.Transaction) error {
		type pendingAcceptance struct {
			ref        *firestore.DocumentRef
			acceptance entity.UserPolicyAcceptance
		}
		pending := make([]pendingAcceptance, 0, len(acceptances))

		// Firestore requires every transaction read to happen before its first write.
		for _, acceptance := range acceptances {
			ref := firestoreClient.Collection(model.GetModelName()).Doc(acceptance.DocumentID())
			snapshot, getErr := transaction.Get(ref)
			if getErr == nil {
				var existing entity.UserPolicyAcceptance
				if dataErr := snapshot.DataTo(&existing); dataErr != nil {
					return dataErr
				}
				if existing.TenantID != acceptance.TenantID || existing.UserID != acceptance.UserID ||
					existing.PolicyKey != acceptance.PolicyKey || existing.Version != acceptance.Version {
					return errors.New("policy acceptance document identity mismatch")
				}
				continue
			}
			if status.Code(getErr) != codes.NotFound {
				return getErr
			}
			pending = append(pending, pendingAcceptance{ref: ref, acceptance: acceptance})
		}

		for _, item := range pending {
			if createErr := transaction.Create(item.ref, item.acceptance); createErr != nil {
				return createErr
			}
		}
		return nil
	})
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

func (repository *UserCommandRepository) tenantUserCreatorFor(ctx context.Context, tenantID string) (tenantUserCreator, error) {
	if repository.userCreator != nil {
		return repository.userCreator, nil
	}

	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirebaseAuthError)
	}

	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(tenantID)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirebaseAuthError)
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	return &firebaseTenantUserCreator{
		tenantAuth:      tenantAuth,
		firestoreClient: firestoreClient,
	}, nil
}

// GenerateTenantUserEmailVerificationLink generates a Firebase email verification link.
func (repository *UserCommandRepository) GenerateTenantUserEmailVerificationLink(ctx context.Context, tenantID, email string) (string, error) {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return "", errors.New(apiError.FirebaseAuthError)
	}

	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(tenantID)
	if err != nil {
		log.Println(err)
		return "", errors.New(apiError.FirebaseAuthError)
	}

	verifyLink, err := tenantAuth.EmailVerificationLink(ctx, email)
	if err != nil {
		log.Println(err)
		return "", errors.New(apiError.FirebaseAuthError)
	}

	return verifyLink, nil
}

// InsertTenantUserEmailInvite creates a new tenant user email invite
func (repository *UserCommandRepository) InsertTenantUserEmailInvite(ctx context.Context, data repositoryTypes.CreateTenantUserEmailInvite) error {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	// create user email invite in firestore
	emailInvite := entity.UserEmailInvite{
		ID:        data.ID,
		TenantID:  data.TenantID,
		Code:      data.Code,
		Email:     data.Email,
		Status:    entity.InvitePending,
		ExpiresAt: int(data.ExpiresAt.Unix()),
		CreatedAt: int(time.Now().Unix()),
		UpdatedAt: int(time.Now().Unix()),
	}

	collectionPath := fmt.Sprintf("%s/%s", emailInvite.GetModelName(), data.ID)
	docRef := firestoreClient.Doc(collectionPath)

	_, err = docRef.Create(ctx, emailInvite)
	if status.Code(err) == codes.AlreadyExists {
		return errors.New(apiError.DuplicateRecord)
	}
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// UpdateTenantUser update tenant user for tenant
func (repository *UserCommandRepository) UpdateTenantUser(ctx context.Context, data repositoryTypes.UpdateTenantUser) error {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	// tenant auth
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(data.TenantID)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	params := (&auth.UserToUpdate{}).
		DisplayName(data.Name)

	_, err = tenantAuth.UpdateUser(ctx, data.ID, params)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	var user entity.User

	// update user in firestore
	updateTenantUser := []firestore.Update{
		{Path: "role", Value: data.Role},
		{Path: "license_no", Value: data.LicenseNo},
		{Path: "specialty", Value: data.Specialty},
		{Path: "updated_at", Value: int(time.Now().Unix())},
	}
	// Custom roles apply to USER accounts only; promoting a member drops it.
	if data.Role != iamEntity.UserRole {
		updateTenantUser = append(updateTenantUser, firestore.Update{Path: "custom_role_id", Value: ""})
	}

	collectionPath := fmt.Sprintf("%s/%s", user.GetModelName(), data.ID)
	docRef := firestoreClient.Doc(collectionPath)

	_, err = docRef.Update(ctx, updateTenantUser)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// UpdateTenantUserConsent update tenant user consent for tenant
func (repository *UserCommandRepository) UpdateTenantUserConsent(ctx context.Context, data repositoryTypes.UpdateTenantUserConsent) error {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	var user entity.User

	// update user in firestore
	updateTenantUser := []firestore.Update{
		{Path: "is_consent_signed", Value: data.IsConsentSigned},
		{Path: "updated_at", Value: int(time.Now().Unix())},
	}

	collectionPath := fmt.Sprintf("%s/%s", user.GetModelName(), data.ID)
	docRef := firestoreClient.Doc(collectionPath)

	_, err = docRef.Update(ctx, updateTenantUser)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// ChangeTenantUserEmailInvite reads an invite of the tenant, applies change
// and writes it back in one transaction: of two registrations with one code,
// the second reads the invite already consumed.
func (repository *UserCommandRepository) ChangeTenantUserEmailInvite(ctx context.Context, tenantID, ID string, change func(invite *entity.UserEmailInvite) error) error {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	var model entity.UserEmailInvite
	docRef := firestoreClient.Collection(model.GetModelName()).Doc(ID)

	var refused error
	err = firestoreClient.RunTransaction(ctx, func(_ context.Context, transaction *firestore.Transaction) error {
		refused = nil
		snapshot, err := transaction.Get(docRef)
		if status.Code(err) == codes.NotFound {
			refused = errors.New(apiError.MissingRecord)
			return refused
		}
		if err != nil {
			return err
		}
		var invite entity.UserEmailInvite
		if err = snapshot.DataTo(&invite); err != nil {
			return err
		}
		if invite.TenantID != tenantID {
			refused = errors.New(apiError.MissingRecord)
			return refused
		}
		if refused = change(&invite); refused != nil {
			return refused
		}
		return transaction.Update(docRef, []firestore.Update{
			{Path: "status", Value: invite.Status},
			{Path: "code", Value: invite.Code},
			{Path: "expires_at", Value: invite.ExpiresAt},
			{Path: "verified_at", Value: invite.VerifiedAt},
			{Path: "updated_at", Value: invite.UpdatedAt},
		})
	})
	if refused != nil {
		return refused
	}
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// UpdateTenantUserPassword update tenant user password for tenant
// This also verifies the user email
func (repository *UserCommandRepository) UpdateTenantUserPassword(ctx context.Context, data repositoryTypes.UpdateTenantUserPassword) error {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	// tenant auth
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(data.TenantID)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	params := (&auth.UserToUpdate{}).
		Password(data.NewPassword).EmailVerified(true)

	_, err = tenantAuth.UpdateUser(ctx, data.ID, params)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirebaseAuthError)
	}

	return nil
}

// UpdateUserViewerTourCompletedAt sets or clears viewer_tour_completed_at on the
// user's metadata document, creating the document when it does not exist yet.
// Only the tour field and updated_at are touched on existing documents.
func (repository *UserCommandRepository) UpdateUserViewerTourCompletedAt(ctx context.Context, data repositoryTypes.UpdateUserViewerTourCompletedAt) error {
	var userMetadata entity.UserMetadata

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	docRef := firestoreClient.Doc(fmt.Sprintf("%s/%s", userMetadata.GetModelName(), data.UserID))
	now := int(time.Now().Unix())

	_, err = docRef.Create(ctx, entity.UserMetadata{
		UserID:                data.UserID,
		Metadata:              "{}",
		CreatedAt:             now,
		UpdatedAt:             now,
		ViewerTourCompletedAt: data.CompletedAt,
	})
	if err == nil {
		return nil
	}
	if status.Code(err) != codes.AlreadyExists {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	var completedAt interface{}
	if data.CompletedAt != nil {
		completedAt = *data.CompletedAt
	}

	_, err = docRef.Update(ctx, []firestore.Update{
		{Path: "viewer_tour_completed_at", Value: completedAt},
		{Path: "updated_at", Value: now},
	})
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}

// UpsertUserMetadata upserts user metadata
func (repository *UserCommandRepository) UpsertUserMetadata(ctx context.Context, data repositoryTypes.UpsertUserMetadata) error {
	var userMetadata entity.UserMetadata

	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	collectionPath := fmt.Sprintf("%s/%s", userMetadata.GetModelName(), data.UserID)
	docRef := firestoreClient.Doc(collectionPath)

	// try to insert user metadata
	_, err = docRef.Create(ctx, entity.UserMetadata{
		UserID:    data.UserID,
		Metadata:  data.Metadata,
		CreatedAt: int(time.Now().Unix()),
		UpdatedAt: int(time.Now().Unix()),
	})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			// update user metadata
			updateUserMetadata := []firestore.Update{
				{
					Path:  "metadata",
					Value: data.Metadata,
				},
				{
					Path:  "updated_at",
					Value: int(time.Now().Unix()),
				},
			}

			_, err = docRef.Update(ctx, updateUserMetadata)
			if err != nil {
				log.Println(err)
				return errors.New(apiError.FirestoreError)
			}

			return nil
		}

		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	return nil
}
