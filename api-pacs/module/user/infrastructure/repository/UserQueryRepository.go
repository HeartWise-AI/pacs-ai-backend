package repository

import (
	"context"
	"errors"
	"log"
	"sync"

	"cloud.google.com/go/firestore"
	"firebase.google.com/go/v4/auth"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/user/domain/entity"
	"api-pacs/module/user/infrastructure/repository/types"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
)

// SelectUserPolicyAcceptances fetches only the exact versions needed for a
// policy status decision, avoiding a cross-field Firestore query and ensuring
// tenant/user isolation is part of each deterministic document key.
func (repository *UserQueryRepository) SelectUserPolicyAcceptances(ctx context.Context, tenantID, userID string, policies []entity.PolicyReference) ([]entity.UserPolicyAcceptance, error) {
	if len(policies) == 0 {
		return []entity.UserPolicyAcceptance{}, nil
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	var model entity.UserPolicyAcceptance
	refs := make([]*firestore.DocumentRef, 0, len(policies))
	for _, policy := range policies {
		acceptance := entity.UserPolicyAcceptance{
			TenantID:  tenantID,
			UserID:    userID,
			PolicyKey: policy.PolicyKey,
			Version:   policy.Version,
		}
		refs = append(refs, firestoreClient.Collection(model.GetModelName()).Doc(acceptance.DocumentID()))
	}

	snapshots, err := firestoreClient.GetAll(ctx, refs)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	acceptances := make([]entity.UserPolicyAcceptance, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if !snapshot.Exists() {
			continue
		}
		var acceptance entity.UserPolicyAcceptance
		if err := snapshot.DataTo(&acceptance); err != nil {
			log.Println(err)
			return nil, errors.New(apiError.FirestoreError)
		}
		if acceptance.TenantID != tenantID || acceptance.UserID != userID {
			log.Printf("[security] event=policy_acceptance_scope_mismatch tenant_id=%s user_id=%s", tenantID, userID)
			return nil, errors.New(apiError.FirestoreError)
		}
		acceptances = append(acceptances, acceptance)
	}
	return acceptances, nil
}

// UserQueryRepository handles the user query repository logic
type UserQueryRepository struct {
	FirebaseAdminSDK *firebaseadmin.FirebaseAdminSDK
}

// SelectTenantUserByEmail get tenant user by email
func (repository *UserQueryRepository) SelectTenantUserByEmail(ctx context.Context, tenantID, email string) (repositoryTypes.GetTenantUser, error) {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// tenant auth
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(tenantID)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}

	// get firebase auth user by email
	authUser, err := tenantAuth.GetUserByEmail(ctx, email)
	if err != nil {
		if auth.IsUserNotFound(err) {
			return repositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
		}
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// get firestore user
	var user entity.User

	// the profile is found by its id: it does not hold the email
	firestoreRes, err := firestoreClient.Collection(user.GetModelName()).Doc(authUser.UID).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
	}
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}

	err = firestoreRes.DataTo(&user)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}
	if user.TenantID != tenantID {
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
	}
	accessState := entity.ResolveAccountAccessState(user.AccessState, authUser.Disabled)
	backfillAccountAccessState(ctx, firestoreRes, user.AccessState, accessState)

	return repositoryTypes.GetTenantUser{
		ID:                authUser.UID,
		TenantID:          authUser.TenantID,
		Role:              user.Role,
		CustomRoleID:      user.CustomRoleID,
		AccessState:       accessState,
		Name:              authUser.DisplayName,
		Email:             authUser.Email,
		LicenseNo:         user.LicenseNo,
		Specialty:         user.Specialty,
		IsEmailVerified:   authUser.EmailVerified,
		IsAccountDisabled: authUser.Disabled,
		IsConsentSigned:   user.IsConsentSigned,
		IsAdminCreated:    user.IsAdminCreated,
		CreatedAt:         uint(user.CreatedAt),
		UpdatedAt:         uint(user.UpdatedAt),
	}, nil
}

