package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"
	"github.com/stretchr/testify/require"

	cloudflareAPITypes "api-pacs/infrastructures/providers/api/cloudflare/types"
	mailgunTypes "api-pacs/infrastructures/providers/sdk/mailgun/types"
	apiError "api-pacs/internal/errors"
	elasticsearchApplication "api-pacs/module/elasticsearch/application"
	elasticsearchTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	iamEntity "api-pacs/module/iam/domain/entity"
	tenantApplication "api-pacs/module/tenant/application"
	tenantTypes "api-pacs/module/tenant/infrastructure/service/types"
	"api-pacs/module/user/domain/entity"
	"api-pacs/module/user/domain/repository"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
	serviceTypes "api-pacs/module/user/infrastructure/service/types"
)

// inviteStore keeps users and invites in memory; ChangeTenantUserEmailInvite
// is atomic, like the Firestore transaction.
type inviteStore struct {
	repository.UserCommandRepositoryInterface
	repository.UserQueryRepositoryInterface
	mutex     sync.Mutex
	users     map[string]repositoryTypes.GetTenantUser
	invites   map[string]entity.UserEmailInvite
	insertErr error
	// lookedForUser runs once, after a lookup by email.
	lookedForUser func()
	policyErr     error
	// bothLooked holds registrations until each has read the invite.
	bothLooked *sync.WaitGroup
}

func (store *inviteStore) SelectTenantUserByID(_ context.Context, tenantID, id string) (repositoryTypes.GetTenantUser, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	if user, ok := store.users[id]; ok && user.TenantID == tenantID {
		return user, nil
	}
	return repositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
}

func (store *inviteStore) SelectTenantUserByEmail(_ context.Context, tenantID, email string) (repositoryTypes.GetTenantUser, error) {
	if after := store.lookedForUser; after != nil {
		store.lookedForUser = nil
		defer after()
	}
	store.mutex.Lock()
	defer store.mutex.Unlock()
	for _, user := range store.users {
		if user.TenantID == tenantID && user.Email == email {
			return user, nil
		}
	}
	return repositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
}

func (store *inviteStore) SelectTenantUserEmailInvitesByEmail(_ context.Context, tenantID, email string) ([]entity.UserEmailInvite, error) {
	if store.bothLooked != nil {
		store.bothLooked.Done()
		store.bothLooked.Wait()
	}
	store.mutex.Lock()
	defer store.mutex.Unlock()
	found := []entity.UserEmailInvite{}
	for _, id := range slices.Sorted(maps.Keys(store.invites)) {
		invite := store.invites[id]
		if invite.TenantID == tenantID && (invite.Email == entity.NormalizeInviteEmail(email) || invite.Email == email) {
			found = append(found, invite)
		}
	}
	return found, nil
}

func (store *inviteStore) SelectTenantUserEmailInviteByID(_ context.Context, tenantID, id string) (entity.UserEmailInvite, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	if invite, ok := store.invites[id]; ok && invite.TenantID == tenantID {
		return invite, nil
	}
	return entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
}

func (store *inviteStore) InsertTenantUser(_ context.Context, data repositoryTypes.CreateTenantUser) (string, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	if store.insertErr != nil {
		return "", store.insertErr
	}
	id := generateID()
	store.users[id] = repositoryTypes.GetTenantUser{ID: id, TenantID: data.TenantID, Email: data.Email, Role: data.Role, AccessState: entity.AccountAccessActive}
	return id, nil
}

func (store *inviteStore) DeleteTenantUser(_ context.Context, tenantID, id string) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	if store.users[id].TenantID == tenantID {
		delete(store.users, id)
	}
	return nil
}

func (store *inviteStore) InsertUserPolicyAcceptances(context.Context, []entity.UserPolicyAcceptance) error {
	return store.policyErr
}

func (store *inviteStore) InsertTenantUserEmailInvite(_ context.Context, data repositoryTypes.CreateTenantUserEmailInvite) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	if _, exists := store.invites[data.ID]; exists {
		return errors.New(apiError.DuplicateRecord)
	}
	store.invites[data.ID] = entity.UserEmailInvite{ID: data.ID, TenantID: data.TenantID, Email: data.Email, Code: data.Code, ExpiresAt: int(data.ExpiresAt.Unix())}
	return nil
}

func (store *inviteStore) ChangeTenantUserEmailInvite(_ context.Context, tenantID, id string, change func(*entity.UserEmailInvite) error) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	invite, ok := store.invites[id]
	if !ok || invite.TenantID != tenantID {
		return errors.New(apiError.MissingRecord)
	}
	if err := change(&invite); err != nil {
		return err
	}
	store.invites[id] = invite
	return nil
}

