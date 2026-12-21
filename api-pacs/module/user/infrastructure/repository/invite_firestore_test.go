package repository

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	firebase "firebase.google.com/go/v4"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/user/domain/entity"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
)

// Runs against the Firestore emulator:
// FIRESTORE_EMULATOR_HOST=127.0.0.1:8080 go test ./module/user/infrastructure/repository/
func TestInviteIsConsumedOnceInFirestore(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST not set")
	}
	ctx := context.Background()
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: "demo-invites"})
	require.NoError(t, err)
	sdk := &firebaseadmin.FirebaseAdminSDK{App: app}
	command := &UserCommandRepository{FirebaseAdminSDK: sdk}
	query := &UserQueryRepository{FirebaseAdminSDK: sdk}
	require.NoError(t, command.InsertTenantUserEmailInvite(ctx, repositoryTypes.CreateTenantUserEmailInvite{
		ID: "invite-1", TenantID: "t", Code: "code", Email: "a@example.com", ExpiresAt: time.Now().Add(entity.InviteLifetime),
	}))
	t.Cleanup(func() { _ = command.DeleteTenantUserEmailInvite(ctx, "invite-1") })
	consume := func(invite *entity.UserEmailInvite) error { return invite.Consume("code", time.Now()) }

	require.EqualError(t, command.ChangeTenantUserEmailInvite(ctx, "other", "invite-1", consume), apiError.MissingRecord)
	require.EqualError(t, command.ChangeTenantUserEmailInvite(ctx, "t", "missing", consume), apiError.MissingRecord)

	errs := make([]error, 5)
	var done sync.WaitGroup
	for i := range errs {
		done.Add(1)
		go func() {
			defer done.Done()
			errs[i] = command.ChangeTenantUserEmailInvite(ctx, "t", "invite-1", consume)
		}()
	}
	done.Wait()
	used := 0
	for _, err := range errs {
		if err == nil {
			used++
			continue
		}
		require.ErrorIs(t, err, entity.ErrInviteNotUsable)
	}
	require.Equal(t, 1, used)
	invite, err := query.SelectTenantUserEmailInviteByID(ctx, "t", "invite-1")
	require.NoError(t, err)
	require.Equal(t, entity.InviteConsumed, invite.Status)
	require.NotNil(t, invite.VerifiedAt)

	require.NoError(t, command.ChangeTenantUserEmailInvite(ctx, "t", "invite-1", func(invite *entity.UserEmailInvite) error {
		return invite.Reissue("second", time.Now())
	}))
	invite, err = query.SelectTenantUserEmailInviteByID(ctx, "t", "invite-1")
	require.NoError(t, err)
	require.Equal(t, entity.InvitePending, invite.StatusAt(time.Now()))
	require.Nil(t, invite.VerifiedAt)
	require.Equal(t, "second", invite.Code)
}

// The harm: invites were decoded into one variable, so an old invite without
// a status showed the status, and the use, of the one read before it.
func TestInviteListAndLookupInFirestore(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST not set")
	}
	ctx := context.Background()
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: "demo-invite-list"})
	require.NoError(t, err)
	sdk := &firebaseadmin.FirebaseAdminSDK{App: app}
	command := &UserCommandRepository{FirebaseAdminSDK: sdk}
	query := &UserQueryRepository{FirebaseAdminSDK: sdk}
	client, err := app.Firestore(ctx)
	require.NoError(t, err)
	expiresAt := time.Now().Add(time.Hour)
	store := func(id, tenantID, email string, fields map[string]any) {
		document := map[string]any{"tenant_id": tenantID, "email": email, "code": "code-" + id, "expires_at": expiresAt.Unix()}
		for name, value := range fields {
			document[name] = value
		}
		_, err := client.Collection("user_email_invites").Doc(id).Set(ctx, document)
		require.NoError(t, err)
		t.Cleanup(func() { _ = command.DeleteTenantUserEmailInvite(ctx, id) })
	}
	store("a", "t", "a@example.com", map[string]any{"_id": "a", "status": "consumed", "verified_at": time.Now().Unix()})
	store("b", "t", "a@example.com", nil)
	store("c", "other", "a@example.com", nil)

	invites, err := query.SelectTenantUserEmailInvites(ctx, "t")
	require.NoError(t, err)
	byEmail, err := query.SelectTenantUserEmailInvitesByEmail(ctx, "t", "A@example.com")
	require.NoError(t, err)
	for _, found := range [][]entity.UserEmailInvite{invites, byEmail} {
		require.Len(t, found, 2, "only the tenant's")
		require.Equal(t, "b", found[1].ID)
		require.Equal(t, entity.InviteConsumed, found[0].StatusAt(time.Now()))
		require.Equal(t, entity.InvitePending, found[1].StatusAt(time.Now()))
		require.Nil(t, found[1].VerifiedAt)
	}
	none, err := query.SelectTenantUserEmailInvitesByEmail(ctx, "t", "nobody@example.com")
	require.NoError(t, err)
	require.Empty(t, none)

	id := entity.UserEmailInviteDocumentID("t", "new@example.com")
	invite := repositoryTypes.CreateTenantUserEmailInvite{ID: id, TenantID: "t", Code: "code", Email: "new@example.com", ExpiresAt: expiresAt}
	t.Cleanup(func() { _ = command.DeleteTenantUserEmailInvite(ctx, id) })
	require.NoError(t, command.InsertTenantUserEmailInvite(ctx, invite))
	require.EqualError(t, command.InsertTenantUserEmailInvite(ctx, invite), apiError.DuplicateRecord)
}
