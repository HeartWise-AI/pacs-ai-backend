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
