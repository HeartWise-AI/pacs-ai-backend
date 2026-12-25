package rest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	identitytypes "api-pacs/infrastructures/providers/api/identitytoolkit/types"
	apiError "api-pacs/internal/errors"
	iamEntity "api-pacs/module/iam/domain/entity"
	iamServiceTypes "api-pacs/module/iam/infrastructure/service/types"
	orchestratorREST "api-pacs/module/orchestrator/interfaces/http/rest"
	userEntity "api-pacs/module/user/domain/entity"
	userRepository "api-pacs/module/user/domain/repository"
	userRepositoryTypes "api-pacs/module/user/infrastructure/repository/types"
	userService "api-pacs/module/user/infrastructure/service"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

// How a chat socket ends: revoked access, silent peers, close codes, shutdown.

// streamAccounts is the user directory behind the real user service.
type streamAccounts struct {
	userRepository.UserQueryRepositoryInterface
	userRepository.UserCommandRepositoryInterface
	mu    sync.Mutex
	users map[string]userRepositoryTypes.GetTenantUser
}

func (a *streamAccounts) SelectTenantUserByID(_ context.Context, tenantID, id string) (userRepositoryTypes.GetTenantUser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	user, ok := a.users[id]
	if !ok || user.TenantID != tenantID {
		return userRepositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
	}
	return user, nil
}

func (a *streamAccounts) SelectTenantUserEmailInvitesByEmail(context.Context, string, string) ([]userEntity.UserEmailInvite, error) {
	return nil, nil
}

func (a *streamAccounts) DeleteTenantUser(_ context.Context, _, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.users, id)
	return nil
}

func (a *streamAccounts) UpdateTenantUser(_ context.Context, data userRepositoryTypes.UpdateTenantUser) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	user := a.users[data.ID]
	user.Role = data.Role
	a.users[data.ID] = user
	return nil
}

func (a *streamAccounts) UpdateTenantUserAccessState(_ context.Context, data userRepositoryTypes.UpdateTenantUserAccessState) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	user := a.users[data.ID]
	user.AccessState = data.AccessState
	a.users[data.ID] = user
	return nil
}

func (a *streamAccounts) UpdateTenantUserPassword(context.Context, userRepositoryTypes.UpdateTenantUserPassword) error {
	return nil
}

