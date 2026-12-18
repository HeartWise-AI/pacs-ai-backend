/*
|--------------------------------------------------------------------------
| Service Container
|--------------------------------------------------------------------------
|
| This file performs the compiled dependency injection for your middlewares,
| controllers, services, providers, repositories, etc..
|
*/
package interfaces

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"api-pacs/infrastructures/database/elasticsearch"
	elasticsearchTypes "api-pacs/infrastructures/database/elasticsearch/types"
	"api-pacs/infrastructures/database/postgresql"
	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/infrastructures/database/redis"
	cloudflare "api-pacs/infrastructures/providers/api/cloudflare"
	"api-pacs/infrastructures/providers/api/dockerinference"
	"api-pacs/infrastructures/providers/api/docusign"
	docusignTypes "api-pacs/infrastructures/providers/api/docusign/types"
	"api-pacs/infrastructures/providers/api/identitytoolkit"
	"api-pacs/infrastructures/providers/api/kibana"
	"api-pacs/infrastructures/providers/api/mailchimp"
	mailchimpTypes "api-pacs/infrastructures/providers/api/mailchimp/types"
	"api-pacs/infrastructures/providers/api/orthanc"
	"api-pacs/infrastructures/providers/sdk/docker"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	"api-pacs/infrastructures/providers/sdk/mailgun"
	mailgunTypes "api-pacs/infrastructures/providers/sdk/mailgun/types"
	"api-pacs/interfaces/http/rest/clientip"
	"api-pacs/interfaces/http/rest/medlogintake"
	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	dockerInferenceProxy "api-pacs/interfaces/http/rest/proxies/dockerinference"
	orthancProxy "api-pacs/interfaces/http/rest/proxies/orthanc"
	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"

	"github.com/jmoiron/sqlx"
	accessRepository "api-pacs/module/access/infrastructure/repository"
	accessService "api-pacs/module/access/infrastructure/service"
	accessREST "api-pacs/module/access/interfaces/http/rest"
	elasticsearchRepository "api-pacs/module/elasticsearch/infrastructure/repository"
	elasticsearchService "api-pacs/module/elasticsearch/infrastructure/service"
	elasticsearchREST "api-pacs/module/elasticsearch/interfaces/http/rest"
	iamRepository "api-pacs/module/iam/infrastructure/repository"
	iamService "api-pacs/module/iam/infrastructure/service"
	iamREST "api-pacs/module/iam/interfaces/http/rest"
	inferenceEntity "api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/modelmanager"
	"api-pacs/module/inference/infrastructure/modelupgrade"
	inferenceRepository "api-pacs/module/inference/infrastructure/repository"
	inferenceService "api-pacs/module/inference/infrastructure/service"
	inferenceREST "api-pacs/module/inference/interfaces/http/rest"
	leadService "api-pacs/module/lead/infrastructure/service"
	leadREST "api-pacs/module/lead/interfaces/http/rest"
	"api-pacs/module/orchestrator/domain/entity"
	orchestratorService "api-pacs/module/orchestrator/infrastructure/service"
	orchestratorREST "api-pacs/module/orchestrator/interfaces/http/rest"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
	orthancREST "api-pacs/module/orthanc/interfaces/http/rest"
	tenantRepository "api-pacs/module/tenant/infrastructure/repository"
	tenantService "api-pacs/module/tenant/infrastructure/service"
	tenantREST "api-pacs/module/tenant/interfaces/http/rest"
	userRepository "api-pacs/module/user/infrastructure/repository"
	userService "api-pacs/module/user/infrastructure/service"
	userREST "api-pacs/module/user/interfaces/http/rest"
)

// ServiceContainerInterface contains the dependency injected instances
type ServiceContainerInterface interface {
	// REST Middlewares
	RegisterIAMRESTMiddleware() iamMiddleware.IAMMiddleware
	// REST Proxies
	RegisterDockerInferenceProxy() dockerInferenceProxy.DockerInferenceProxy
	RegisterOrthancProxy() orthancProxy.OrthancProxy
	// REST Controllers
	RegisterElasticsearchRESTCommandController() elasticsearchREST.ElasticsearchCommandController
	RegisterElasticsearchRESTQueryController() elasticsearchREST.ElasticsearchQueryController
	RegisterIAMRESTCommandController() iamREST.IAMCommandController
	RegisterIAMHandoffController() iamREST.HandoffController
	RegisterInferenceRESTCommandController() inferenceREST.InferenceCommandController
	RegisterInferenceRESTQueryController() inferenceREST.InferenceQueryController
	RegisterInferenceRESTPredictionsController() inferenceREST.InferencePredictionsController
	RegisterDeploymentAuditController() *inferenceREST.DeploymentAuditController
	RegisterPredictionActivationController() *inferenceREST.PredictionActivationController
	RegisterLeadRESTCommandController() leadREST.LeadCommandController
	RegisterOrchestratorRESTController() orchestratorREST.OrchestratorController
	RegisterOrthancRESTCommandController() orthancREST.OrthancCommandController
	RegisterOrthancRESTQueryController() orthancREST.OrthancQueryController
	RegisterOrthancUploadController() orthancREST.OrthancUploadController
	RegisterTenantRESTCommandController() tenantREST.TenantCommandController
	RegisterTenantRESTQueryController() tenantREST.TenantQueryController
	RegisterUserRESTCommandController() userREST.UserCommandController
	RegisterUserRESTQueryController() userREST.UserQueryController
	RegisterAccessRESTController() accessREST.AccessController
}

type kernel struct{}

var (
	m                          sync.Mutex
	k                          *kernel
	containerOnce              sync.Once
	elasticsearchDBHandler     *elasticsearch.ElasticsearchDBHandler
	redisIAMDBHandler          *redis.RedisDBHandler
	postgresqlDBHanddler       *postgresql.PostgreSQLDBHandler
	firebaseAdminSDK           *firebaseadmin.FirebaseAdminSDK
	orthancAPI                 *orthanc.OrthancAPI
	kibanaAPI                  *kibana.KibanaAPI
	mailchimpAPI               *mailchimp.MailchimpAPI
	cloudflareAPI              *cloudflare.CloudflareAPI
	identityToolkitAPI         *identitytoolkit.IdentityToolkitAPI
	mailgunSDK                 *mailgun.MailgunSDK
	dockerSDK                  *docker.DockerSDK
	dockerInferenceAPI         *dockerinference.DockerInferenceAPI
	autoGPUPlacementOnce       sync.Once
	modelWakeOnce              sync.Once
	modelWake                  *inferenceService.ModelWakeService
	deploymentRegistryOnce     sync.Once
	modelManager               *modelmanager.Manager
	modelUpgradeCoordinator    *modelupgrade.UpgradeCoordinator
	modelDeploymentOperations  *modelupgrade.OperationManager
	docusignAPI                *docusign.DocusignAPI
	worklistNotificationBroker *inferenceService.RedisWorklistNotificationBroker
	modelDeploymentEventBroker *inferenceService.RedisModelDeploymentOperationBroker
	inferenceQuotaManager      *inferenceService.RedisInferenceQuotaManager
	accessServiceOnce          sync.Once
	accessServiceInstance      *accessService.AccessService
)

// accessServiceContainer returns the process-wide access service, so the
// middleware and the role endpoints share one cache (role changes invalidate
// it immediately).
func (k *kernel) accessServiceContainer() *accessService.AccessService {
	accessServiceOnce.Do(func() {
		accessServiceInstance = &accessService.AccessService{
			Repository: &accessRepository.RoleRepositoryCircuitBreaker{
				RoleRepositoryInterface: &accessRepository.RoleRepository{FirebaseAdminSDK: firebaseAdminSDK},
			},
			Settings: &accessRepository.TenantAccessSettingsCircuitBreaker{
				TenantAccessSettingsRepositoryInterface: &accessRepository.RoleRepository{FirebaseAdminSDK: firebaseAdminSDK},
			},
			TTL: accessService.DefaultAccessCacheTTL,
		}
	})
	return accessServiceInstance
}

// RegisterAccessRESTController wires /user/me/access and the role endpoints.
func (k *kernel) RegisterAccessRESTController() accessREST.AccessController {
	service := k.accessServiceContainer()
	return accessREST.AccessController{Roles: service, Settings: service}
}

// ================================= REST ===================================
// Middlewares
// RegisterIAMRESTMiddleware performs dependency injection to the RegisterIAMRESTMiddleware
func (k *kernel) RegisterIAMRESTMiddleware() iamMiddleware.IAMMiddleware {
	middleware := iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: k.iamCommandServiceContainer(),
		IAMQueryServiceInterface:   k.iamQueryServiceContainer(),
		UserQueryServiceInterface:  k.userQueryServiceContainer(),
		AccessResolver:             k.accessServiceContainer(),
	}

	return middleware
}