// SelectTenantUserByID get tenant user by id
func (repository *UserQueryRepository) SelectTenantUserByID(ctx context.Context, tenantID, id string) (repositoryTypes.GetTenantUser, error) {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// tenant auth
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(tenantID)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}

	// get firebase auth user
	authUser, err := tenantAuth.GetUser(ctx, id)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// get firestore user
	var user entity.User

	firestoreRes, err := firestoreClient.Collection(user.GetModelName()).Doc(id).Get(ctx)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}

	err = firestoreRes.DataTo(&user)
	if err != nil {
		log.Println(err)
		return repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}
	accessState := entity.ResolveAccountAccessState(user.AccessState, authUser.Disabled)
	backfillAccountAccessState(ctx, firestoreRes, user.AccessState, accessState)

	return repositoryTypes.GetTenantUser{
		ID:                authUser.UID,
		TenantID:          authUser.TenantID,
		Role:              user.Role,
		CustomRoleID:      user.CustomRoleID,
		AccessState:       accessState,
		Name:              authUser.DisplayName,
		Email:             authUser.Email,
		LicenseNo:         user.LicenseNo,
		Specialty:         user.Specialty,
		IsEmailVerified:   authUser.EmailVerified,
		IsAccountDisabled: authUser.Disabled,
		IsConsentSigned:   user.IsConsentSigned,
		IsAdminCreated:    user.IsAdminCreated,
		CreatedAt:         uint(user.CreatedAt),
		UpdatedAt:         uint(user.UpdatedAt),
	}, nil
}

// SelectTenantUsers get tenant users
func (repository *UserQueryRepository) SelectTenantUsers(ctx context.Context, tenantID string) ([]repositoryTypes.GetTenantUser, error) {
	firebaseAuth, err := repository.FirebaseAdminSDK.App.Auth(ctx)
	if err != nil {
		log.Println(err)
		return []repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// tenant auth
	tenantAuth, err := firebaseAuth.TenantManager.AuthForTenant(tenantID)
	if err != nil {
		log.Println(err)
		return []repositoryTypes.GetTenantUser{}, errors.New(apiError.FirebaseAuthError)
	}

	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return []repositoryTypes.GetTenantUser{}, errors.New(apiError.FirestoreError)
	}

	users := []types.GetTenantUser{} // empty
	var m = sync.Mutex{}
	eg, egCtx := errgroup.WithContext(ctx)

	iter := tenantAuth.Users(ctx, "")

	for {
		authUser, err := iter.Next()
		if err == iterator.Done {
			break
		}

		if err != nil {
			log.Println(err)
			return []types.GetTenantUser{}, err
		}

		eg.Go(func() error {
			m.Lock()
			defer m.Unlock()

			var user entity.User
			doc, err := firestoreClient.Collection(user.GetModelName()).Doc(authUser.UID).Get(egCtx)
			if err != nil {
				log.Println(err)
				return err
			}

			err = doc.DataTo(&user)
			if err != nil {
				log.Println(err)
				return err
			}
			accessState := entity.ResolveAccountAccessState(user.AccessState, authUser.Disabled)
			backfillAccountAccessState(egCtx, doc, user.AccessState, accessState)

			users = append(users, types.GetTenantUser{
				ID:                authUser.UID,
				TenantID:          user.TenantID,
				Role:              user.Role,
				CustomRoleID:      user.CustomRoleID,
				AccessState:       accessState,
				Name:              authUser.DisplayName,
				Email:             authUser.Email,
				LicenseNo:         user.LicenseNo,
				Specialty:         user.Specialty,
				IsEmailVerified:   authUser.EmailVerified,
				IsAccountDisabled: authUser.Disabled,
				IsConsentSigned:   user.IsConsentSigned,
				IsAdminCreated:    user.IsAdminCreated,
				CreatedAt:         uint(user.CreatedAt),
				UpdatedAt:         uint(user.UpdatedAt),
			})

			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return []types.GetTenantUser{}, err
	}

	if len(users) == 0 {
		return []types.GetTenantUser{}, errors.New(apiError.MissingRecord)
	}

	return users, nil
}

// backfillAccountAccessState lazily migrates existing profiles. Reads remain
// available if the compatibility write fails; subsequent reads retry it.
func backfillAccountAccessState(ctx context.Context, doc *firestore.DocumentSnapshot, storedState, resolvedState string) {
	if storedState != "" {
		return
	}
	if _, err := doc.Ref.Update(ctx, []firestore.Update{{Path: "access_state", Value: resolvedState}}); err != nil {
		log.Printf("[security] event=account_access_state_backfill_failed user_id=%s error=%v", doc.Ref.ID, err)
	}
}

// SelectTenantUserEmailInvitesByEmail gets every invite of an email in a
// tenant, in a stable order: invites created before their document id came from
// the email may be duplicates. The email is looked up normalized, and as given
// for an invite stored that way.
func (repository *UserQueryRepository) SelectTenantUserEmailInvitesByEmail(ctx context.Context, tenantID, email string) ([]entity.UserEmailInvite, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	emails := []string{entity.NormalizeInviteEmail(email)}
	if email != emails[0] {
		emails = append(emails, email)
	}
	var model entity.UserEmailInvite
	invites := []entity.UserEmailInvite{}
	for _, email := range emails {
		docs, err := firestoreClient.Collection(model.GetModelName()).Where("tenant_id", "==", tenantID).Where("email", "==", email).Documents(ctx).GetAll()
		if err != nil {
			log.Println(err)
			return nil, errors.New(apiError.FirestoreError)
		}
		for _, doc := range docs {
			invite, err := emailInviteFrom(doc)
			if err != nil {
				return nil, err
			}
			invites = append(invites, invite)
		}
	}

	return invites, nil
}

// emailInviteFrom decodes an invite into a new value: Firestore leaves a field
// that the document lacks as it was, here the status of another invite.
func emailInviteFrom(doc *firestore.DocumentSnapshot) (entity.UserEmailInvite, error) {
	var invite entity.UserEmailInvite
	if err := doc.DataTo(&invite); err != nil {
		log.Println(err)
		return entity.UserEmailInvite{}, errors.New(apiError.FirestoreError)
	}
	invite.ID = doc.Ref.ID
	return invite, nil
}

// SelectTenantUserEmailInviteByID get tenant user email invite by id
func (repository *UserQueryRepository) SelectTenantUserEmailInviteByID(ctx context.Context, tenantID, ID string) (entity.UserEmailInvite, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return entity.UserEmailInvite{}, errors.New(apiError.FirestoreError)
	}

	// query tenant user email invite by id
	var userEmailInvite entity.UserEmailInvite

	firestoreRes, err := firestoreClient.Collection(userEmailInvite.GetModelName()).Doc(ID).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
		}
		log.Println(err)
		return entity.UserEmailInvite{}, errors.New(apiError.FirestoreError)
	}

	if !firestoreRes.Exists() {
		return entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
	}

	userEmailInvite, err = emailInviteFrom(firestoreRes)
	if err != nil {
		return entity.UserEmailInvite{}, err
	}
	// Invites of another tenant read as missing.
	if userEmailInvite.TenantID != tenantID {
		return entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
	}

	return userEmailInvite, nil
}