// Each action goes through the real user and session services; only the user
// directory, Redis and the identity provider are stand-ins.
func TestChatStreamEndsWhenAccessIsTakenAway(t *testing.T) {
	const tenant, owner = "tenant-a", "owner-user"
	for name, action := range map[string]func(context.Context, *userService.UserCommandService) error{
		"suspended": func(ctx context.Context, users *userService.UserCommandService) error {
			return users.ChangeTenantUserAccess(ctx, userServiceTypes.ChangeTenantUserAccess{TenantID: tenant, ActorUserID: owner, TargetUserID: "user-a", AccessState: userEntity.AccountAccessSuspended})
		},
		"deleted": func(ctx context.Context, users *userService.UserCommandService) error {
			return users.DeleteTenantUser(ctx, userServiceTypes.DeleteTenantUser{TenantID: tenant, ActorUserID: owner, TargetUserID: "user-a"})
		},
		"role changed": func(ctx context.Context, users *userService.UserCommandService) error {
			return users.UpdateTenantUser(ctx, userServiceTypes.UpdateTenantUser{TenantID: tenant, ActorUserID: owner, ID: "user-a", Role: iamEntity.AdminRole})
		},
		"password changed": func(ctx context.Context, users *userService.UserCommandService) error {
			_, err := users.UpdateTenantUserPassword(ctx, userServiceTypes.UpdateTenantUserPassword{TenantID: tenant, ID: "user-a", CurrentPassword: "placeholder", NewPassword: "placeholder-2"})
			return err
		},
	} {
		for when, interval := range map[string]time.Duration{"while idle": 30 * time.Millisecond, "on resume": time.Hour} {
			t.Run(name+" "+when, func(t *testing.T) {
				redis, documents := newLoginAuditRedis(), newLoginAuditDocuments()
				command, query := newLoginAuditIAM(t, redis, documents)
				command.TenantIDTokenVerifierInterface = loginAuditVerifier{userID: "user-a"}
				command.IdentityToolkitAPIInterface = loginAuditIdentity{response: identitytypes.SignInWithPasswordResponse{IDToken: "placeholder-id-token", LocalID: "user-a", Email: "a@example.com"}}
				accounts := &streamAccounts{users: map[string]userRepositoryTypes.GetTenantUser{
					owner:    {ID: owner, TenantID: tenant, Role: iamEntity.OwnerRole, AccessState: userEntity.AccountAccessActive},
					"user-a": {ID: "user-a", TenantID: tenant, Role: iamEntity.UserRole, AccessState: userEntity.AccountAccessActive, Email: "a@example.com"},
				}}
				users := &userService.UserCommandService{
					UserCommandRepositoryInterface: accounts, UserQueryRepositoryInterface: accounts, IAMCommandServiceInterface: command,
					TenantQueryServiceInterface: &loginAuditTenants{name: "Example Workspace"}, ElasticsearchCommandServiceInterface: command.ElasticsearchCommandServiceInterface,
				}
				require.NoError(t, command.SetTokenSession(t.Context(), iamServiceTypes.SetTokenSession{SessionID: "session-a", TenantID: tenant, UserID: "user-a", Role: iamEntity.UserRole}))

				mock := newMockChat(t)
				gateway := newStreamGatewayFor(t, mock.URL, command, query, func(c *orchestratorREST.ChatStreamConfig) { c.SessionCheckInterval = interval })
				conn := gateway.browser(t, streamThread, "session-a")
				send(t, conn, resumeFrame)
				require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)

				// An open socket is not activity: its checks leave the expiry alone.
				before, ok := redis.expiry("session-a")
				require.True(t, ok)
				time.Sleep(100 * time.Millisecond)
				send(t, conn, resumeFrame)
				require.Eventually(t, func() bool { return len(mock.received()) == 2 }, 5*time.Second, 5*time.Millisecond)
				after, ok := redis.expiry("session-a")
				require.True(t, ok)
				require.Equal(t, before, after)

				require.NoError(t, action(t.Context(), users))
				if when == "on resume" {
					send(t, conn, resumeFrame)
				}
				requireClosed(t, conn, 4401)
				require.Len(t, mock.received(), 2)
			})
		}
	}
}

func TestChatStreamEndsWhenPoliciesMustBeAcceptedAgain(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.SessionCheckInterval = time.Hour })
	conn := gateway.browser(t, streamThread, "session-a")
	send(t, conn, resumeFrame)
	require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
	gateway.policy.missing.Store(true)
	send(t, conn, resumeFrame)
	requireClosed(t, conn, 4403)
	require.Len(t, mock.received(), 1)
}

// These clients never read, so they never answer a close frame: they must not
// hold their place, or the shutdown, for the library's 5 to 10 seconds.
func TestChatStreamDoesNotWaitForSilentClients(t *testing.T) {
	const patience = 2500 * time.Millisecond
	oversize := `{"type":"resume","turn_id":"` + streamTurn + `","after":0` + strings.Repeat(" ", 4096) + `}`
	for name, run := range map[string]func(*testing.T, *mockChat, *streamGateway){
		"no sign-in": func(t *testing.T, _ *mockChat, gateway *streamGateway) {
			_, _, err := gateway.dial(t, streamThread, "", nil)
			require.NoError(t, err)
			time.Sleep(200 * time.Millisecond)
		},
		"oversize auth": func(t *testing.T, _ *mockChat, gateway *streamGateway) {
			gateway.browser(t, streamThread, strings.Repeat("a", 5000))
			time.Sleep(200 * time.Millisecond)
		},
		"oversize resume": func(t *testing.T, mock *mockChat, gateway *streamGateway) {
			conn := gateway.browser(t, streamThread, "session-a")
			send(t, conn, resumeFrame)
			require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
			send(t, conn, oversize)
		},
		"blocked write at shutdown": func(t *testing.T, mock *mockChat, gateway *streamGateway) {
			mock.turn = func(conn *websocket.Conn) {
				_, frame, _ := conn.Read(context.Background())
				mock.record(frame)
				big := []byte(strings.Repeat("a", 2<<20))
				for conn.Write(context.Background(), websocket.MessageText, big) == nil {
				}
			}
			send(t, gateway.browser(t, streamThread, "session-a"), resumeFrame)
			require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
			time.Sleep(500 * time.Millisecond) // the socket buffers are full by now
			go gateway.streams.Shutdown(context.Background())
		},
		"dead client": func(t *testing.T, _ *mockChat, gateway *streamGateway) {
			_, _, err := gateway.dial(t, streamThread, "session-a", nil)
			require.NoError(t, err)
			time.Sleep(400 * time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mock := newMockChat(t)
			gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) {
				c.AuthTimeout = 100 * time.Millisecond
				if name == "dead client" {
					c.PingInterval, c.PingTimeout = 30*time.Millisecond, 200*time.Millisecond
				}
			})
			run(t, mock, gateway)
			require.Eventually(t, func() bool { return gateway.streams.Open() == 0 }, patience, 10*time.Millisecond)
		})
	}
}