// RegisterLeadRESTCommandController performs dependency injection to the RegisterLeadRESTCommandController
func (k *kernel) RegisterLeadRESTCommandController() leadREST.LeadCommandController {
	service := k.leadCommandServiceContainer()
	trustedProxyCIDRs, err := clientip.ParseTrustedProxyCIDRs(os.Getenv("REGISTRATION_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Printf("[security] event=lead_trusted_proxy_config_invalid err=%v", err)
	}

	controller := leadREST.LeadCommandController{
		LeadCommandServiceInterface: service,
		TrustedProxyCIDRs:           trustedProxyCIDRs,
	}

	return controller
}

// Proxies
// RegisterDockerInferenceProxy performs dependency injection to the RegisterDockerInferenceProxy
func (k *kernel) RegisterDockerInferenceProxy() dockerInferenceProxy.DockerInferenceProxy {
	return dockerInferenceProxy.DockerInferenceProxy{Viewers: k.inferenceCommandServiceContainer()}
}

// RegisterOrthancProxy performs dependency injection to the RegisterOrthancProxy
func (k *kernel) RegisterOrthancProxy() orthancProxy.OrthancProxy {
	return orthancProxy.OrthancProxy{
		TenantStudies: orthancVisibleStudyRepository(),
		Uploads:       orthancStudyUploadRepository(),
		UploaderNames: k.userQueryServiceContainer(),
		Audit:         orthancUploadAudit(),
	}
}

func orthancTenantStudyRepository() *orthancRepository.OrthancTenantStudyRepository {
	return &orthancRepository.OrthancTenantStudyRepository{
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
		DefaultTenantID:               orthancRepository.DefaultTenantID(),
	}
}

func orthancStudyUploadRepository() *orthancRepository.OrthancStudyUploadRepository {
	return &orthancRepository.OrthancStudyUploadRepository{
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
	}
}

// orthancVisibleStudyRepository answers which studies a signed-in user may
// read: the tenant's studies plus the user's own uploads.
func orthancVisibleStudyRepository() *orthancRepository.UploadAwareTenantStudies {
	return &orthancRepository.UploadAwareTenantStudies{
		Owners:  orthancTenantStudyRepository(),
		Uploads: orthancStudyUploadRepository(),
		Intact:  orthancUploadIntegrity.Intact,
	}
}

// orthancUploadIntegrity is shared so its short cache serves every reader.
var orthancUploadIntegrity = &orthancService.UploadIntegrity{
	OrthancBaseURL: func() string { return os.Getenv("ORTHANC_BASE_URL") },
}

func orthancUploadAudit() *orthancService.ElasticsearchUploadAudit {
	audit := &orthancService.ElasticsearchUploadAudit{}
	if elasticsearchDBHandler != nil {
		audit.Indexer = elasticsearchDBHandler
	}
	return audit
}

// RegisterOrthancUploadController performs dependency injection to the uploaded studies controller
func (k *kernel) RegisterOrthancUploadController() orthancREST.OrthancUploadController {
	return orthancREST.OrthancUploadController{
		Uploads: orthancStudyUploadRepository(),
		Modality: &orthancService.UploadModality{
			Uploads:        orthancStudyUploadRepository(),
			Owners:         orthancTenantStudyRepository(),
			OrthancBaseURL: os.Getenv("ORTHANC_BASE_URL"),
			Audit:          orthancUploadAudit(),
		},
	}
}

// OrthancUploadRetention deletes expired uploads from the shared Orthanc.
func OrthancUploadRetention() *orthancService.UploadRetention {
	m.Lock()
	defer m.Unlock()

	return &orthancService.UploadRetention{
		Uploads:        orthancStudyUploadRepository(),
		Owners:         orthancTenantStudyRepository(),
		OrthancBaseURL: os.Getenv("ORTHANC_BASE_URL"),
		Audit:          orthancUploadAudit(),
	}
}

// Controllers

// RegisterElasticsearchRESTCommandController performs dependency injection to the RegisterElasticsearchRESTCommandController
func (k *kernel) RegisterElasticsearchRESTCommandController() elasticsearchREST.ElasticsearchCommandController {
	service := k.elasticsearchCommandServiceContainer()

	controller := elasticsearchREST.ElasticsearchCommandController{
		ElasticsearchCommandServiceInterface: service,
	}

	return controller
}

// RegisterElasticsearchRESTQueryController performs dependency injection to the RegisterElasticsearchRESTQueryController
func (k *kernel) RegisterElasticsearchRESTQueryController() elasticsearchREST.ElasticsearchQueryController {
	service := k.elasticsearchQueryServiceContainer()

	controller := elasticsearchREST.ElasticsearchQueryController{
		ElasticsearchQueryServiceInterface: service,
	}
	if elasticsearchDBHandler != nil {
		controller.MedLog = elasticsearchDBHandler
	}

	return controller
}

// RegisterIAMRESTCommandController performs dependency injection to the RegisterIAMRESTCommandController
func (k *kernel) RegisterIAMRESTCommandController() iamREST.IAMCommandController {
	service := k.iamCommandServiceContainer()
	trustedProxyCIDRs, err := clientip.ParseTrustedProxyCIDRs(os.Getenv("LOGIN_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Printf("[security] event=login_trusted_proxy_config_invalid err=%v", err)
	}

	controller := iamREST.IAMCommandController{
		IAMCommandServiceInterface: service,
		TrustedProxyCIDRs:          trustedProxyCIDRs,
	}

	return controller
}

// RegisterIAMHandoffController wires the sign-in handoff from CardioAgent
// (CA-268). Minting stays disabled until PACS_AI_HANDOFF_TOKEN and
// PACS_AI_PUBLIC_URL are set.
func (k *kernel) RegisterIAMHandoffController() iamREST.HandoffController {
	trustedProxyCIDRs, err := clientip.ParseTrustedProxyCIDRs(os.Getenv("LOGIN_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Printf("[security] event=login_trusted_proxy_config_invalid err=%v", err)
	}
	service := &iamService.HandoffService{
		Codes:     redisIAMDBHandler,
		Users:     k.userQueryServiceContainer(),
		Sessions:  k.iamCommandServiceContainer(),
		PublicURL: os.Getenv("PACS_AI_PUBLIC_URL"),
	}
	if postgresqlDBHanddler != nil && postgresqlDBHanddler.Conn != nil {
		service.Links = &iamRepository.AccountLinkRepository{DB: postgresqlDBHanddler.Conn}
	}
	allowedRemoteCIDRs, err := clientip.ParseTrustedProxyCIDRs(os.Getenv("PACS_AI_HANDOFF_ALLOWED_CIDRS"))
	if err != nil {
		log.Printf("[security] event=handoff_allowed_cidrs_invalid err=%v", err)
		allowedRemoteCIDRs = nil
	}
	return iamREST.HandoffController{
		Service:            service,
		ServiceToken:       os.Getenv("PACS_AI_HANDOFF_TOKEN"),
		TrustedProxyCIDRs:  trustedProxyCIDRs,
		AllowedRemoteCIDRs: allowedRemoteCIDRs,
	}
}

// RegisterInferenceRESTCommandController performs dependency injection to the RegisterInferenceRESTCommandController
func (k *kernel) RegisterInferenceRESTCommandController() inferenceREST.InferenceCommandController {
	service := k.inferenceCommandServiceContainer()
	deploymentRegistryOnce.Do(func() {
		go service.RunDeploymentNotifications(context.Background(), os.Getenv("STUDY_SERVICE_BASE_URL"), os.Getenv("STUDY_SERVICE_INGEST_TOKEN"))
	})

	gpuAdministration := &inferenceService.GPUAdministrationService{Manager: modelManager, Models: service.InferenceQueryRepositoryInterface, Docker: dockerSDK, API: dockerInferenceAPI, Deployer: service}
	if service.InferenceModelVersionRepositoryInterface != nil {
		gpuAdministration.Versions = service.InferenceModelVersionRepositoryInterface
	}
	if modelDeploymentOperations != nil {
		gpuAdministration.Operations = modelDeploymentOperations
	}
	// Returns at once unless MODEL_GPU_PLACEMENT=auto.
	autoGPUPlacementOnce.Do(func() { go gpuAdministration.RunAutoPlacement(context.Background()) })
	modelWakeOnce.Do(func() {
		modelWake = inferenceService.NewModelWakeServiceFromEnv()
		modelWake.Models = service.InferenceQueryRepositoryInterface
		modelWake.Docker = dockerSDK
		modelWake.GPUs = gpuAdministration
		modelWake.RefuseLifecycle = service.RefuseLifecycleDuringDeployment
		log.Printf("[model-wake] enabled: %s", modelWake)
		go modelWake.RunIdleSleep(context.Background())
	})
	controller := inferenceREST.InferenceCommandController{
		ModelArtifacts:                   k.inferenceQueryServiceContainer(),
		UpstreamInputs:                   k.inferenceQueryServiceContainer(),
		ViewerUploads:                    orthancStudyUploadRepository(),
		ModelWake:                        modelWake,
		SleepingModels:                   k.inferenceQueryServiceContainer(),
		GPUAdministration:                gpuAdministration,
		InferenceCommandServiceInterface: service,
		ModelDeploymentOperationSubscriberInterface: modelDeploymentEventBroker,
		ModelDeploymentEventHeartbeatInterval:       20 * time.Second,
	}

	return controller
}

// RegisterInferenceRESTQueryController performs dependency injection to the RegisterInferenceRESTQueryController
func (k *kernel) RegisterInferenceRESTQueryController() inferenceREST.InferenceQueryController {
	service := k.inferenceQueryServiceContainer()

	controller := inferenceREST.InferenceQueryController{
		InferenceQueryServiceInterface:          service,
		WorklistNotificationSubscriberInterface: worklistNotificationBroker,
		WorklistEventHeartbeatInterval:          20 * time.Second,
		UserMetadataReader:                      k.userQueryServiceContainer(),
		// Keyframes, thumbnails and loops saved by study-service (CA-267 M4).
		StudyMedia: &inferenceService.StudyServiceDispatcher{
			StudyServiceBaseURL:       os.Getenv("STUDY_SERVICE_BASE_URL"),
			StudyServiceOperatorToken: os.Getenv("STUDY_SERVICE_OPERATOR_TOKEN"),
			StudyServiceClient:        &http.Client{Timeout: 30 * time.Second},
		},
	}

	return controller
}

// RegisterInferenceRESTPredictionsController wires the AI Predictions page.
func (k *kernel) RegisterInferenceRESTPredictionsController() inferenceREST.InferencePredictionsController {
	return inferenceREST.InferencePredictionsController{
		InferencePredictionsServiceInterface: &inferenceService.InferencePredictionsService{
			Repository: &inferenceRepository.InferencePredictionsRepository{
				PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
			},
			Users:        k.userQueryServiceContainer(),
			StalledAfter: inferenceService.ConfiguredPredictionsStalledAfter(),
		},
	}
}

// RegisterOrchestratorRESTController performs dependency injection to the RegisterOrchestratorRESTController
func (k *kernel) RegisterOrchestratorRESTController() orchestratorREST.OrchestratorController {
	service := k.orchestratorServiceContainer()

	users := k.userQueryServiceContainer()
	controller := orchestratorREST.OrchestratorController{
		OrchestratorServiceInterface: service,
		// Voter names in the Chat Feedback admin tab, from the Members page source.
		ChatFeedbackUsers: &orchestratorREST.CachedChatFeedbackUsers{
			List: func(ctx context.Context, tenantID string) (map[string]orchestratorREST.ChatFeedbackUser, error) {
				list, err := users.GetTenantUsers(ctx, tenantID)
				if err != nil {
					return nil, err
				}
				out := make(map[string]orchestratorREST.ChatFeedbackUser, len(list))
				for _, user := range list {
					out[user.ID] = orchestratorREST.ChatFeedbackUser{Name: user.Name, Email: user.Email}
				}
				return out, nil
			},
		},
	}

	return controller
}

// RegisterOrthancRESTCommandController performs dependency injection to the RegisterOrthancRESTCommandController
func (k *kernel) RegisterOrthancRESTCommandController() orthancREST.OrthancCommandController {
	service := k.orthancCommandServiceContainer()

	controller := orthancREST.OrthancCommandController{
		OrthancCommandServiceInterface: service,
	}

	return controller
}

// RegisterOrthancRESTQueryController performs dependency injection to the RegisterOrthancRESTQueryController
func (k *kernel) RegisterOrthancRESTQueryController() orthancREST.OrthancQueryController {
	service := k.orthancQueryServiceContainer()

	controller := orthancREST.OrthancQueryController{
		OrthancQueryServiceInterface: service,
	}

	return controller
}

// RegisterTenantRESTCommandController performs dependency injection to the RegisterTenantRESTCommandController
func (k *kernel) RegisterTenantRESTCommandController() tenantREST.TenantCommandController {
	service := k.tenantCommandServiceContainer()

	controller := tenantREST.TenantCommandController{
		TenantCommandServiceInterface: service,
	}

	return controller
}

// RegisterTenantRESTQueryController performs dependency injection to the RegisterTenantRESTQueryController
func (k *kernel) RegisterTenantRESTQueryController() tenantREST.TenantQueryController {
	service := k.tenantQueryServiceContainer()

	controller := tenantREST.TenantQueryController{
		TenantQueryServiceInterface: service,
	}

	return controller
}

// RegisterUserRESTCommandController performs dependency injection to the RegisterUserRESTCommandController
func (k *kernel) RegisterUserRESTCommandController() userREST.UserCommandController {
	service := k.userCommandServiceContainer()
	trustedProxyCIDRs, err := userREST.ParseTrustedProxyCIDRs(os.Getenv("REGISTRATION_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Printf("[security] event=registration_trusted_proxy_config_invalid err=%v", err)
	}

	controller := userREST.UserCommandController{
		UserCommandServiceInterface: service,
		TrustedProxyCIDRs:           trustedProxyCIDRs,
	}

	return controller
}

// RegisterUserRESTQueryController performs dependency injection to the RegisterUserRESTQueryController
func (k *kernel) RegisterUserRESTQueryController() userREST.UserQueryController {
	service := k.userQueryServiceContainer()

	controller := userREST.UserQueryController{
		UserQueryServiceInterface: service,
	}

	return controller
}

// ==========================================================================

func InferenceCommandServiceDI() *inferenceService.InferenceCommandService {
	commandRepository := &inferenceRepository.InferenceCommandRepository{
		FirebaseAdminSDK:              firebaseAdminSDK,
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
	}

	queryRepository := &inferenceRepository.InferenceQueryRepository{
		FirebaseAdminSDK:              firebaseAdminSDK,
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
	}

	processingRunRepository := &inferenceRepository.InferenceProcessingRunRepository{
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
	}
	var managedPredictor inferenceService.ManagedPredictor
	if modelManager != nil {
		managedPredictor = modelManager
	}

	service := &inferenceService.InferenceCommandService{
		ModelDeploymentOperations: modelDeploymentOperations,
		InferenceCommandRepositoryInterface: &inferenceRepository.InferenceCommandRepositoryCircuitBreaker{
			InferenceCommandRepositoryInterface: commandRepository,
		},
		InferenceQueryRepositoryInterface: &inferenceRepository.InferenceQueryRepositoryCircuitBreaker{
			InferenceQueryRepositoryInterface: queryRepository,
		},
		InferenceModelVersionRepositoryInterface: &inferenceRepository.InferenceModelVersionRepository{
			FirebaseAdminSDK: firebaseAdminSDK,
		},
		InferenceProcessingRunRepositoryInterface: &inferenceRepository.InferenceProcessingRunRepositoryCircuitBreaker{
			InferenceProcessingRunRepositoryInterface: processingRunRepository,
		},
		TenantQueryServiceInterface:             k.tenantQueryServiceContainer(),
		UserQueryServiceInterface:               k.userQueryServiceContainer(),
		OrthancCommandServiceInterface:          k.orthancCommandServiceContainer(),
		OrthancQueryServiceInterface:            k.orthancQueryServiceContainer(),
		ElasticsearchCommandServiceInterface:    k.elasticsearchCommandServiceContainer(),
		DockerSDKInterface:                      dockerSDK,
		OrthancAPIInterface:                     orthancAPI,
		DockerInferenceAPIInterface:             dockerInferenceAPI,
		InferenceQuotaManagerInterface:          inferenceQuotaManager,
		StudyServiceDispatchSemaphore:           make(chan struct{}, configuredStudyServiceDispatchConcurrency()),
		WorklistNotificationPublisherInterface:  worklistNotificationBroker,
		ProcessingReconciliationMetricsRecorder: &inferenceService.LoggingProcessingReconciliationMetricsRecorder{},
		AutoRunExpireAfter:                      inferenceService.ConfiguredAutoRunExpireAfter(),
		WorklistNotificationAudienceRepository:  processingRunRepository,
		TenantStudies:                           orthancVisibleStudyRepository(),
		WebAppViewerGrants:                      &inferenceService.RedisWebAppViewerGrants{RedisDBHandlerInterface: redisIAMDBHandler},
		RequireProcessingRunID:                  configuredProcessingRunIDRequirement(),
		AllowedImageNamespace:                   modelRegistrationImageNamespaces(),
		PredictDownloadLimits:                   inferenceService.ConfiguredPredictDownloadLimits(),
		ModelManager:                            managedPredictor,
		MedLog:                                  medLogRecorder(),
		ActivationLineage:                       commandRepository,
		ProcessingDispatcherInterface: &inferenceService.StudyServiceDispatcher{
			StudyServiceBaseURL:       os.Getenv("STUDY_SERVICE_BASE_URL"),
			StudyServiceIngestToken:   os.Getenv("STUDY_SERVICE_INGEST_TOKEN"),
			StudyServiceOperatorToken: os.Getenv("STUDY_SERVICE_OPERATOR_TOKEN"),
			StudyServiceClient:        &http.Client{Timeout: 5 * time.Second},
			OrthancAPIInterface:       orthancAPI,
		},
	}
	service.ProcessingDispatcherInterface.(*inferenceService.StudyServiceDispatcher).DeploymentResolver = service

	return service
}

// medLogRecorder logs direct /predict executions in the AI usage log.
func medLogRecorder() inferenceService.MedLogRecorder {
	if postgresqlDBHanddler == nil || postgresqlDBHanddler.Conn == nil {
		return nil
	}
	return &medlog.Recorder{DB: postgresqlDBHanddler.Conn}
}

// medLogRuns resolves the execution of a study-service job for run labels.
func medLogRuns() inferenceService.StudyServiceJobExecutionResolver {
	if postgresqlDBHanddler == nil || postgresqlDBHanddler.Conn == nil {
		return nil
	}
	return &medlog.Recorder{DB: postgresqlDBHanddler.Conn}
}

// MedLogIntakeHandler serves POST /v1/internal/medlog/events for other
// services' AI usage events.
func MedLogIntakeHandler() *medlogintake.Handler {
	m.Lock()
	defer m.Unlock()

	handler := &medlogintake.Handler{Tokens: medlogintake.FromEnv()}
	if postgresqlDBHanddler != nil && postgresqlDBHanddler.Conn != nil {
		handler.Intake = &medlog.Intake{DB: postgresqlDBHanddler.Conn}
	}
	return handler
}

// MedLogWorker chains the AI usage log outbox and ships it to Elasticsearch.
func MedLogWorker() *medlog.Worker {
	m.Lock()
	defer m.Unlock()

	worker := &medlog.Worker{DB: postgresqlDBHanddler.Conn, Indexer: elasticsearchDBHandler}
	if dir := strings.TrimSpace(os.Getenv("MEDLOG_ARCHIVE_DIR")); dir != "" {
		worker.Archive = &medlog.Archive{Dir: dir}
	}
	return worker
}

// deploymentAuditRecorder persists append-only deployment history locally.
// Without Postgres it still returns a recorder that refuses mutations so
// deployments cannot run unaudited (#822). Writer selection is explicit via
// DEPLOYMENT_AUDIT_WRITER (default a5); there is no silent fallback.
// A7.4 fences A5 once cutover quiesces/activates and refuses MedLog writes
// until the site gate is active.
func deploymentAuditRecorder() modelupgrade.DeploymentAuditRecorder {
	selection, err := medlog.ParseDeploymentWriterSelection(os.Getenv(medlog.WriterEnv))
	if err != nil {
		log.Printf("[SERVER] deployment audit writer misconfigured reason_code=%s", medlog.ErrCodeWriterMisconfigured)
		return unavailableAuditRecorder{}
	}
	if postgresqlDBHanddler == nil || postgresqlDBHanddler.Conn == nil {
		return unavailableAuditRecorder{}
	}
	gate := deploymentCutoverService()
	switch selection {
	case medlog.WriterMedLog:
		log.Printf("[SERVER] deployment audit writer=medlog (A7.4 gated cutover)")
		inner := &medlog.DeploymentWriter{
			Store:  &medlog.PostgresDeploymentStore{DB: postgresqlDBHanddler.Conn},
			SiteID: strings.TrimSpace(os.Getenv("PACS_SITE_ID")),
			Operations: &inferenceRepository.InferenceModelDeploymentOperationRepository{
				FirebaseAdminSDK: firebaseAdminSDK,
			},
		}
		return medlogAuditBridge{writer: &medlog.FencedDeploymentWriter{
			Writer: inner, Gate: gate, Selection: medlog.WriterMedLog,
		}}
	default:
		return operationAuditBridge{recorder: &deploymentaudit.FencedRecorder{
			Recorder: &deploymentaudit.Recorder{
				Store:  &deploymentaudit.PostgresStore{DB: postgresqlDBHanddler.Conn},
				SiteID: deploymentaudit.SiteID(),
			},
			Gate:      gate,
			Selection: medlog.WriterA5,
		}}
	}
}

// deploymentCutoverService is the A7.4 preflight / quiesce / activate gate.
func deploymentCutoverService() *medlog.CutoverService {
	if postgresqlDBHanddler == nil || postgresqlDBHanddler.Conn == nil {
		return nil
	}
	return NewDeploymentCutoverService(postgresqlDBHanddler.Conn, strings.TrimSpace(os.Getenv("PACS_SITE_ID")))
}

// NewDeploymentCutoverService builds the production cutover gate used by
// servicecontainer and CLI. Exported for wiring tests without a live DB.
func NewDeploymentCutoverService(db *sqlx.DB, siteID string) *medlog.CutoverService {
	if db == nil {
		return nil
	}
	normalizedSite := strings.TrimSpace(siteID)
	if normalizedSite != "" {
		if site, err := medlog.NormalizeCutoverSiteID(normalizedSite); err == nil {
			normalizedSite = site
		} else {
			normalizedSite = strings.ToLower(normalizedSite)
		}
	}
	return &medlog.CutoverService{
		Store:  &medlog.PostgresCutoverStore{DB: db},
		A5:     &deploymentaudit.PreflightInspector{DB: db},
		SiteID: normalizedSite,
	}
}

// NewDeploymentAuditHistoryStore builds mode-aware history from durable gate
// state. MedLog is authoritative when the gate is active or rollback_review.
func NewDeploymentAuditHistoryStore(db *sqlx.DB, selection string, siteID string, gate *medlog.CutoverService) deploymentaudit.HistoryLister {
	if db == nil {
		return nil
	}
	normalizedSite := strings.TrimSpace(siteID)
	if normalizedSite != "" {
		if site, err := medlog.NormalizeCutoverSiteID(normalizedSite); err == nil {
			normalizedSite = site
		} else {
			normalizedSite = strings.ToLower(normalizedSite)
		}
	}
	a5 := &deploymentaudit.PostgresStore{DB: db}
	med := &medlog.DeploymentHistoryStore{DB: db, SiteID: normalizedSite}
	return &deploymentaudit.ModeHistoryStore{
		Mode:   selection,
		A5:     a5,
		MedLog: med,
		GateActive: func(ctx context.Context) (bool, error) {
			if gate == nil {
				return false, nil
			}
			return gate.AuthoritativeMedLogHistory(ctx)
		},
	}
}

// unavailableAuditRecorder fails closed when the local audit outbox cannot be
// opened (no Postgres). Mutations must not proceed without durable evidence.
type unavailableAuditRecorder struct{}

func (unavailableAuditRecorder) RequireAvailable() error {
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

func (unavailableAuditRecorder) RecordTransition(
	context.Context,
	inferenceEntity.InferenceModelDeploymentOperation,
	modelupgrade.DeploymentAuditAttribution,
) error {
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

func (unavailableAuditRecorder) RecordDenied(
	context.Context, string, string, string, modelupgrade.DeploymentAuditAttribution,
) error {
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

func (unavailableAuditRecorder) RecordUnknownHostChange(
	context.Context, string, string, string, inferenceEntity.InferenceModelDeployment,
) error {
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

type operationAuditBridge struct {
	recorder interface {
		RequireAvailable() error
		RecordTransition(context.Context, inferenceEntity.InferenceModelDeploymentOperation, deploymentaudit.Attribution) error
		RecordDenied(context.Context, string, string, string, deploymentaudit.Attribution) error
		RecordUnknownHostChange(context.Context, string, string, string, deploymentaudit.ArtifactIdentity) error
	}
}

func (bridge operationAuditBridge) RequireAvailable() error {
	return bridge.recorder.RequireAvailable()
}

func bridgeAttribution(attr modelupgrade.DeploymentAuditAttribution) deploymentaudit.Attribution {
	return deploymentaudit.Attribution{
		RequestingHuman:    attr.RequestingHuman,
		AgentID:            attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal,
		ApproverID:         attr.ApproverID,
		DelegatedHuman:     attr.DelegatedHuman,
		Origin:             attr.Origin,
	}
}

func (bridge operationAuditBridge) RecordTransition(
	ctx context.Context,
	operation inferenceEntity.InferenceModelDeploymentOperation,
	attr modelupgrade.DeploymentAuditAttribution,
) error {
	return bridge.recorder.RecordTransition(ctx, operation, bridgeAttribution(attr))
}

func (bridge operationAuditBridge) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr modelupgrade.DeploymentAuditAttribution,
) error {
	return bridge.recorder.RecordDenied(ctx, tenantID, registrationID, reasonCode, bridgeAttribution(attr))
}

func (bridge operationAuditBridge) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed inferenceEntity.InferenceModelDeployment,
) error {
	return bridge.recorder.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, deploymentaudit.ArtifactIdentity{
		CatalogVersionID: observed.CatalogVersionID,
		ImageReference:   observed.ImageReference,
		ImageDigest:      observed.ImageDigest,
		LocalImageID:     observed.LocalImageID,
		ContainerID:      observed.ContainerID,
		ModelVersion:     observed.ModelVersion,
	})
}

type medlogDeploymentAuditWriter interface {
	RequireAvailable() error
	PrepareTransition(context.Context, inferenceEntity.InferenceModelDeploymentOperation, medlog.DeploymentAttributionInput) error
	AbortTransition(context.Context, inferenceEntity.InferenceModelDeploymentOperation) error
	MarkUncertain(context.Context, inferenceEntity.InferenceModelDeploymentOperation) error
	BlocksUnsafeContinuation(context.Context, inferenceEntity.InferenceModelDeploymentOperation) (bool, error)
	RecordTransition(context.Context, inferenceEntity.InferenceModelDeploymentOperation, medlog.DeploymentAttributionInput) error
	RecordDenied(context.Context, string, string, string, medlog.DeploymentAttributionInput) error
	RecordUnknownHostChange(context.Context, string, string, string, inferenceEntity.InferenceModelDeployment) error
	RecoveryPass(context.Context) error
}

type medlogAuditBridge struct {
	writer medlogDeploymentAuditWriter
}

func (bridge medlogAuditBridge) RequireAvailable() error {
	return bridge.writer.RequireAvailable()
}

func medlogAttr(attr modelupgrade.DeploymentAuditAttribution) medlog.DeploymentAttributionInput {
	return medlog.DeploymentAttributionInput{
		RequestingHuman:    attr.RequestingHuman,
		AgentID:            attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal,
		ApproverID:         attr.ApproverID,
		DelegatedHuman:     attr.DelegatedHuman,
		Origin:             attr.Origin,
	}
}

func (bridge medlogAuditBridge) PrepareTransition(
	ctx context.Context,
	operation inferenceEntity.InferenceModelDeploymentOperation,
	attr modelupgrade.DeploymentAuditAttribution,
) error {
	return bridge.writer.PrepareTransition(ctx, operation, medlogAttr(attr))
}

func (bridge medlogAuditBridge) AbortTransition(
	ctx context.Context,
	operation inferenceEntity.InferenceModelDeploymentOperation,
) error {
	return bridge.writer.AbortTransition(ctx, operation)
}

func (bridge medlogAuditBridge) MarkUncertain(
	ctx context.Context,
	operation inferenceEntity.InferenceModelDeploymentOperation,
) error {
	return bridge.writer.MarkUncertain(ctx, operation)
}

func (bridge medlogAuditBridge) ReconcileInterruptedWrites(ctx context.Context) error {
	// Single-flight recovery pass so startup and the background loop never
	// overlap ownership of the same reconcile sweep.
	return bridge.writer.RecoveryPass(ctx)
}

func (bridge medlogAuditBridge) BlocksUnsafeContinuation(
	ctx context.Context,
	operation inferenceEntity.InferenceModelDeploymentOperation,
) (bool, error) {
	return bridge.writer.BlocksUnsafeContinuation(ctx, operation)
}

func (bridge medlogAuditBridge) RecordTransition(
	ctx context.Context,
	operation inferenceEntity.InferenceModelDeploymentOperation,
	attr modelupgrade.DeploymentAuditAttribution,
) error {
	return bridge.writer.RecordTransition(ctx, operation, medlogAttr(attr))
}

func (bridge medlogAuditBridge) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr modelupgrade.DeploymentAuditAttribution,
) error {
	return bridge.writer.RecordDenied(ctx, tenantID, registrationID, reasonCode, medlogAttr(attr))
}

func (bridge medlogAuditBridge) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed inferenceEntity.InferenceModelDeployment,
) error {
	return bridge.writer.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, observed)
}

// DeploymentAuditWorker ships sealed A5 deployment audit events to Elasticsearch.
// After an A7.4 MedLog cutover the A5 forwarder is retired; clinical MedLog
// shipping continues via MedLogWorker.
func DeploymentAuditWorker() *deploymentaudit.Worker {
	m.Lock()
	defer m.Unlock()
	if postgresqlDBHanddler == nil || postgresqlDBHanddler.Conn == nil || elasticsearchDBHandler == nil {
		return nil
	}
	if _, err := medlog.ParseDeploymentWriterSelection(os.Getenv(medlog.WriterEnv)); err != nil {
		log.Println("[deployment-audit] A5 forwarder unavailable: invalid writer selection")
		return nil
	}
	// Retire only after durable cutover in the DB — never solely from env=medlog.
	if gate := deploymentCutoverService(); gate != nil {
		retired, snapErr := gate.A5ForwarderRetired(context.Background())
		if snapErr == nil && retired {
			log.Printf("[deployment-audit] A5 forwarder retired reason_code=%s", medlog.ReasonWriterFenced)
			return nil
		}
	}
	return &deploymentaudit.Worker{
		Store:   &deploymentaudit.PostgresStore{DB: postgresqlDBHanddler.Conn},
		Indexer: elasticsearchDBHandler,
	}
}

// DeploymentAuditHistoryStore lists tenant-authorized deployment audit events
// from the authoritative local store derived from the durable cutover gate.
func DeploymentAuditHistoryStore() deploymentaudit.HistoryLister {
	if postgresqlDBHanddler == nil || postgresqlDBHanddler.Conn == nil {
		return nil
	}
	selection, _ := medlog.ParseDeploymentWriterSelection(os.Getenv(medlog.WriterEnv))
	return NewDeploymentAuditHistoryStore(
		postgresqlDBHanddler.Conn,
		selection,
		strings.TrimSpace(os.Getenv("PACS_SITE_ID")),
		deploymentCutoverService(),
	)
}

// RegisterDeploymentAuditController serves GET .../model/deployment-audit.
func (k *kernel) RegisterDeploymentAuditController() *inferenceREST.DeploymentAuditController {
	return &inferenceREST.DeploymentAuditController{History: DeploymentAuditHistoryStore()}
}

// DeploymentCutoverService exposes the A7.4 operator gate for CLI commands.
func DeploymentCutoverService() *medlog.CutoverService {
	return deploymentCutoverService()
}

// RegisterPredictionActivationController serves A7.3 prediction-to-activation
// lineage lookups under models.read.
func (k *kernel) RegisterPredictionActivationController() *inferenceREST.PredictionActivationController {
	return &inferenceREST.PredictionActivationController{
		Lookup: k.inferenceCommandServiceContainer(),
	}
}

// configuredProcessingRunIDRequirement reads INFERENCE_REQUIRE_PROCESSING_RUN_ID.
// It is on unless set to an explicit false: a job without a processing run is
// logged without the run that says who or what started it.
func configuredProcessingRunIDRequirement() bool {
	required, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("INFERENCE_REQUIRE_PROCESSING_RUN_ID")))
	return err != nil || required
}