func (store *inviteStore) onlyInvite(t *testing.T) entity.UserEmailInvite {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	require.Len(t, store.invites, 1)
	for _, invite := range store.invites {
		return invite
	}
	return entity.UserEmailInvite{}
}

type revokedLinks struct {
	users []string
	err   error
}

func (links *revokedLinks) RevokeUserAccountLinks(_ context.Context, _, userID string) error {
	links.users = append(links.users, userID)
	return links.err
}

type quietMail struct {
	mailgunTypes.MailgunSDKInterface
}

func (quietMail) SendEmail(context.Context, mailgunTypes.MailgunSendEmailRequest) error { return nil }

type quietLogs struct {
	elasticsearchApplication.ElasticsearchCommandServiceInterface
}

func (quietLogs) CreateAdminInviteLog(context.Context, elasticsearchTypes.CreateAdminInviteLog) (*index.Response, error) {
	return nil, nil
}

func (quietLogs) CreateAdminMemberLog(context.Context, elasticsearchTypes.CreateAdminMemberLog) (*index.Response, error) {
	return nil, nil
}

func newInviteService() (*UserCommandService, *inviteStore, *revokedLinks) {
	store := &inviteStore{invites: map[string]entity.UserEmailInvite{}, users: map[string]repositoryTypes.GetTenantUser{
		"owner": {ID: "owner", TenantID: "tenant-a", Role: iamEntity.OwnerRole, AccessState: entity.AccountAccessActive},
	}}
	links := &revokedLinks{}
	return &UserCommandService{
		CloudflareAPIInterface:               passingChecks{},
		RegistrationRateLimiterInterface:     passingChecks{},
		UserCommandRepositoryInterface:       store,
		UserQueryRepositoryInterface:         store,
		TenantQueryServiceInterface:          inviteTenants{},
		ElasticsearchCommandServiceInterface: quietLogs{},
		IAMCommandServiceInterface:           &accountAccessIAM{sequence: &[]string{}},
		MailgunSDKInterface:                  quietMail{},
		PolicyCatalog:                        testPolicyCatalog(),
		AccountLinks:                         links,
	}, store, links
}