// A client that reads and answers, as every browser does, is told the code at once.
func TestChatStreamAnswersAnOversizeFrameAtOnce(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	conn := gateway.browser(t, streamThread, "session-a")
	send(t, conn, strings.Repeat("a", 5000))
	started := time.Now()
	requireClosed(t, conn, 4400)
	require.Eventually(t, func() bool { return gateway.streams.Open() == 0 }, 5*time.Second, 5*time.Millisecond)
	require.Less(t, time.Since(started), time.Second)
}

// A hung session store must not hold the pings or the shutdown.
func TestChatStreamShutdownDoesNotWaitForTheSessionStore(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.SessionCheckInterval = 20 * time.Millisecond })
	conn := gateway.browser(t, streamThread, "session-a")
	send(t, conn, resumeFrame)
	require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
	gateway.sessions.mu.Lock() // every session read hangs from here
	defer gateway.sessions.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	stopped := make(chan struct{})
	go func() { gateway.streams.Shutdown(context.Background()); close(stopped) }()
	requireClosed(t, conn, 1012)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("the shutdown waited for the session store")
	}
}

// 1005 and 1006 are never sent. An empty close frame of the chat backend says
// nothing the viewer knows: it must reconnect.
func TestChatStreamTurnsAnEmptyCloseIntoReconnect(t *testing.T) {
	mock := newMockChat(t)
	mock.turn = func(conn *websocket.Conn) {
		_, _, _ = conn.Read(context.Background())
		_ = conn.Close(websocket.StatusNoStatusRcvd, "")
	}
	conn := newStreamGateway(t, mock.URL).browser(t, streamThread, "session-a")
	send(t, conn, resumeFrame)
	requireClosed(t, conn, 1012)
}

func TestChatStreamReadsTheAuthFrameStrictly(t *testing.T) {
	for name, test := range map[string]struct {
		kind  websocket.MessageType
		frame string
		code  int
	}{
		"binary":            {websocket.MessageBinary, `{"type":"auth","token":"session-a"}`, 4400},
		"extra field":       {websocket.MessageText, `{"type":"auth","token":"session-a","user_id":"user-b"}`, 4400},
		"other letter case": {websocket.MessageText, `{"TYPE":"auth","TOKEN":"session-a"}`, 4400},
		"not JSON":          {websocket.MessageText, `session-a`, 4400},
		"token not text":    {websocket.MessageText, `{"type":"auth","token":12}`, 4400},
		"null":              {websocket.MessageText, `null`, 4400},
		"no token":          {websocket.MessageText, `{"type":"auth"}`, 4401},
		"resume first":      {websocket.MessageText, resumeFrame, 4401},
	} {
		t.Run(name, func(t *testing.T) {
			mock := newMockChat(t)
			conn, _, err := newStreamGateway(t, mock.URL).dial(t, streamThread, "", nil)
			require.NoError(t, err)
			require.NoError(t, conn.Write(context.Background(), test.kind, []byte(test.frame)))
			requireClosed(t, conn, test.code)
			require.Zero(t, mock.checked())
			require.Empty(t, mock.dialed())
		})
	}
}