func configuredStudyServiceDispatchConcurrency() int {
	const defaultConcurrency = 16

	value := strings.TrimSpace(os.Getenv("STUDY_SERVICE_DISPATCH_CONCURRENCY"))
	if value == "" {
		return defaultConcurrency
	}

	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return defaultConcurrency
	}

	return parsed
}

// OrthancTenantStudySync assigns the studies of the shared Orthanc to tenants.
func OrthancTenantStudySync() *orthancService.TenantStudySync {
	m.Lock()
	defer m.Unlock()

	return &orthancService.TenantStudySync{
		Store:           orthancTenantStudyRepository(),
		Uploads:         orthancStudyUploadRepository(),
		OrthancBaseURL:  os.Getenv("ORTHANC_BASE_URL"),
		DefaultTenantID: orthancRepository.DefaultTenantID(),
	}
}

func OrthancCommandServiceDI() *orthancService.OrthancCommandService {
	m.Lock()
	defer m.Unlock()

	repository := &orthancRepository.OrthancCommandRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	service := &orthancService.OrthancCommandService{
		OrthancCommandRepositoryInterface: &orthancRepository.OrthancCommandRepositoryCircuitBreaker{
			OrthancCommandRepositoryInterface: repository,
		},
		OrthancQueryRepositoryInterface: &orthancRepository.OrthancQueryRepositoryCircuitBreaker{
			OrthancQueryRepositoryInterface: &orthancRepository.OrthancQueryRepository{
				FirebaseAdminSDK: firebaseAdminSDK,
			},
		},
		OrthancTenantStudyRepositoryInterface: orthancVisibleStudyRepository(),
		OrthancAPIInterface:                   orthancAPI,
		TenantQueryServiceInterface:           k.tenantQueryServiceContainer(),
		ElasticsearchCommandServiceInterface:  k.elasticsearchCommandServiceContainer(),
		UserQueryServiceInterface:             k.userQueryServiceContainer(),
		StoreBackReports: &inferenceService.StoreBackReports{
			Results: k.inferenceQueryServiceContainer(),
			Studies: orthancAPI,
		},
		LiveUploads: orthancStudyUploadRepository(),
	}
	if recorder, ok := medLogRecorder().(*medlog.Recorder); ok && recorder != nil {
		service.MedLog = recorder
	}

	return service
}