// SelectTenantUserEmailInvites selects user email invites
func (repository *UserQueryRepository) SelectTenantUserEmailInvites(ctx context.Context, tenantID string) ([]entity.UserEmailInvite, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return []entity.UserEmailInvite{}, errors.New(apiError.FirestoreError)
	}

	var userEmailInvites []entity.UserEmailInvite

	var m = sync.Mutex{}
	eg, egCtx := errgroup.WithContext(ctx)

	eg.Go(func() error {
		m.Lock()
		defer m.Unlock()

		var model entity.UserEmailInvite

		iter := firestoreClient.Collection(model.GetModelName()).Where("tenant_id", "==", tenantID).Documents(egCtx)
		for {
			doc, err := iter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				log.Println(err)
				return errors.New(apiError.FirestoreError)
			}

			userEmailInvite, err := emailInviteFrom(doc)
			if err != nil {
				return err
			}

			userEmailInvites = append(userEmailInvites, userEmailInvite)
		}

		return nil
	})

	if err := eg.Wait(); err != nil {
		return []entity.UserEmailInvite{}, err
	}

	if len(userEmailInvites) == 0 {
		return []entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
	}

	return userEmailInvites, nil
}

// SelectUserMetadataByID get user metadata by id
func (repository *UserQueryRepository) SelectUserMetadataByID(ctx context.Context, userID string) (entity.UserMetadata, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return entity.UserMetadata{}, errors.New(apiError.FirestoreError)
	}

	// get firestore user metadata
	var userMetadata entity.UserMetadata

	firestoreRes, err := firestoreClient.Collection(userMetadata.GetModelName()).Doc(userID).Get(ctx)
	if err != nil {
		log.Println(err)
		if status.Code(err) == codes.NotFound {
			return entity.UserMetadata{}, errors.New(apiError.MissingRecord)
		}
		return entity.UserMetadata{}, errors.New(apiError.FirestoreError)
	}

	err = firestoreRes.DataTo(&userMetadata)
	if err != nil {
		log.Println(err)
		return entity.UserMetadata{}, errors.New(apiError.FirestoreError)
	}

	return userMetadata, nil
}