func TestChatStreamASignedInSocketLeavesTheSignInPlacesAtOnce(t *testing.T) {
	mock := newMockChat(t)
	mock.slow = make(chan struct{})
	defer close(mock.slow)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.MaxUnauthenticated = 1 })
	send(t, gateway.browser(t, streamThread, "session-a"), resumeFrame)
	require.Eventually(t, func() bool { return mock.checked() == 1 }, 5*time.Second, 5*time.Millisecond)
	_, _, err := gateway.dial(t, streamThread, "", nil) // while the chat backend is slow
	require.NoError(t, err)
}

// One address cannot take every sign-in place. Behind a trusted proxy the
// address is the one the proxy names; anyone else's X-Real-IP is ignored.
func TestChatStreamLimitsSignInPlacesPerAddress(t *testing.T) {
	_, loopback, err := net.ParseCIDR("127.0.0.0/8")
	require.NoError(t, err)
	for name, trusted := range map[string][]*net.IPNet{"trusted proxy": {loopback}, "no proxy": nil} {
		t.Run(name, func(t *testing.T) {
			mock := newMockChat(t)
			gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) {
				c.MaxUnauthenticated, c.MaxUnauthenticatedPerIP, c.TrustedProxyCIDRs = 3, 2, trusted
			})
			from := func(address string) int {
				_, response, _ := gateway.dial(t, streamThread, "", http.Header{"Origin": {gateway.URL}, "X-Real-Ip": {address}})
				return response.StatusCode
			}
			require.Equal(t, http.StatusSwitchingProtocols, from("192.0.2.1"))
			require.Equal(t, http.StatusSwitchingProtocols, from("192.0.2.1"))
			require.Equal(t, http.StatusServiceUnavailable, from("192.0.2.1"))
			if trusted == nil {
				require.Equal(t, http.StatusServiceUnavailable, from("192.0.2.2"))
				return
			}
			require.Equal(t, http.StatusSwitchingProtocols, from("192.0.2.2"))
			require.Equal(t, http.StatusServiceUnavailable, from("192.0.2.3")) // the server's own limit
		})
	}
}

func TestChatStreamChecksTheWholeOrigin(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	host := strings.TrimPrefix(gateway.URL, "http://")
	for name, test := range map[string]struct {
		origin, proto string
		allowed       bool
	}{
		"http":                     {"http://" + host, "", true},
		"https page behind nginx":  {"https://" + host, "https", true},
		"TLS ends before nginx":    {"https://" + host, "http", true},
		"plain page of a TLS host": {"http://" + host, "https", false},
		"other scheme":             {"ftp://" + host, "", false},
		"user":                     {"http://user@" + host, "", false},
		"path":                     {"http://" + host + "/", "", false},
		"query":                    {"http://" + host + "?x", "", false},
		"fragment":                 {"http://" + host + "#x", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			header := http.Header{"Origin": {test.origin}}
			if test.proto != "" {
				header.Set("X-Forwarded-Proto", test.proto)
			}
			_, response, err := gateway.dial(t, streamThread, "", header)
			if test.allowed {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Equal(t, http.StatusForbidden, response.StatusCode)
		})
	}
}

func TestChatStreamCountsOpenSockets(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	for i := 1; i <= 3; i++ {
		gateway.browser(t, streamThread, "session-a")
		require.Eventually(t, func() bool { return gateway.streams.Open() == i }, 5*time.Second, 5*time.Millisecond, fmt.Sprint(i))
		time.Sleep(50 * time.Millisecond) // signed in by now
		require.Equal(t, i, gateway.streams.Open())
	}
}

// The owner check reads the state of the one turn, never the conversation.
func TestChatStreamChecksTheOwnerOnTheFirstResume(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	conn := gateway.browser(t, streamThread, "session-a")
	time.Sleep(50 * time.Millisecond)
	require.Zero(t, mock.checked())
	require.Empty(t, mock.dialed())
	send(t, conn, resumeFrame)
	send(t, conn, resumeFrame)
	require.Eventually(t, func() bool { return len(mock.received()) == 2 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, 1, mock.checked())
	require.Len(t, mock.dialed(), 1)
}