func (k *kernel) elasticsearchCommandServiceContainer() *elasticsearchService.ElasticsearchCommandService {
	queryRepository := &elasticsearchRepository.ElasticsearchQueryRepository{
		ElasticsearchDBHandlerInterface: elasticsearchDBHandler,
	}

	repository := &elasticsearchRepository.ElasticsearchCommandRepository{
		ElasticsearchDBHandlerInterface: elasticsearchDBHandler,
	}

	service := &elasticsearchService.ElasticsearchCommandService{
		ElasticsearchCommandRepositoryInterface: &elasticsearchRepository.ElasticsearchCommandRepositoryCircuitBreaker{
			ElasticsearchCommandRepositoryInterface: repository,
		},
		ElasticsearchQueryRepositoryInterface: &elasticsearchRepository.ElasticsearchQueryRepositoryCircuitBreaker{
			ElasticsearchQueryRepositoryInterface: queryRepository,
		},
		KibanaAPIInterface: kibanaAPI,
	}

	return service
}

func (k *kernel) elasticsearchQueryServiceContainer() *elasticsearchService.ElasticsearchQueryService {
	repository := &elasticsearchRepository.ElasticsearchQueryRepository{
		ElasticsearchDBHandlerInterface: elasticsearchDBHandler,
	}

	service := &elasticsearchService.ElasticsearchQueryService{
		ElasticsearchQueryRepositoryInterface: &elasticsearchRepository.ElasticsearchQueryRepositoryCircuitBreaker{
			ElasticsearchQueryRepositoryInterface: repository,
		},
	}

	return service
}