func inviteSomeone(t *testing.T, service *UserCommandService, store *inviteStore) entity.UserEmailInvite {
	require.NoError(t, service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-a", Email: "new@example.com"}))
	return store.onlyInvite(t)
}

func register(service *UserCommandService, code string) error {
	return service.RegisterTenantUser(context.Background(), serviceTypes.RegisterTenantUser{
		TenantID: "tenant-a", TurnstileToken: "token", Name: "New User", Email: "new@example.com", Password: "ValidPassword!",
		Code: &code, PolicyAcceptances: currentPolicyAcceptanceInputs(),
	})
}

func deleteAccount(service *UserCommandService, store *inviteStore) (string, error) {
	user, err := store.SelectTenantUserByEmail(context.Background(), "tenant-a", "new@example.com")
	if err != nil {
		return "", err
	}
	return user.ID, service.DeleteTenantUser(context.Background(), serviceTypes.DeleteTenantUser{
		TenantID: "tenant-a", ActorUserID: "owner", ActorRole: iamEntity.OwnerRole, TargetUserID: user.ID,
	})
}

// The harm: a code stayed valid after its use, so a deleted person could
// register again with the old link.
func TestAUsedInviteCannotRegisterAgainAfterTheAccountIsDeleted(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	require.NoError(t, register(service, invite.Code))
	_, err := deleteAccount(service, store)
	require.NoError(t, err)
	require.EqualError(t, register(service, invite.Code), apiError.UnauthorizedAccess)
	require.Len(t, store.users, 1, "only the owner is left")
}

// The harm: the invite of a deleted account refused every new invite.
func TestADeletedPersonCanBeInvitedAgain(t *testing.T) {
	service, store, links := newInviteService()
	first := inviteSomeone(t, service, store)
	require.NoError(t, register(service, first.Code))
	userID, err := deleteAccount(service, store)
	require.NoError(t, err)
	require.Equal(t, []string{userID}, links.users, "the sign-in links go with the account")

	second := inviteSomeone(t, service, store)
	require.NotEqual(t, first.Code, second.Code)
	require.EqualError(t, register(service, first.Code), apiError.UnauthorizedAccess)
	require.NoError(t, register(service, second.Code))
}

// The harm: both registrations passed the check and used the code.
func TestTwoRegistrationsAtOnceUseACodeOnce(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	store.bothLooked = &sync.WaitGroup{}
	store.bothLooked.Add(2)
	errs := make([]error, 2)
	var done sync.WaitGroup
	for i := range errs {
		done.Add(1)
		go func() { defer done.Done(); errs[i] = register(service, invite.Code) }()
	}
	done.Wait()
	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	require.NoError(t, errs[0])
	require.EqualError(t, errs[1], apiError.UnauthorizedAccess)
	require.Len(t, store.users, 2)
}

func TestAFailedRegistrationGivesTheInviteBack(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	store.insertErr = errors.New(apiError.FirebaseAuthError)
	require.EqualError(t, register(service, invite.Code), apiError.FirebaseAuthError)
	store.insertErr, store.policyErr = nil, errors.New(apiError.FirestoreError)
	require.EqualError(t, register(service, invite.Code), apiError.FirestoreError)
	store.policyErr = nil
	require.NoError(t, register(service, invite.Code))
	require.Equal(t, entity.InviteConsumed, store.onlyInvite(t).Status)
}

func TestSendRefusesOnlyAnOpenInvite(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	send := func() error {
		return service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-a", Email: "new@example.com"})
	}
	require.EqualError(t, send(), apiError.DuplicateRecord)
	invite.ExpiresAt = int(time.Now().Add(-time.Minute).Unix())
	store.invites[invite.ID] = invite
	require.EqualError(t, register(service, invite.Code), apiError.UnauthorizedAccess)
	require.NoError(t, send(), "an expired invite is issued again")
	require.NoError(t, register(service, store.onlyInvite(t).Code))
	require.EqualError(t, send(), apiError.DuplicateRecord, "the person has an account")
}

func TestAccountIsKeptWhenItsLinksCannotBeRevoked(t *testing.T) {
	service, store, links := newInviteService()
	invite := inviteSomeone(t, service, store)
	require.NoError(t, register(service, invite.Code))
	links.err = errors.New("down")
	_, err := deleteAccount(service, store)
	require.EqualError(t, err, apiError.DatabaseError)
	links.err = nil
	_, err = deleteAccount(service, store)
	require.NoError(t, err, "the deletion can be retried")
}

type inviteTenants struct {
	tenantApplication.TenantQueryServiceInterface
}

func (inviteTenants) GetTenantByID(context.Context, string) (tenantTypes.GetTenantResult, error) {
	return tenantTypes.GetTenantResult{ID: "tenant-a", OnboardingEnableRegistration: true}, nil
}

// passingChecks lets every registration through the bot and rate checks.
type passingChecks struct {
	cloudflareAPITypes.CloudflareAPIInterface
}

func (passingChecks) ValidateTurnstileToken(context.Context, string) (cloudflareAPITypes.ValidateTurnstileTokenResponse, error) {
	return cloudflareAPITypes.ValidateTurnstileTokenResponse{Success: true}, nil
}

func (passingChecks) CheckRegistrationAttempt(context.Context, serviceTypes.RegistrationRateLimit) (time.Duration, error) {
	return 0, nil
}

func resend(service *UserCommandService, tenantID, id string) error {
	return service.ResendTenantUserEmailInvite(context.Background(), serviceTypes.ResendTenantUserEmailInvite{TenantID: tenantID, ID: id})
}

func TestResendReplacesTheCode(t *testing.T) {
	service, store, _ := newInviteService()
	first := inviteSomeone(t, service, store)
	require.NoError(t, resend(service, "tenant-a", first.ID))
	require.EqualError(t, register(service, first.Code), apiError.UnauthorizedAccess)
	require.NoError(t, register(service, store.onlyInvite(t).Code))
}

// The harm: resending the invite of a member issued a working code, valid
// again as soon as the account was deleted.
func TestResendIsRefusedForAPersonWithAnAccount(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	require.NoError(t, register(service, invite.Code))
	require.EqualError(t, resend(service, "tenant-a", invite.ID), apiError.DuplicateRecord)
	require.Equal(t, entity.InviteConsumed, store.onlyInvite(t).StatusAt(time.Now()))
}

func TestInvitesOfAnotherTenantAreOutOfReach(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	require.EqualError(t, resend(service, "tenant-b", invite.ID), apiError.MissingRecord)
	require.EqualError(t, service.DeleteTenantUserEmailInvite(context.Background(), "tenant-b", invite.ID), apiError.MissingRecord)
	require.Equal(t, invite, store.onlyInvite(t))
	// The same person can be invited by both tenants, and leave one.
	require.NoError(t, service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-b", Email: "new@example.com"}))
	require.Len(t, store.invites, 2)
	require.NoError(t, register(service, invite.Code))
	_, err := deleteAccount(service, store)
	require.NoError(t, err)
	other := store.invites[entity.UserEmailInviteDocumentID("tenant-b", "new@example.com")]
	require.Equal(t, entity.InvitePending, other.StatusAt(time.Now()))
}

// The harm: both administrators' invites were stored, and deleting the account
// revoked only one of them.
func TestTwoInvitationsAtOnceStoreOne(t *testing.T) {
	service, store, _ := newInviteService()
	store.bothLooked = &sync.WaitGroup{}
	store.bothLooked.Add(2)
	errs := make([]error, 2)
	var done sync.WaitGroup
	for i, email := range []string{"new@example.com", " New@Example.com"} {
		done.Add(1)
		go func() {
			defer done.Done()
			errs[i] = service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-a", Email: email})
		}()
	}
	done.Wait()
	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	require.NoError(t, errs[0])
	require.EqualError(t, errs[1], apiError.DuplicateRecord)
	require.Equal(t, "new@example.com", store.onlyInvite(t).Email)
}

// The harm: of two stored invites only the first was looked at: the code of
// the second was refused, and survived the deletion of the account.
func TestStoredDuplicateInvitesAreAllLookedAt(t *testing.T) {
	service, store, _ := newInviteService()
	expiresAt := int(time.Now().Add(time.Hour).Unix())
	for _, id := range []string{"a", "b", "c"} {
		store.invites[id] = entity.UserEmailInvite{ID: id, TenantID: "tenant-a", Email: "new@example.com", Code: "code-" + id, ExpiresAt: expiresAt}
	}
	closed := store.invites["a"]
	closed.Status = entity.InviteRevoked
	store.invites["a"] = closed
	require.EqualError(t, service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-a", Email: "new@example.com"}),
		apiError.DuplicateRecord, "one of them is still open")
	require.NoError(t, register(service, "code-b"))
	_, err := deleteAccount(service, store)
	require.NoError(t, err)
	for _, code := range []string{"code-a", "code-b", "code-c"} {
		require.EqualError(t, register(service, code), apiError.UnauthorizedAccess)
	}
}

// The harm: an account stored as New@Example.com left the invite of
// new@example.com open.
func TestDeletionRevokesTheInviteWhateverTheCaseOfTheEmail(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	require.NoError(t, service.revokeInviteAndLinks(context.Background(), "tenant-a", "user", "New@Example.com"))
	require.Equal(t, entity.InviteRevoked, store.invites[invite.ID].Status)
}

func TestRegistrationIsRefusedWhenItsInviteIsRemovedMeanwhile(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	service.UserCommandRepositoryInterface = &removedInvite{inviteStore: store}
	require.EqualError(t, register(service, invite.Code), apiError.UnauthorizedAccess)
}

type removedInvite struct{ *inviteStore }

func (*removedInvite) ChangeTenantUserEmailInvite(context.Context, string, string, func(*entity.UserEmailInvite) error) error {
	return errors.New(apiError.MissingRecord)
}

// The harm: a registration between the check for an account and the new code
// had its used invite opened again.
func TestResendDuringARegistrationDoesNotReopenTheInvite(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	store.lookedForUser = func() { require.NoError(t, register(service, invite.Code)) }
	require.EqualError(t, resend(service, "tenant-a", invite.ID), apiError.DuplicateRecord)
	require.Equal(t, entity.InviteConsumed, store.onlyInvite(t).Status)
}

// An invite used by a registration whose account is not stored yet.
func TestInviteOfARegistrationInProgressIsNotSentAgain(t *testing.T) {
	service, store, _ := newInviteService()
	invite := inviteSomeone(t, service, store)
	revoked := entity.UserEmailInvite{ID: "0", TenantID: "tenant-a", Email: invite.Email, Status: entity.InviteRevoked}
	store.invites["0"] = revoked
	require.NoError(t, store.ChangeTenantUserEmailInvite(context.Background(), "tenant-a", invite.ID, func(invite *entity.UserEmailInvite) error {
		return invite.Consume(invite.Code, time.Now())
	}))
	require.EqualError(t, service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-a", Email: "new@example.com"}),
		apiError.DuplicateRecord)
	require.Equal(t, revoked, store.invites["0"])
}

// Invites used before the status field were not revoked with their account.
func TestALegacyUsedInviteWithoutAnAccountIsSentAgain(t *testing.T) {
	service, store, _ := newInviteService()
	verifiedAt := int(time.Now().Unix())
	store.invites["legacy"] = entity.UserEmailInvite{ID: "legacy", TenantID: "tenant-a", Email: "new@example.com", Code: "old", VerifiedAt: &verifiedAt, ExpiresAt: verifiedAt}
	require.NoError(t, service.SendTenantUserEmailInvite(context.Background(), serviceTypes.SendTenantUserEmailInvite{TenantID: "tenant-a", Email: "new@example.com"}))
	require.NoError(t, register(service, store.onlyInvite(t).Code))
}
