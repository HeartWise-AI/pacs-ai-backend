package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	dockerSDK "api-pacs/infrastructures/providers/sdk/docker"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	"api-pacs/interfaces/http/rest/middlewares/requestbody"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	inferenceRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	inferenceService "api-pacs/module/inference/infrastructure/service"
	inferenceRest "api-pacs/module/inference/interfaces/http/rest"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

func TestAddInferenceModelRejectsIPContainerNamesBeforeDocker(t *testing.T) {
	names := []string{
		"203.0.113.10",
		"198.51.100.10",
		"192.0.2.10",
		"10.255.255.1",
		"192.168.0.10",
		"127.0.0.1",
		"0.0.0.0",
		"255.255.255.255",
		"8.8.8.8",
	}
	callers := []struct {
		name   string
		role   string
		custom *accessEntity.CustomRole
	}{
		{name: "admin", role: iamEntity.AdminRole},
		{name: "user granted models.manage", role: iamEntity.UserRole, custom: &accessEntity.CustomRole{
			ID: "role-1", Name: "model admin", Permissions: []string{accessEntity.PermModelsManage}, AllModels: true,
		}},
	}

	for _, caller := range callers {
		t.Run(caller.name, func(t *testing.T) {
			for _, name := range names {
				t.Run(name, func(t *testing.T) {
					engine := newIPNameEngine(t)
					repository := &ipNameRepository{}
					handler := newIPNameHandler(t, caller.role, caller.custom, engine.sdk, repository)
					payload, err := json.Marshal(map[string]any{
						"name":        name,
						"dockerImage": "heartwisehub/model:2.0.0",
						"outputMode":  "JSON",
					})
					require.NoError(t, err)
					request := authenticatedWorklistRequest(http.MethodPost, "/v1/inference/model/add")
					request.Body = io.NopCloser(bytes.NewReader(payload))
					request.ContentLength = int64(len(payload))
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)

					engine.mu.Lock()
					pulls := append([]string(nil), engine.pulls...)
					creates := append([]ipNameCreate(nil), engine.creates...)
					starts := append([]string(nil), engine.starts...)
					engine.mu.Unlock()
					if response.Code < 400 || response.Code >= 500 || len(pulls) != 0 || len(creates) != 0 || len(starts) != 0 || len(repository.inserted) != 0 {
						t.Fatalf("name %q was acted on by %s (status %d body %s) pulls=%q creates=%s starts=%v inserted=%d",
							name, caller.name, response.Code, response.Body.String(), pulls, formatIPNameCreates(creates), starts, len(repository.inserted))
					}
				})
			}
		})
	}
}

type ipNameCreate struct {
	name  string
	image string
}

func formatIPNameCreates(creates []ipNameCreate) string {
	parts := make([]string, 0, len(creates))
	for _, create := range creates {
		parts = append(parts, create.name+" image="+create.image)
	}
	return "[" + strings.Join(parts, "; ") + "]"
}

type ipNameRepository struct {
	inferenceRepository.InferenceCommandRepositoryInterface
	inserted []repositoryTypes.AddInferenceModel
}

func (repository *ipNameRepository) InsertInferenceModel(_ context.Context, data repositoryTypes.AddInferenceModel) error {
	repository.inserted = append(repository.inserted, data)
	return nil
}

func (repository *ipNameRepository) ReserveInferenceModelRegistration(context.Context, repositoryTypes.ReserveInferenceModelRegistration) error {
	return nil
}

func (repository *ipNameRepository) ReleaseInferenceModelRegistration(context.Context, repositoryTypes.ReleaseInferenceModelRegistration) error {
	return nil
}

type ipNameEngine struct {
	sdk     *dockerSDK.DockerSDK
	mu      sync.Mutex
	pulls   []string
	creates []ipNameCreate
	starts  []string
}

func newIPNameEngine(t *testing.T) *ipNameEngine {
	t.Helper()
	engine := &ipNameEngine{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = io.WriteString(w, `{"ID":"engine","Runtimes":{}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			engine.mu.Lock()
			engine.pulls = append(engine.pulls, r.URL.Query().Get("fromImage")+":"+r.URL.Query().Get("tag"))
			engine.mu.Unlock()
			_, _ = io.WriteString(w, "{\"status\":\"Pull complete\"}\n")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var request struct {
				container.Config
				HostConfig       *container.HostConfig     `json:"HostConfig"`
				NetworkingConfig *network.NetworkingConfig `json:"NetworkingConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			engine.mu.Lock()
			engine.creates = append(engine.creates, ipNameCreate{name: r.URL.Query().Get("name"), image: request.Image})
			engine.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "container-created", "Warnings": []string{}})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/start"):
			id := strings.TrimSuffix(r.URL.Path, "/start")
			id = id[strings.LastIndex(id, "/")+1:]
			engine.mu.Lock()
			engine.starts = append(engine.starts, id)
			engine.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	sdkClient, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.47"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sdkClient.Close() })
	engine.sdk = &dockerSDK.DockerSDK{Client: sdkClient, Network: "pacs-net"}
	return engine
}

func newIPNameHandler(t *testing.T, role string, custom *accessEntity.CustomRole, docker dockerTypes.DockerSDKInterface, repository inferenceRepository.InferenceCommandRepositoryInterface) http.Handler {
	t.Helper()
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &worklistAuthCommandService{},
		IAMQueryServiceInterface:   &worklistAuthQueryService{role: role},
		UserQueryServiceInterface: &worklistPolicyQueryService{
			status: userServiceTypes.PolicyStatus{EnforcementActive: true},
		},
		AccessResolver: &stubAccessResolver{custom: custom},
	}
	controller := &inferenceRest.InferenceCommandController{}
	controller.InferenceCommandServiceInterface = &inferenceService.InferenceCommandService{
		DockerSDKInterface:                  docker,
		InferenceCommandRepositoryInterface: repository,
	}
	router := chi.NewRouter()
	router.Route("/v1", func(r chi.Router) {
		r.Use(requestbody.Limit(requestbody.DefaultAPIMaxBytes))
		r.Route("/inference", func(r chi.Router) {
			r.Group(func(r chi.Router) {
				r.Use(middleware.ModelAdminAuthGuard)
				r.Use(middleware.PolicyAcceptanceGuard)
				r.Route("/model", func(r chi.Router) {
					r.Group(func(r chi.Router) {
						r.Use(middleware.BindSessionPrincipal)
						r.With(middleware.RequirePermission(accessEntity.PermModelsRegister)).Post("/add", controller.AddInferenceModel)
					})
				})
			})
		})
	})
	return router
}