func (k *kernel) iamCommandServiceContainer() *iamService.IAMCommandService {
	repository := &iamRepository.IAMCommandRepository{
		RedisDBHandlerInterface: redisIAMDBHandler,
	}

	service := &iamService.IAMCommandService{
		IAMCommandRepositoryInterface: &iamRepository.IAMCommandRepositoryCircuitBreaker{
			IAMCommandRepositoryInterface: repository,
		},
		UserQueryServiceInterface:            k.userQueryServiceContainer(),
		ElasticsearchCommandServiceInterface: k.elasticsearchCommandServiceContainer(),
		TenantQueryServiceInterface:          k.tenantQueryServiceContainer(),
		FirebaseAdminSDK:                     firebaseAdminSDK,
		TenantIDTokenVerifierInterface:       firebaseAdminSDK,
		IdentityToolkitAPIInterface:          identityToolkitAPI,
		LoginTurnstileAPIInterface:           cloudflareAPI,
		LoginAbuseProtectionInterface: &iamService.RedisLoginAbuseProtection{
			RedisDBHandlerInterface: redisIAMDBHandler,
			Config:                  iamService.LoginAbuseProtectionConfigFromEnvironment(),
		},
		LoginTurnstileAllowedHostnames: iamService.LoginTurnstileAllowedHostnamesFromEnvironment(
			os.Getenv("LOGIN_TURNSTILE_ALLOWED_HOSTNAMES"),
		),
		LoginChallengeMode: iamService.LoginChallengeModeFromEnvironment(),
		MailgunSDK:         mailgunSDK,
	}

	return service
}

func (k *kernel) iamQueryServiceContainer() *iamService.IAMQueryService {
	repository := &iamRepository.IAMQueryRepository{
		RedisDBHandlerInterface: redisIAMDBHandler,
	}

	service := &iamService.IAMQueryService{
		IAMQueryRepositoryInterface: &iamRepository.IAMQueryRepositoryCircuitBreaker{
			IAMQueryRepositoryInterface: repository,
		},
	}

	return service
}

func (k *kernel) inferenceCommandServiceContainer() *inferenceService.InferenceCommandService {
	service := InferenceCommandServiceDI()
	if service.UpstreamResults == nil {
		// Upstream model inputs read stored results through the query side.
		service.UpstreamResults = k.inferenceQueryServiceContainer()
	}
	return service
}

func (k *kernel) inferenceQueryServiceContainer() *inferenceService.InferenceQueryService {
	repository := &inferenceRepository.InferenceQueryRepository{
		FirebaseAdminSDK:              firebaseAdminSDK,
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
	}
	processingRunRepository := &inferenceRepository.InferenceProcessingRunRepository{
		PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
	}

	studyResults := &inferenceService.StudyServiceDispatcher{
		StudyServiceBaseURL:       os.Getenv("STUDY_SERVICE_BASE_URL"),
		StudyServiceOperatorToken: os.Getenv("STUDY_SERVICE_OPERATOR_TOKEN"),
		StudyServiceClient:        &http.Client{Timeout: 5 * time.Second},
	}
	reportRenderTimeout, reportMaxBytes := inferenceService.ViewerReportLimitsFromEnvironment()

	service := &inferenceService.InferenceQueryService{
		InferenceQueryRepositoryInterface: &inferenceRepository.InferenceQueryRepositoryCircuitBreaker{
			InferenceQueryRepositoryInterface: repository,
		},
		InferenceProcessingRunRepositoryInterface: &inferenceRepository.InferenceProcessingRunRepositoryCircuitBreaker{
			InferenceProcessingRunRepositoryInterface: processingRunRepository,
		},
		InferenceModelVersionRepositoryInterface: &inferenceRepository.InferenceModelVersionRepository{
			FirebaseAdminSDK: firebaseAdminSDK,
		},
		DockerSDKInterface:                dockerSDK,
		DockerInferenceAPIInterface:       dockerInferenceAPI,
		InferenceQuotaManagerInterface:    inferenceQuotaManager,
		ProcessingResultProviderInterface: studyResults,
		StudyResultsProvider:              studyResults,
		RunLabelProvider:                  studyResults,
		MedLogRuns:                        medLogRuns(),
		ModelReportRenderer:               dockerInferenceAPI,
		UpstreamInputsDeriver:             dockerInferenceAPI,
		ReportRenderTimeout:               reportRenderTimeout,
		ReportMaxBytes:                    reportMaxBytes,
		FeedbackUsers:                     k.userQueryServiceContainer(),
	}
	// Last good model info survives restarts (migration 000014); without the
	// table it is kept in memory only.
	if postgresqlDBHanddler != nil && postgresqlDBHanddler.Conn != nil {
		service.AvailableModelStore = &inferenceRepository.AvailableModelInfoRepository{DB: postgresqlDBHanddler.Conn}
	}

	return service
}

func (k *kernel) leadCommandServiceContainer() *leadService.LeadCommandService {
	service := &leadService.LeadCommandService{
		MailchimpAPIInterface:  mailchimpAPI,
		CloudflareAPIInterface: cloudflareAPI,
	}

	return service
}

func (k *kernel) leadQueryServiceContainer() *leadService.LeadQueryService {
	service := &leadService.LeadQueryService{}

	return service
}

func (k *kernel) orthancCommandServiceContainer() *orthancService.OrthancCommandService {
	return OrthancCommandServiceDI()
}

func (k *kernel) orthancQueryServiceContainer() *orthancService.OrthancQueryService {
	repository := &orthancRepository.OrthancQueryRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	service := &orthancService.OrthancQueryService{
		OrthancQueryRepositoryInterface: &orthancRepository.OrthancQueryRepositoryCircuitBreaker{
			OrthancQueryRepositoryInterface: repository,
		},
		OrthancTenantStudyRepositoryInterface: orthancVisibleStudyRepository(),
		OrthancAPIInterface:                   orthancAPI,
		TenantQueryServiceInterface:           k.tenantQueryServiceContainer(),
		ElasticsearchCommandServiceInterface:  k.elasticsearchCommandServiceContainer(),
		UserQueryServiceInterface:             k.userQueryServiceContainer(),
	}

	return service
}

// orchestratorServiceContainer returns the orchestrator service with dependencies
func (k *kernel) orchestratorServiceContainer() *orchestratorService.OrchestratorService {
	// Configure orchestrator service
	orchestratorAPIURL := os.Getenv("ORCHESTRATOR_API_URL")

	// Shared with the chat backend; unset leaves the Chat Feedback tab empty (503).
	// Also sent as X-Service-Token on every chat backend call: without Firebase the
	// chat backend serves user routes only for this gateway.
	chatServiceToken := strings.TrimSpace(os.Getenv("CHAT_FEEDBACK_SERVICE_TOKEN"))
	service := &orchestratorService.OrchestratorService{
		OrchestratorAPIURL:       orchestratorAPIURL,
		OrchestratorClient:       orchestratorService.NewOrchestratorClient(chatServiceToken, &http.Client{Timeout: 5 * time.Minute}),
		ThreadsByID:              make(map[string]*entity.Thread),
		ChatFeedbackServiceToken: chatServiceToken,
	}

	return service
}

func (k *kernel) tenantCommandServiceContainer() *tenantService.TenantCommandService {
	repository := &tenantRepository.TenantCommandRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	service := &tenantService.TenantCommandService{
		TenantCommandRepositoryInterface: &tenantRepository.TenantCommandRepositoryCircuitBreaker{
			TenantCommandRepositoryInterface: repository,
		},
	}

	return service
}

func (k *kernel) tenantQueryServiceContainer() *tenantService.TenantQueryService {
	repository := &tenantRepository.TenantQueryRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	service := &tenantService.TenantQueryService{
		TenantQueryRepositoryInterface: &tenantRepository.TenantQueryRepositoryCircuitBreaker{
			TenantQueryRepositoryInterface: repository,
		},
	}

	return service
}

func (k *kernel) userCommandServiceContainer() *userService.UserCommandService {
	repository := &userRepository.UserCommandRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	queryRepository := &userRepository.UserQueryRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	service := &userService.UserCommandService{
		CloudflareAPIInterface: cloudflareAPI,
		RegistrationRateLimiterInterface: &userService.RedisRegistrationRateLimiter{
			RedisDBHandlerInterface: redisIAMDBHandler,
			Config:                  userService.RegistrationRateLimitConfigFromEnvironment(),
		},
		UserCommandRepositoryInterface: &userRepository.UserCommandRepositoryCircuitBreaker{
			UserCommandRepositoryInterface: repository,
		},
		UserQueryRepositoryInterface: &userRepository.UserQueryRepositoryCircuitBreaker{
			UserQueryRepositoryInterface: queryRepository,
		},
		TenantCommandServiceInterface:        k.tenantCommandServiceContainer(),
		TenantQueryServiceInterface:          k.tenantQueryServiceContainer(),
		InferenceCommandServiceInterface:     k.inferenceCommandServiceContainer(),
		InferenceQueryServiceInterface:       k.inferenceQueryServiceContainer(),
		ElasticsearchCommandServiceInterface: k.elasticsearchCommandServiceContainer(),
		IAMCommandServiceInterface:           k.iamCommandServiceContainer(),
		MailgunSDKInterface:                  mailgunSDK,
		PolicyCatalog:                        userService.PolicyCatalogFromEnvironment(),
	}

	return service
}

func (k *kernel) userQueryServiceContainer() *userService.UserQueryService {
	repository := &userRepository.UserQueryRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	commandRepository := &userRepository.UserCommandRepository{
		FirebaseAdminSDK: firebaseAdminSDK,
	}

	service := &userService.UserQueryService{
		UserQueryRepositoryInterface: &userRepository.UserQueryRepositoryCircuitBreaker{
			UserQueryRepositoryInterface: repository,
		},
		UserCommandRepositoryInterface: &userRepository.UserCommandRepositoryCircuitBreaker{
			UserCommandRepositoryInterface: commandRepository,
		},
		TenantQueryServiceInterface:          k.tenantQueryServiceContainer(),
		ElasticsearchCommandServiceInterface: k.elasticsearchCommandServiceContainer(),
		DocusignAPIInterface:                 docusignAPI,
		PolicyCatalog:                        userService.PolicyCatalogFromEnvironment(),
	}

	return service
}

func registerHandlers() {
	var err error

	// create new redis connection
	redisIAMDBHandler = &redis.RedisDBHandler{}

	redisIAMDB, _ := strconv.Atoi(os.Getenv("REDIS_IAM_DB"))
	_, err = redisIAMDBHandler.Connect(fmt.Sprintf("%s:%s", os.Getenv("REDIS_HOST"), os.Getenv("REDIS_PORT")), os.Getenv("REDIS_PASSWORD"), redisIAMDB)
	if err != nil {
		log.Fatalf("[SERVER] cannot connect to account redis IAM server %v", err)
	}
	inferenceQuotaManager = &inferenceService.RedisInferenceQuotaManager{
		Client: redisIAMDBHandler.Client,
		Config: inferenceService.InferenceQuotaConfigFromEnvironment(),
	}
	worklistNotificationBroker = inferenceService.NewRedisWorklistNotificationBroker(
		&inferenceService.RedisWorklistNotificationTransport{Client: redisIAMDBHandler.Client},
	)
	if err = worklistNotificationBroker.Start(context.Background()); err != nil {
		log.Fatalf("[SERVER] cannot subscribe to worklist Redis events %v", err)
	}
	modelDeploymentEventBroker = inferenceService.NewRedisModelDeploymentOperationBroker(
		&inferenceService.RedisWorklistNotificationTransport{
			Client: redisIAMDBHandler.Client, Channel: inferenceService.DefaultRedisModelDeploymentOperationChannel,
		},
	)
	if err = modelDeploymentEventBroker.Start(context.Background()); err != nil {
		log.Fatalf("[SERVER] cannot subscribe to model deployment Redis events %v", err)
	}

	// create new elasticsearch connection
	elasticsearchDBHandler, err = elasticsearch.NewTypedClient(elasticsearchTypes.Config{
		ElasticsearchURL: os.Getenv("ELASTICSEARCH_URL"),
		Username:         os.Getenv("ELASTICSEARCH_USERNAME"),
		Password:         os.Getenv("ELASTICSEARCH_PASSWORD"),
	})
	if err != nil {
		log.Fatalf("[SERVER] cannot create elasticsearch server: %v", err)
	}

	// create new postgresql connection
	postgresqlDBHanddler = &postgresql.PostgreSQLDBHandler{}

	err = postgresqlDBHanddler.Connect(postgresqlTypes.ConnectionParams{
		DBHost:     os.Getenv("POSTGRES_DB_HOST"),
		DBPort:     os.Getenv("POSTGRES_DB_PORT"),
		DBDatabase: os.Getenv("POSTGRES_DB_DATABASE"),
		DBUsername: os.Getenv("POSTGRES_DB_USERNAME"),
		DBPassword: os.Getenv("POSTGRES_DB_PASSWORD"),
	})
	if err != nil {
		log.Fatalf("[SERVER] cannot connect to postgresql server: %v", err)
	}

	// init firebase admin sdk
	firebaseAdminSDK, err = firebaseadmin.NewApp(context.Background(), os.Getenv("FIREBASE_CONFIG_FILE_PATH"), os.Getenv("FIREBASE_PROJECT_ID"))
	if err != nil {
		log.Fatalf("[SERVER] cannot initialize firebase admin app: %v", err)
	}

	// init orthanc connection
	orthancAPI = orthanc.Init(os.Getenv("ORTHANC_BASE_URL"))
	// Retrieve moves are saved in Postgres (migration 000015) and retried by a
	// background loop, so a restart does not drop them.
	if err := orthanc.UseMoveStore(orthanc.PostgresMoveStore{DB: postgresqlDBHanddler}); err != nil {
		log.Printf("[SERVER] cannot load saved Orthanc moves: %v", err)
	}
	go orthancAPI.SuperviseMoves(context.Background())

	// init kibana connection
	kibanaAPI = kibana.Init(os.Getenv("KIBANA_BASE_URL"), os.Getenv("ELASTICSEARCH_USERNAME"), os.Getenv("ELASTICSEARCH_PASSWORD"))

	// init mailchimp API
	mailchimpAPI = mailchimp.Init(mailchimpTypes.Config{
		BaseURL: os.Getenv("MAILCHIMP_BASE_URL"),
		APIKey:  os.Getenv("MAILCHIMP_API_KEY"),
		ListID:  os.Getenv("MAILCHIMP_LIST_ID"),
	})

	// init cloudflare API
	cloudflareAPI = cloudflare.Init(os.Getenv("CLOUDFLARE_SECRET_KEY"))

	// init Firebase Identity Toolkit password authentication API
	identityToolkitAPI = identitytoolkit.Init(os.Getenv("FIREBASE_WEB_API_KEY"))

	// init mailgun sdk
	mailgunSDK, err = mailgun.NewMailgun(mailgunTypes.Config{
		APIKey: os.Getenv("MAILGUN_API_KEY"),
		Domain: os.Getenv("MAILGUN_DOMAIN"),
	})
	if err != nil {
		log.Fatalf("[SERVER] cannot initialize mailgun: %v", err)
	}

	// init docker sdk
	dockerSDK, err = docker.NewClient(dockerTypes.Config{
		Username:           os.Getenv("DOCKER_USERNAME"),
		Password:           os.Getenv("DOCKER_PASSWORD"),
		Network:            os.Getenv("DOCKER_NETWORK"),
		GPUDefaultUUID:     os.Getenv("MODEL_GPU_DEFAULT_UUID"),
		GPUAssignmentsJSON: os.Getenv("MODEL_GPU_ASSIGNMENTS"),
	})
	if err != nil {
		log.Fatalf("[SERVER] cannot initialize docker: %v", err)
	}

	// init docker inference api
	dockerInferenceAPI = &dockerinference.DockerInferenceAPI{ControlTokens: dockerSDK, Addresses: dockerSDK}
	managerConfig, managerErr := modelmanager.ConfigFromEnv(os.Getenv)
	if managerErr != nil {
		log.Fatalf("[SERVER] invalid model manager configuration: %v", managerErr)
	}
	if managerConfig.Enabled {
		modelManager, managerErr = modelmanager.New(managerConfig, &modelmanager.ContainerBackend{Docker: dockerSDK, API: dockerInferenceAPI})
		if managerErr != nil {
			log.Fatalf("[SERVER] cannot initialize model manager: %v", managerErr)
		}
		modelRepository := &inferenceRepository.InferenceQueryRepository{FirebaseAdminSDK: firebaseAdminSDK}
		reconcile := func(ctx context.Context) error {
			containerIDs, err := modelRepository.ListRegisteredModelContainerIDs(ctx)
			if err != nil {
				return err
			}
			return modelManager.Reconcile(ctx, containerIDs)
		}
		// Measured GPU memory survives restarts in Postgres, or in a JSON file
		// when MODEL_GPU_MEASURE_STATE_PATH is set. A missing table or file only
		// means measurement starts again from nothing.
		var measurementStore modelmanager.MeasurementStore = &inferenceRepository.ModelGPUMeasurementRepository{DB: postgresqlDBHanddler.Conn}
		if managerConfig.MeasureStatePath != "" {
			measurementStore = &modelmanager.FileMeasurementStore{Path: managerConfig.MeasureStatePath}
		}
		if managerConfig.MeasureInterval > 0 {
			loadCtx, cancelLoad := context.WithTimeout(context.Background(), 10*time.Second)
			if loadErr := modelManager.LoadMeasurements(loadCtx, measurementStore); loadErr != nil {
				log.Printf("[SERVER] stored GPU measurements are unavailable; measuring from scratch: %v", loadErr)
			}
			cancelLoad()
			go modelManager.RunGPUMeasurement(context.Background(), dockerSDK, measurementStore)
		}
		reconcileCtx, cancelReconcile := context.WithTimeout(context.Background(), managerConfig.OperationTimeout)
		containerIDs, catalogErr := modelRepository.ListRegisteredModelContainerIDs(reconcileCtx)
		if catalogErr != nil {
			cancelReconcile()
			log.Fatalf("[SERVER] cannot load initial model manager inventory: %v", catalogErr)
		}
		catalogErr = modelManager.Reconcile(reconcileCtx, containerIDs)
		cancelReconcile()
		if catalogErr != nil {
			// Keep authentication, Firestore-backed configuration, worklists and
			// callbacks available. The unreconciled manager still rejects inference.
			log.Printf("[SERVER] GPU admission unavailable; control plane continuing: %v", catalogErr)
			go retryModelManagerReconciliation(context.Background(), reconcile, managerConfig.OperationTimeout, 30*time.Second)
		} else {
			log.Printf("[SERVER] model manager reconciled models=%d", len(modelManager.Snapshot().Models))
		}
		go modelManager.RunIdleEviction(context.Background())
		go modelManager.RunReservationReconciliation(context.Background())

		candidateValidator, validationErr := modelupgrade.NewCandidateValidator(
			dockerSDK,
			dockerInferenceAPI,
			modelupgrade.CandidateValidationConfig{
				AllowedImageNamespace: modelUpgradeImageNamespace(),
				ReadinessTimeout:      modelUpgradeDuration("MODEL_UPGRADE_READINESS_TIMEOUT_SECONDS", 5*time.Minute),
				PollInterval:          modelUpgradeDuration("MODEL_UPGRADE_POLL_INTERVAL_SECONDS", 2*time.Second),
			},
		)
		if validationErr != nil {
			log.Fatalf("[SERVER] invalid model upgrade validation configuration: %v", validationErr)
		}
		modelQueryRepository := &inferenceRepository.InferenceQueryRepository{FirebaseAdminSDK: firebaseAdminSDK}
		modelCommandRepository := &inferenceRepository.InferenceCommandRepository{
			FirebaseAdminSDK:              firebaseAdminSDK,
			PostgresSQLDBHandlerInterface: postgresqlDBHanddler,
		}
		modelVersionRepository := &inferenceRepository.InferenceModelVersionRepository{FirebaseAdminSDK: firebaseAdminSDK}
		ingestionJobPropagator, propagationErr := modelupgrade.NewIngestionJobPropagator(
			postgresqlDBHanddler,
			modelupgrade.IngestionJobPropagatorConfig{
				PollInterval: modelUpgradeDuration("MODEL_INGESTION_PROPAGATION_POLL_INTERVAL_SECONDS", 250*time.Millisecond),
			},
		)
		if propagationErr != nil {
			log.Fatalf("[SERVER] cannot initialize ingestion job upgrade propagation: %v", propagationErr)
		}
		registry := &inferenceService.InferenceCommandService{
			InferenceQueryRepositoryInterface: modelQueryRepository,
			DockerSDKInterface:                dockerSDK,
			DockerInferenceAPIInterface:       dockerInferenceAPI,
		}
		var retention *modelupgrade.PredecessorRetention
		if modelUpgradeBool("MODEL_PREDECESSOR_CLEANUP_ENABLED", false) {
			days := 30
			if value := strings.TrimSpace(os.Getenv("MODEL_PREDECESSOR_RETENTION_DAYS")); value != "" {
				days, _ = strconv.Atoi(value)
			}
			if days < 1 || days > 3650 {
				log.Print("[SERVER] invalid predecessor retention days, cleanup disabled")
			} else {
				retention = &modelupgrade.PredecessorRetention{
					DB: postgresqlDBHanddler.Conn, Models: modelQueryRepository, Docker: dockerSDK,
					Age: time.Duration(days) * 24 * time.Hour,
				}
			}
		}
		modelUpgradeCoordinator, validationErr = modelupgrade.NewUpgradeCoordinator(
			dockerSDK,
			dockerInferenceAPI,
			candidateValidator,
			modelManager,
			modelQueryRepository,
			modelVersionRepository,
			modelCommandRepository,
			modelupgrade.CoordinatorConfig{
				Retention: retention,
				ConfirmDeployment: registry.DeploymentConfirmation(
					os.Getenv("STUDY_SERVICE_BASE_URL"), os.Getenv("STUDY_SERVICE_INGEST_TOKEN"),
				),
				DrainTimeout:              modelUpgradeDuration("MODEL_UPGRADE_DRAIN_TIMEOUT_SECONDS", 5*time.Minute),
				RollbackTimeout:           modelUpgradeDuration("MODEL_UPGRADE_ROLLBACK_TIMEOUT_SECONDS", 5*time.Minute),
				AllowCandidateDeployments: modelUpgradeBool("INFERENCE_ALLOW_CANDIDATE_DEPLOYMENTS", false),
			},
			ingestionJobPropagator,
		)
		if validationErr != nil {
			log.Fatalf("[SERVER] cannot initialize model upgrade coordinator: %v", validationErr)
		}
		deploymentOperationRepository := &inferenceRepository.InferenceModelDeploymentOperationRepository{
			FirebaseAdminSDK: firebaseAdminSDK,
		}
		accessResolver := k.accessServiceContainer()
		modelDeploymentOperations, validationErr = modelupgrade.NewOperationManagerWithAudit(
			deploymentOperationRepository,
			modelUpgradeCoordinator,
			modelDeploymentEventBroker,
			deploymentAuditRecorder(),
			modelupgrade.OperationManagerConfig{
				RecoverIngestion:   modelUpgradeCoordinator.RecoverIngestion,
				OperationTimeout:   modelUpgradeDuration("MODEL_DEPLOYMENT_OPERATION_TIMEOUT_SECONDS", 30*time.Minute),
				PersistenceTimeout: modelUpgradeDuration("MODEL_DEPLOYMENT_PERSISTENCE_TIMEOUT_SECONDS", 15*time.Second),
				AuthorizeActor: func(ctx context.Context, operation inferenceEntity.InferenceModelDeploymentOperation) error {
					return modelupgrade.AuthorizeQueuedActor(ctx, operation, accessResolver, nil, time.Now().UTC())
				},
			},
		)
		if validationErr != nil {
			log.Fatalf("[SERVER] cannot initialize model deployment operations: %v", validationErr)
		}
		reconcileDeploymentsCtx, cancelDeploymentReconciliation := context.WithTimeout(
			context.Background(),
			modelUpgradeDuration("MODEL_DEPLOYMENT_RECONCILIATION_TIMEOUT_SECONDS", 30*time.Second),
		)
		// Close open MedLog intents before interrupting non-terminal operations.
		// ReconcileInterrupted advances Sequence and prepareAudit fails closed on
		// any remaining open intent for the same operation.
		validationErr = modelDeploymentOperations.ReconcileAuditIntents(reconcileDeploymentsCtx)
		if validationErr != nil {
			if isSystemicDeploymentRecoveryFailure(validationErr) {
				cancelDeploymentReconciliation()
				log.Fatalf("[SERVER] model deployment audit reconciliation failed: %v", validationErr)
			}
			log.Printf(
				"[SERVER] model deployment audit reconciliation incomplete (unsafe operations remain blocked): %v",
				validationErr,
			)
		}
		validationErr = modelDeploymentOperations.ReconcileInterrupted(reconcileDeploymentsCtx)
		cancelDeploymentReconciliation()
		if validationErr != nil {
			if isSystemicDeploymentRecoveryFailure(validationErr) {
				log.Fatalf("[SERVER] model deployment operation reconciliation failed: %v", validationErr)
			}
			log.Printf(
				"[SERVER] model deployment interrupt reconciliation incomplete: %v",
				validationErr,
			)
		}
		// Lifecycle-managed MedLog recovery: expired leases and due retries
		// without requiring another API restart. Cancelled via StopBackgroundRecovery
		// on orderly shutdown. No-op for the default A5 writer.
		recoveryCtx, stopDeploymentRecovery := context.WithCancel(context.Background())
		registerBackgroundCancel(stopDeploymentRecovery)
		modelDeploymentOperations.StartBackgroundRecovery(
			recoveryCtx,
			modelUpgradeDuration("MODEL_DEPLOYMENT_AUDIT_RECOVERY_INTERVAL_SECONDS", 15*time.Second),
		)
		if retention != nil {
			retention.Busy = modelDeploymentOperations.HasActiveDeployment
			go retention.Run(context.Background())
		}
	}

	// init docusign API
	docusignAPI = docusign.Init(docusignTypes.Credential{
		IntegrationKey: os.Getenv("DOCUSIGN_INTEGRATION_KEY"),
		UserID:         os.Getenv("DOCUSIGN_USER_ID"),
		AccountBaseURI: os.Getenv("DOCUSIGN_ACCOUNT_BASE_URI"),
		AuthServer:     os.Getenv("DOCUSIGN_AUTH_SERVER"),
		PrivateKey:     os.Getenv("DOCUSIGN_PRIVATE_KEY"),
		AccountID:      os.Getenv("DOCUSIGN_ACCOUNT_ID"),
	})
}

// modelRegistrationImageNamespaces is the comma-separated allowlist of image
// namespaces /inference/model/add accepts (MODEL_ALLOWED_IMAGE_NAMESPACES),
// falling back to the upgrade namespace.
func modelRegistrationImageNamespaces() string {
	if value := strings.TrimSpace(os.Getenv("MODEL_ALLOWED_IMAGE_NAMESPACES")); value != "" {
		return value
	}
	return modelUpgradeImageNamespace()
}

func isSystemicDeploymentRecoveryFailure(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, medlog.ErrSystemicRecovery) ||
		errors.Is(err, medlog.ErrLocalDurability) ||
		errors.Is(err, modelupgrade.ErrSystemicDeploymentRecovery)
}

var (
	backgroundCancelsMu sync.Mutex
	backgroundCancels   []context.CancelFunc
)

func registerBackgroundCancel(cancel context.CancelFunc) {
	if cancel == nil {
		return
	}
	backgroundCancelsMu.Lock()
	defer backgroundCancelsMu.Unlock()
	backgroundCancels = append(backgroundCancels, cancel)
}

// StopBackgroundServices cancels lifecycle-managed background work (MedLog
// recovery and other registered loops) during orderly process shutdown.
func StopBackgroundServices() {
	backgroundCancelsMu.Lock()
	cancels := append([]context.CancelFunc(nil), backgroundCancels...)
	backgroundCancels = nil
	backgroundCancelsMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if modelDeploymentOperations != nil {
		modelDeploymentOperations.StopBackgroundRecovery()
	}
}

func modelUpgradeImageNamespace() string {
	value := strings.TrimSpace(os.Getenv("MODEL_UPGRADE_ALLOWED_IMAGE_NAMESPACE"))
	if value == "" {
		return modelupgrade.DefaultAllowedImageNamespace
	}
	return value
}

func modelUpgradeDuration(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return fallback
	}
	return time.Duration(seconds) * time.Second
}

func modelUpgradeBool(name string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

// ServiceContainer export instantiated service container once
func ServiceContainer() ServiceContainerInterface {
	m.Lock()
	defer m.Unlock()

	if k == nil {
		containerOnce.Do(func() {
			// register container handlers
			registerHandlers()

			k = &kernel{}

			// run event listeners and cron jobs after all handlers are registered
			go RunInferenceIngestionServiceHandler()
			go RunInferenceIngestionRetrievalWorkerHandler()
			go RunInferenceIngestionReconciliationWorkerHandler()
			go RunOrthancLocalStudiesCacheHandler()
			go RunOrthancModalityRightsHandler()
			go RunOrthancTenantStudySyncHandler()
			go RunOrthancUploadRetentionHandler()
			go RunMedLogWorkerHandler()
			go RunDeploymentAuditWorkerHandler()
		})
	}
	return k
}
