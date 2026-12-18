/*
|--------------------------------------------------------------------------
| Router
|--------------------------------------------------------------------------
|
| This file contains the routes mapping and groupings of your REST API calls.
| See README.md for the routes UI server.
|
*/
package rest

import (
	"api-pacs/internal/logredact"
	"context"
	"expvar"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"api-pacs/interfaces"
	"api-pacs/interfaces/http/rest/middlewares/cors"
	"api-pacs/interfaces/http/rest/middlewares/peeraddr"
	"api-pacs/interfaces/http/rest/middlewares/requestbody"
	"api-pacs/interfaces/http/rest/viewmodels"
	accessEntity "api-pacs/module/access/domain/entity"
)

// ChiRouterInterface declares methods for the chi router
type ChiRouterInterface interface {
	InitRouter() *chi.Mux
	Serve(port int)
}

type router struct{}

type inferenceWorklistHandlers struct {
	getStatuses        http.HandlerFunc
	streamEvents       http.HandlerFunc
	getRunHistory      http.HandlerFunc
	getRunDetail       http.HandlerFunc
	getExecutionResult http.HandlerFunc
	reprocessStudy     http.HandlerFunc
	reprocessStudies   http.HandlerFunc
	// Viewer previous results: reads and single-model runs are available to
	// every authenticated tenant user who accepted the policy, like predict.
	getLatestResults   http.HandlerFunc
	getExecutionReport http.HandlerFunc
	getStudyJobReport  http.HandlerFunc
	getStudyJobResult  http.HandlerFunc
	runStudyModel      http.HandlerFunc
	deriveInputs       http.HandlerFunc
	getStudyMedia      http.HandlerFunc
	getStudyMediaFile  http.HandlerFunc
	// Cancelling the waiting models of a run is open to the same users as
	// the run detail and the viewer run.
	cancelRun http.HandlerFunc
	// Run labels (PACS-447): read like results; adding and removing need
	// models.use (and access to the run's model, checked by the handler).
	getRunLabels       http.HandlerFunc
	addRunLabel        http.HandlerFunc
	removeRunLabel     http.HandlerFunc
	getRunLabelCatalog http.HandlerFunc
}

type inferenceFeedbackHandlers struct {
	get    http.HandlerFunc
	update http.HandlerFunc
	remove http.HandlerFunc
}

// mountInferenceFeedbackRoutes keeps user-owned feedback available to every
// authenticated user. Ownership is enforced by the feedback services using the
// tenant and user stored in the authenticated request context.
func mountInferenceFeedbackRoutes(r chi.Router, vote func(http.Handler) http.Handler, handlers inferenceFeedbackHandlers) {
	r.Get("/{modelID}/feedback", handlers.get)
	r.With(vote).Put("/feedback/update", handlers.update)
	r.With(vote).Delete("/{modelID}/feedback/remove", handlers.remove)
}

// modelAdminPermissionHandlers are the A3 model-administration HTTP handlers.
type modelAdminPermissionHandlers struct {
	getGPUs                   http.HandlerFunc
	getGPUPlacementPlan       http.HandlerFunc
	addModel                  http.HandlerFunc
	listModels                http.HandlerFunc
	listVersions              http.HandlerFunc
	listDeploymentAudit       http.HandlerFunc
	getPredictionActivation   http.HandlerFunc
	getDeploymentActivation   http.HandlerFunc
	deployVersion             http.HandlerFunc
	moveGPU                   http.HandlerFunc
	getDeployment             http.HandlerFunc
	streamDeploymentEvents    http.HandlerFunc
	previewDecommission       http.HandlerFunc
	decommissionModel         http.HandlerFunc
	removeModel               http.HandlerFunc
	updateModel               http.HandlerFunc
	restartContainer          http.HandlerFunc
	startContainer            http.HandlerFunc
	stopContainer             http.HandlerFunc
	containerInfo             http.HandlerFunc
}

// mountModelAdminGPURoutes mounts GPU observation under the inference root.
// Callers must already mount ModelAdminAuthGuard (and PolicyAcceptanceGuard).
func mountModelAdminGPURoutes(
	r chi.Router,
	bindPrincipal func(http.Handler) http.Handler,
	requirePermission func(string) func(http.Handler) http.Handler,
	handlers modelAdminPermissionHandlers,
) {
	r.Group(func(r chi.Router) {
		r.Use(bindPrincipal)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/gpus", handlers.getGPUs)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/gpus/placement-plan", handlers.getGPUPlacementPlan)
	})
}

// mountModelAdminModelRoutes mounts the A3 model-administration matrix on an
// existing /model subrouter. Do not call Route("/model") here — chi cannot
// Mount the same path twice on one parent (feedback and proxy share /model).
func mountModelAdminModelRoutes(
	r chi.Router,
	bindPrincipal func(http.Handler) http.Handler,
	requirePermission func(string) func(http.Handler) http.Handler,
	requireAnyPermission func(...string) func(http.Handler) http.Handler,
	handlers modelAdminPermissionHandlers,
) {
	r.Group(func(r chi.Router) {
		r.Use(bindPrincipal)
		r.With(requirePermission(accessEntity.PermModelsRegister)).Post("/add", handlers.addModel)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/list", handlers.listModels)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/deployment-audit", handlers.listDeploymentAudit)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/prediction-activation", handlers.getPredictionActivation)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/{ID}/versions", handlers.listVersions)
		r.With(requireAnyPermission(accessEntity.PermModelsDeploy, accessEntity.PermModelsRollback)).Post("/{ID}/versions/{versionID}/deploy", handlers.deployVersion)
		r.With(requirePermission(accessEntity.PermModelsMove)).Post("/{ID}/gpu-placement", handlers.moveGPU)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/{ID}/activations/{activationID}", handlers.getDeploymentActivation)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/{ID}/deployments/{deploymentID}", handlers.getDeployment)
		r.With(requirePermission(accessEntity.PermModelsRead)).Get("/{ID}/deployments/{deploymentID}/events", handlers.streamDeploymentEvents)
		r.With(requireAnyPermission(accessEntity.PermModelsRead, accessEntity.PermModelsDecommission)).Get("/{ID}/decommission/preview", handlers.previewDecommission)
		r.With(requirePermission(accessEntity.PermModelsDecommission)).Post("/{ID}/decommission", handlers.decommissionModel)
		r.With(requirePermission(accessEntity.PermModelsDecommission)).Delete("/{ID}/remove", handlers.removeModel)
		r.With(requirePermission(accessEntity.PermModelsRegister)).Put("/{ID}/update", handlers.updateModel)
		r.Route("/container", func(r chi.Router) {
			r.With(requirePermission(accessEntity.PermModelsLifecycle)).Post("/{containerID}/restart", handlers.restartContainer)
			r.With(requirePermission(accessEntity.PermModelsLifecycle)).Post("/{containerID}/start", handlers.startContainer)
			r.With(requirePermission(accessEntity.PermModelsLifecycle)).Post("/{containerID}/stop", handlers.stopContainer)
			r.With(requirePermission(accessEntity.PermModelsRead)).Get("/{containerID}/info", handlers.containerInfo)
		})
	})
}

// mountModelAdminPermissionRoutes mounts GPU + model admin routes for focused
// permission-matrix tests that do not also mount feedback/proxy under /model.
func mountModelAdminPermissionRoutes(
	r chi.Router,
	bindPrincipal func(http.Handler) http.Handler,
	requirePermission func(string) func(http.Handler) http.Handler,
	requireAnyPermission func(...string) func(http.Handler) http.Handler,
	handlers modelAdminPermissionHandlers,
) {
	mountModelAdminGPURoutes(r, bindPrincipal, requirePermission, handlers)
	r.Route("/model", func(r chi.Router) {
		mountModelAdminModelRoutes(r, bindPrincipal, requirePermission, requireAnyPermission, handlers)
	})
}

type inferenceFeedbackAdminHandlers struct {
	list         http.HandlerFunc
	reportCounts http.HandlerFunc
}

// mountInferenceFeedbackAdminRoutes exposes the tenant-wide feedback list and
// the reports-returned counts to users holding feedback.view (every OWNER and
// ADMIN). The services check the permission again.
func mountInferenceFeedbackAdminRoutes(r chi.Router, canView func(http.Handler) http.Handler, handlers inferenceFeedbackAdminHandlers) {
	r.With(canView).Get("/feedback/list", handlers.list)
	r.With(canView).Get("/feedback/report-counts", handlers.reportCounts)
}

type chatFeedbackHandlers struct {
	submit http.HandlerFunc
	remove http.HandlerFunc
}

// mountChatFeedbackRoutes lets a clinician rate a chat answer (PACS-448); the
// chat backend checks the conversation is theirs.
func mountChatFeedbackRoutes(r chi.Router, vote func(http.Handler) http.Handler, handlers chatFeedbackHandlers) {
	r.With(vote).Put("/threads/{threadID}/messages/{messageID}/feedback", handlers.submit)
	r.With(vote).Delete("/threads/{threadID}/messages/{messageID}/feedback", handlers.remove)
}

type chatFeedbackAdminHandlers struct {
	list   http.HandlerFunc
	counts http.HandlerFunc
	get    http.HandlerFunc
}

// mountChatFeedbackAdminRoutes exposes the workspace's chat answer votes to
// users holding feedback.view, apart from the model-prediction feedback.
func mountChatFeedbackAdminRoutes(r chi.Router, canView func(http.Handler) http.Handler, handlers chatFeedbackAdminHandlers) {
	r.With(canView).Get("/feedback/list", handlers.list)
	r.With(canView).Get("/feedback/counts", handlers.counts)
	r.With(canView).Get("/feedback/{feedbackID}", handlers.get)
}

type iamHandoffHandlers struct {
	exchange http.HandlerFunc
	link     http.HandlerFunc
}

// mountIAMHandoffRoutes exposes the sign-in handoff (CA-268): exchanging a
// one-time code is public, linking an account needs a PACS-AI session.
func mountIAMHandoffRoutes(r chi.Router, authenticate func(http.Handler) http.Handler, handlers iamHandoffHandlers) {
	r.Post("/handoff/exchange", handlers.exchange)
	r.With(authenticate).Post("/handoff/link", handlers.link)
}

type userViewerTourHandlers struct {
	get      http.HandlerFunc
	complete http.HandlerFunc
	reset    http.HandlerFunc
}

// mountUserViewerTourRoutes exposes the viewer onboarding tour state. The
// routes carry no user id: handlers act on the user stored in the
// authenticated request context, so callers must mount them behind
// TokenSessionAuthGuard.
func mountUserViewerTourRoutes(r chi.Router, handlers userViewerTourHandlers) {
	r.Get("/viewer-tour", handlers.get)
	r.Put("/viewer-tour/complete", handlers.complete)
	r.Post("/viewer-tour/reset", handlers.reset)
}

// mountInferenceWorklistRoutes keeps authentication and policy acceptance
// structurally attached to every tenant-scoped route; running a model needs
// models.use and reprocessing needs processing.manage plus access to every
// model, since a reprocess dispatches all of the study's ingestion models.
func mountInferenceWorklistRoutes(
	r chi.Router,
	authenticate func(http.Handler) http.Handler,
	acceptPolicy func(http.Handler) http.Handler,
	useModels func(http.Handler) http.Handler,
	manageProcessing func(http.Handler) http.Handler,
	allModels func(http.Handler) http.Handler,
	handlers inferenceWorklistHandlers,
) {
	r.Group(func(r chi.Router) {
		r.Use(authenticate)
		r.Use(acceptPolicy)
		r.Get("/worklist/status", handlers.getStatuses)
		r.Get("/worklist/events", handlers.streamEvents)
		r.Get("/worklist/studies/{studyInstanceUID}/runs", handlers.getRunHistory)
		r.Get("/processing/runs/{runId}", handlers.getRunDetail)
		r.Get("/processing/runs/{runId}/executions/{executionId}/result", handlers.getExecutionResult)
		r.Get("/worklist/studies/{studyInstanceUID}/latest-results", handlers.getLatestResults)
		r.Get("/processing/runs/{runId}/executions/{executionId}/report", handlers.getExecutionReport)
		r.Get("/worklist/studies/{studyInstanceUID}/jobs/{studyServiceJobId}/report", handlers.getStudyJobReport)
		r.Get("/worklist/studies/{studyInstanceUID}/jobs/{studyServiceJobId}/result", handlers.getStudyJobResult)
		r.With(useModels).Post("/worklist/studies/{studyInstanceUID}/models/{modelId}/run", handlers.runStudyModel)
		r.With(useModels).Post("/worklist/studies/{studyInstanceUID}/models/{modelId}/derive-inputs", handlers.deriveInputs)
		r.Get("/worklist/studies/{studyInstanceUID}/media", handlers.getStudyMedia)
		r.Get("/media/{mediaId}", handlers.getStudyMediaFile)
		r.Post("/processing/runs/{runId}/cancel", handlers.cancelRun)
		r.Get("/worklist/run-labels", handlers.getRunLabelCatalog)
		r.Get("/worklist/studies/{studyInstanceUID}/jobs/{studyServiceJobId}/labels", handlers.getRunLabels)
		r.With(useModels).Post("/worklist/studies/{studyInstanceUID}/jobs/{studyServiceJobId}/labels", handlers.addRunLabel)
		r.With(useModels).Delete("/worklist/studies/{studyInstanceUID}/jobs/{studyServiceJobId}/labels", handlers.removeRunLabel)

		r.Group(func(r chi.Router) {
			r.Use(manageProcessing)
			r.Use(allModels)
			r.Post("/worklist/studies/reprocess-batch", handlers.reprocessStudies)
			r.Post("/worklist/studies/{studyInstanceUID}/reprocess", handlers.reprocessStudy)
		})
	})
}

type inferencePredictionsHandlers struct {
	list    http.HandlerFunc
	history http.HandlerFunc
	export  http.HandlerFunc
}

// mountInferencePredictionsRoutes exposes the AI Predictions page to every
// authenticated tenant user who accepted the policies. The "all" view is
// limited to workspace administrators by the service, which reads the role
// from the authenticated request context; "mine" always means that user.
func mountInferencePredictionsRoutes(
	r chi.Router,
	authenticate func(http.Handler) http.Handler,
	acceptPolicy func(http.Handler) http.Handler,
	handlers inferencePredictionsHandlers,
) {
	r.Group(func(r chi.Router) {
		r.Use(authenticate)
		r.Use(acceptPolicy)
		r.Get("/predictions", handlers.list)
		r.Get("/predictions/export.csv", handlers.export)
		r.Get("/predictions/{studyInstanceUID}/history", handlers.history)
	})
}

type userMemberGuards struct {
	invite       func(http.Handler) http.Handler
	manage       func(http.Handler) http.Handler
	ownerOrAdmin func(http.Handler) http.Handler
}

type userMemberHandlers struct {
	add, invite, resendInvite, listInvites, removeInvite http.HandlerFunc
	listUsers, policyStatus, update, suspend, reactivate http.HandlerFunc
	remove                                               http.HandlerFunc
	myAccess, listRoles, createRole, updateRole          http.HandlerFunc
	deleteRole, assignRole, accessSettings               http.HandlerFunc
}

// mountUserMemberRoutes exposes member and role management. Invitations need
// members.invite, member administration needs members.manage, and custom
// roles can be created, changed or assigned only by OWNER and ADMIN. Mount
// behind TokenSessionAuthGuard.
func mountUserMemberRoutes(r chi.Router, guards userMemberGuards, handlers userMemberHandlers) {
	r.Get("/me/access", handlers.myAccess)

	r.Group(func(r chi.Router) {
		r.Use(guards.invite)
		r.Post("/add", handlers.add)
		r.Post("/invite", handlers.invite)
		r.Post("/invite/resend", handlers.resendInvite)
		r.Get("/invites", handlers.listInvites)
		r.Delete("/invite/{ID}/remove", handlers.removeInvite)
	})

	r.Group(func(r chi.Router) {
		r.Use(guards.manage)
		r.Get("/all", handlers.listUsers)
		r.Get("/roles", handlers.listRoles)
		r.Get("/{ID}/policies/status", handlers.policyStatus)
		r.Put("/update", handlers.update)
		r.Post("/{ID}/suspend", handlers.suspend)
		r.Post("/{ID}/reactivate", handlers.reactivate)
		r.Delete("/{ID}/remove", handlers.remove)
	})

	r.Group(func(r chi.Router) {
		r.Use(guards.ownerOrAdmin)
		r.Post("/roles", handlers.createRole)
		r.Put("/roles/{roleID}", handlers.updateRole)
		r.Delete("/roles/{roleID}", handlers.deleteRole)
		r.Put("/{ID}/custom-role", handlers.assignRole)
		if handlers.accessSettings != nil {
			r.Put("/access-settings", handlers.accessSettings)
		}
	})
}

var (
	m          *router
	routerOnce sync.Once
)

// InitRouter initializes main routes
func (router *router) InitRouter() *chi.Mux {
	// DI assignment
	dockerInferenceProxy := interfaces.ServiceContainer().RegisterDockerInferenceProxy()
	elasticsearchCommandController := interfaces.ServiceContainer().RegisterElasticsearchRESTCommandController()
	elasticsearchQueryController := interfaces.ServiceContainer().RegisterElasticsearchRESTQueryController()
	iamMiddleware := interfaces.ServiceContainer().RegisterIAMRESTMiddleware()
	iamCommandController := interfaces.ServiceContainer().RegisterIAMRESTCommandController()
	iamHandoffController := interfaces.ServiceContainer().RegisterIAMHandoffController()
	medLogIntakeHandler := interfaces.MedLogIntakeHandler()
	inferenceCommandController := interfaces.ServiceContainer().RegisterInferenceRESTCommandController()
	inferenceQueryController := interfaces.ServiceContainer().RegisterInferenceRESTQueryController()
	inferencePredictionsController := interfaces.ServiceContainer().RegisterInferenceRESTPredictionsController()
	deploymentAuditController := interfaces.ServiceContainer().RegisterDeploymentAuditController()
	predictionActivationController := interfaces.ServiceContainer().RegisterPredictionActivationController()
	leadCommandController := interfaces.ServiceContainer().RegisterLeadRESTCommandController()
	orchestratorController := interfaces.ServiceContainer().RegisterOrchestratorRESTController()
	orthancProxy := interfaces.ServiceContainer().RegisterOrthancProxy()
	orthancCommandController := interfaces.ServiceContainer().RegisterOrthancRESTCommandController()
	orthancQueryController := interfaces.ServiceContainer().RegisterOrthancRESTQueryController()
	tenantCommandController := interfaces.ServiceContainer().RegisterTenantRESTCommandController()
	tenantQueryController := interfaces.ServiceContainer().RegisterTenantRESTQueryController()
	userCommandController := interfaces.ServiceContainer().RegisterUserRESTCommandController()
	userQueryController := interfaces.ServiceContainer().RegisterUserRESTQueryController()
	accessController := interfaces.ServiceContainer().RegisterAccessRESTController()
	orthancUploadController := interfaces.ServiceContainer().RegisterOrthancUploadController()

	// create router
	r := chi.NewRouter()

	// global and recommended middlewares
	r.Use(middleware.RequestID)
	// Capture the real socket peer before RealIP rewrites RemoteAddr from headers.
	r.Use(peeraddr.Capture)
	r.Use(middleware.RealIP)
	// Access log without patient identifiers: UIDs hashed, PatientID and the like removed.
	r.Use(logredact.AccessLogger())
	r.Use(cors.Init().Handler)
	r.Use(middleware.Recoverer)

	// default route
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		response := viewmodels.HTTPResponseVM{
			Status:  http.StatusOK,
			Success: true,
			Message: "alive",
			Data: map[string]interface{}{
				"version": "v1.0.0",
			},
		}

		response.JSON(w)
	})

	// docs routes
	mountDocsRoutes(r, os.Getenv("OPENAPI_DOCS_PASSWORD"))

	// API routes
	r.Group(func(r chi.Router) {
		r.Route("/internal/v1/inference", func(r chi.Router) {
			r.Use(requestbody.WithReadDeadline(time.Duration(requestbody.PositiveInt64FromEnvironment(
				"INTERNAL_INFERENCE_READ_TIMEOUT_SECONDS",
				int64(requestbody.DefaultDICOMWebReadTimeout/time.Second),
			)) * time.Second))
			r.Use(requestbody.LimitWithScope(requestbody.PositiveInt64FromEnvironment(
				"INTERNAL_INFERENCE_PREDICT_MAX_REQUEST_BODY_BYTES",
				requestbody.DefaultInternalInferenceMaxBytes,
			), "internal_inference"))
			r.Post("/predict", inferenceCommandController.PredictPreparedInferenceModel)
			r.Get("/deployments", inferenceCommandController.GetActiveDeployments)
			r.Get("/metadata", inferenceCommandController.GetDeploymentMetadata)
		})

		r.Route("/v1", func(r chi.Router) {
			r.Use(requestbody.Limit(requestbody.PositiveInt64FromEnvironment(
				"API_MAX_REQUEST_BODY_BYTES",
				requestbody.DefaultAPIMaxBytes,
			)))

			// elasticsearch module
			r.Route("/ecs", func(r chi.Router) {
				// superuser only
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.FirebaseSuperUserGuard)

					r.Patch("/kibana/indices/sync", elasticsearchCommandController.SyncKibanaIndices)
				})

				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.TokenSessionAuthGuard)
					r.Use(iamMiddleware.RequirePermission(accessEntity.PermLogsView))

					r.Get("/logs", elasticsearchQueryController.SearchDocumentLogs)
				})
			})

			// iam module
			r.Route("/iam", func(r chi.Router) {
				r.Post("/login", iamCommandController.LoginTenantUser)
				r.Post("/forgot-password", iamCommandController.ForgotTenantUserPassword)
				r.Post("/verify-email", iamCommandController.VerifyTenantUserEmail)
				mountIAMHandoffRoutes(r, iamMiddleware.TokenSessionAuthGuard, iamHandoffHandlers{
					exchange: iamHandoffController.ExchangeHandoff,
					link:     iamHandoffController.CompleteHandoffLink,
				})
			})

			// inference module
			r.Route("/inference", func(r chi.Router) {
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.FirebaseSuperUserGuard)
					r.Post("/model/versions/publish", inferenceCommandController.PublishInferenceModelVersion)
				})
				modelAdminHandlers := modelAdminPermissionHandlers{
					getGPUs:                inferenceCommandController.GetGPUs,
					getGPUPlacementPlan:    inferenceCommandController.GetGPUPlacementPlan,
					addModel:               inferenceCommandController.AddInferenceModel,
					listModels:             inferenceQueryController.GetInferenceModels,
					listVersions:           inferenceQueryController.GetInferenceModelVersions,
					listDeploymentAudit:     deploymentAuditController.ListDeploymentAudit,
					getPredictionActivation: predictionActivationController.GetPredictionActivation,
					getDeploymentActivation: predictionActivationController.GetDeploymentActivation,
					deployVersion:           inferenceCommandController.DeployInferenceModelVersion,
					moveGPU:                inferenceCommandController.MoveInferenceModelGPU,
					getDeployment:          inferenceCommandController.GetInferenceModelDeploymentOperation,
					streamDeploymentEvents: inferenceCommandController.StreamInferenceModelDeploymentEvents,
					previewDecommission:    inferenceCommandController.PreviewInferenceModelDecommission,
					decommissionModel:      inferenceCommandController.DecommissionInferenceModel,
					removeModel:            inferenceCommandController.RemoveInferenceModel,
					updateModel:            inferenceCommandController.UpdateInferenceModel,
					restartContainer:       inferenceCommandController.RestartInferenceModelContainer,
					startContainer:         inferenceCommandController.StartInferenceModelContainer,
					stopContainer:          inferenceCommandController.StopInferenceModelContainer,
					containerInfo:          inferenceQueryController.GetContainerInfo,
				}

				// Session-only clinician and admin surfaces. Machine tokens
				// must not reach quota, onboarding, chat, ingestion, feedback,
				// or prediction proxy endpoints.
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.TokenSessionAuthGuard)
					r.Use(iamMiddleware.PolicyAcceptanceGuard)
					r.Get("/quota", inferenceQueryController.GetInferenceQuota)
					r.Post("/onboarding-model-questionnaire-answers/add", inferenceCommandController.AddOnboardingModelQuestionnaireAnswers)
					r.Get("/onboarding-model-questionnaire-answers", inferenceQueryController.GetOnboardingModelQuestionnaireAnswers)
					r.Route("/chat", func(r chi.Router) {
						mountChatFeedbackAdminRoutes(r, iamMiddleware.RequirePermission(accessEntity.PermFeedbackView), chatFeedbackAdminHandlers{
							list:   orchestratorController.ListChatFeedback,
							counts: orchestratorController.CountChatFeedback,
							get:    orchestratorController.GetChatFeedback,
						})
					})

					// inference ingestion jobs
					r.Route("/ingestion", func(r chi.Router) {
						r.Group(func(r chi.Router) {
							r.Use(iamMiddleware.RequirePermission(accessEntity.PermProcessingManage))
							r.Use(iamMiddleware.RequireAllModels)
							r.Post("/job/create", inferenceCommandController.CreateInferenceIngestionJob)
							r.Post("/job/{ID}/start", inferenceCommandController.StartInferenceIngestionJob)
							r.Post("/job/{ID}/stop", inferenceCommandController.StopInferenceInferenceJob)
							r.Post("/jobs/import", inferenceCommandController.ImportInferenceIngestionJobsCSVFile)
							r.Get("/jobs", inferenceQueryController.GetInferenceIngestionJobs)
							r.Get("/candidates", inferenceQueryController.GetInferenceIngestionCandidates)
							r.Get("/retrieval-failures", inferenceQueryController.GetInferenceIngestionRetrievalFailures)
							r.Get("/job/{ID}/candidates", inferenceQueryController.GetInferenceIngestionJobCandidates)
							r.Get("/job/{ID}/study/{studyInstanceUID}", inferenceQueryController.GetInferenceIngestionCandidateByStudyUID)
							r.Put("/job/{ID}/update", inferenceCommandController.UpdateInferenceIngestionJob)
							r.Post("/job/{ID}/upgrade", inferenceCommandController.UpgradeInferenceIngestionJob)
							r.Delete("/job/{ID}/remove", inferenceCommandController.RemoveInferenceIngestionJob)
						})
					})
				})

				// A3 model administration: session or per-site machine/delegated
				// credentials. models.manage still satisfies the pre-A3 set.
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.ModelAdminAuthGuard)
					r.Use(iamMiddleware.PolicyAcceptanceGuard)
					mountModelAdminGPURoutes(
						r,
						iamMiddleware.BindSessionPrincipal,
						iamMiddleware.RequirePermission,
						modelAdminHandlers,
					)
				})

				// One /model tree only — chi cannot Mount the same path twice.
				r.Route("/model", func(r chi.Router) {
					r.Group(func(r chi.Router) {
						r.Use(iamMiddleware.ModelAdminAuthGuard)
						r.Use(iamMiddleware.PolicyAcceptanceGuard)
						mountModelAdminModelRoutes(
							r,
							iamMiddleware.BindSessionPrincipal,
							iamMiddleware.RequirePermission,
							iamMiddleware.RequireAnyPermission,
							modelAdminHandlers,
						)
					})
					r.Group(func(r chi.Router) {
						r.Use(iamMiddleware.TokenSessionAuthGuard)
						r.Use(iamMiddleware.PolicyAcceptanceGuard)
						mountInferenceFeedbackRoutes(r, iamMiddleware.RequirePermission(accessEntity.PermFeedbackVote), inferenceFeedbackHandlers{
							get:    inferenceQueryController.GetModelFeedbackByModelID,
							update: inferenceCommandController.UpdateModelFeedback,
							remove: inferenceCommandController.RemoveModelFeedback,
						})
						mountInferenceFeedbackAdminRoutes(r, iamMiddleware.RequirePermission(accessEntity.PermFeedbackView), inferenceFeedbackAdminHandlers{
							list:         inferenceQueryController.ListModelFeedback,
							reportCounts: inferencePredictionsController.ListFeedbackReportCounts,
						})
						r.Route("/proxy", func(r chi.Router) {
							r.With(iamMiddleware.RequirePermission(accessEntity.PermModelsUse)).Post("/container/{containerID}/predict", inferenceCommandController.PredictInferenceModel)
							r.Get("/container/{containerID}/info", inferenceQueryController.GetInferenceModelInfo)
							r.Get("/container/{containerID}/facts", inferenceQueryController.GetInferenceModelFacts)
							r.Get("/available", inferenceQueryController.GetInferenceAvailableModels)
							r.With(iamMiddleware.RequirePermission(accessEntity.PermModelsUse)).Post("/{ID}/wake", inferenceCommandController.WakeInferenceModel)
						})
					})
				})

				mountInferenceWorklistRoutes(
					r,
					iamMiddleware.TokenSessionAuthGuard,
					iamMiddleware.PolicyAcceptanceGuard,
					iamMiddleware.RequirePermission(accessEntity.PermModelsUse),
					iamMiddleware.RequirePermission(accessEntity.PermProcessingManage),
					iamMiddleware.RequireAllModels,
					inferenceWorklistHandlers{
						getStatuses:        inferenceQueryController.GetWorklistStudyStatuses,
						streamEvents:       inferenceQueryController.StreamWorklistEvents,
						getRunHistory:      inferenceQueryController.GetStudyProcessingRunHistory,
						getRunDetail:       inferenceQueryController.GetProcessingRunDetail,
						getExecutionResult: inferenceQueryController.GetProcessingRunExecutionResult,
						reprocessStudy:     inferenceCommandController.ReprocessStudy,
						reprocessStudies:   inferenceCommandController.ReprocessStudies,
						getLatestResults:   inferenceQueryController.GetStudyLatestModelResults,
						getExecutionReport: inferenceQueryController.GetProcessingRunExecutionReport,
						getStudyJobReport:  inferenceQueryController.GetStudyJobReport,
						getStudyJobResult:  inferenceQueryController.GetStudyJobResult,
						runStudyModel:      inferenceCommandController.RunStudyModel,
						deriveInputs:       inferenceCommandController.DeriveUpstreamInputs,
						getStudyMedia:      inferenceQueryController.GetStudyMedia,
						getStudyMediaFile:  inferenceQueryController.GetStudyMediaFile,
						cancelRun:          inferenceCommandController.CancelProcessingRun,
						getRunLabels:       inferenceQueryController.GetStudyRunLabels,
						addRunLabel:        inferenceQueryController.AddStudyRunLabel,
						removeRunLabel:     inferenceQueryController.RemoveStudyRunLabel,
						getRunLabelCatalog: inferenceQueryController.GetRunLabelCatalog,
					},
				)

				mountInferencePredictionsRoutes(
					r,
					iamMiddleware.TokenSessionAuthGuard,
					iamMiddleware.PolicyAcceptanceGuard,
					inferencePredictionsHandlers{
						list:    inferencePredictionsController.ListPredictions,
						history: inferencePredictionsController.GetPredictionModelHistory,
						export:  inferencePredictionsController.ExportPredictions,
					},
				)
			})

			r.Route("/internal", func(r chi.Router) {
				// Sign-in handoff minted by CardioAgent's backend (service token,
				// internal network only).
				r.Post("/auth/handoff", iamHandoffController.MintHandoff)
				// AI usage events from cardio-agent and study-service (service
				// tokens in MEDLOG_SERVICE_TOKENS; internal network only).
				r.Method(http.MethodPost, "/medlog/events", medLogIntakeHandler)
				r.Route("/inference", func(r chi.Router) {
					r.Post("/ingestion/candidates/{candidate_id}/processing", inferenceCommandController.StudyServiceProcessingCallback)
				})
			})

			// lead module
			r.Route("/lead", func(r chi.Router) {
				r.Post("/contact-form", leadCommandController.AddContactForm)
				r.Post("/subscribe", leadCommandController.Subscribe)
			})

			// orchestrator module
			r.Route("/orchestrator", func(r chi.Router) {
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.TokenSessionAuthGuard)
					r.Use(iamMiddleware.PolicyAcceptanceGuard)

					// Thread management
					r.Post("/threads", orchestratorController.CreateThread)
					r.Get("/threads/{threadID}", orchestratorController.GetThread)

					// Chat history per study: the caller's own threads only
					r.Get("/threads", orchestratorController.ListChatThreads)
					r.Get("/threads/{threadID}/messages", orchestratorController.GetChatThreadMessages)

					// Message and payload management
					r.Post("/threads/{threadID}/chat", orchestratorController.CreateMessage)
					r.Get("/threads/{threadID}/chat/progress", orchestratorController.GetChatProgress)
					// Default answer language of the chat (the viewer's language when none is chosen)
					r.Get("/settings", orchestratorController.GetChatSettings)
					r.Post("/threads/{threadID}/dicom", orchestratorController.UploadDicomPayload)

					// Thumbs up/down on chat answers
					mountChatFeedbackRoutes(r, iamMiddleware.RequirePermission(accessEntity.PermFeedbackVote), chatFeedbackHandlers{
						submit: orchestratorController.SubmitChatFeedback,
						remove: orchestratorController.RemoveChatFeedback,
					})
				})
			})

			// orthanc module
			r.Route("/orthanc", func(r chi.Router) {
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.TokenSessionAuthGuard)
					r.Use(iamMiddleware.PolicyAcceptanceGuard)

					r.Post("/modality/studies", orthancQueryController.FindModalityStudies)
					r.Post("/modality/retrieve", orthancCommandController.RetrieveModalityStudy)
					r.With(iamMiddleware.RequirePermission(accessEntity.PermProcessingManage), iamMiddleware.RequireAllModels).Post("/modality/{modalityID}/study/{studyInstanceUID}/series/store", orthancCommandController.StoreStudyCustomSeries)
					r.Get("/jobs", orthancQueryController.GetJobsInfo)
					r.Get("/modalities/list", orthancQueryController.ListDICOMModalities)
					r.Get("/modality/{modalityID}/linked/storage/enabled", orthancQueryController.GetLinkedDICOMModalityWithEnabledCStore)
					r.Get("/sop-instance/{sopInstanceUID}/find", orthancQueryController.FindLocalSOPInstance)

					// admin or owner only
					r.Group(func(r chi.Router) {
						r.Use(iamMiddleware.RequirePermission(accessEntity.PermDicomManage))

						r.Post("/modality/{modalityID}/echo", orthancCommandController.TriggerDICOMEchoSCU)
						r.Put("/modality/{modalityID}/update", orthancCommandController.UpdateDICOMModality)
						r.Delete("/modality/{modalityID}/remove", orthancCommandController.RemoveDICOMModality)
					})
				})
			})

			// studies uploaded through DICOMweb STOW-RS: the caller's, or the
			// tenant's with uploads.view_all (checked by the handler)
			r.With(iamMiddleware.TokenSessionAuthGuard, iamMiddleware.PolicyAcceptanceGuard).Get("/uploads", orthancUploadController.ListUploads)
			// exam type of an uploaded study (owner, or uploads.view_all; checked by the handler)
			r.With(iamMiddleware.TokenSessionAuthGuard, iamMiddleware.PolicyAcceptanceGuard).Put("/uploads/{studyInstanceUID}/modality", orthancUploadController.ChangeUploadModality)

			// tenant module
			r.Route("/tenant", func(r chi.Router) {
				r.Get("/public", tenantQueryController.GetPublicTenantByID)

				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.TokenSessionAuthGuard)

					r.Post("/onboarding-questionnaire-answers/add", tenantCommandController.AddOnboardingQuestionnaireAnswers)
					r.Get("/onboarding-questionnaire-answers", tenantQueryController.GetOnboardingQuestionnaireAnswers)
					r.Get("/", tenantQueryController.GetTenantByID)
					r.With(iamMiddleware.RequirePermission(accessEntity.PermWorkspaceManage)).Put("/onboarding-consent/config/update", tenantCommandController.UpdateOnboardingConsentConfig)
					r.With(iamMiddleware.RequirePermission(accessEntity.PermWorkspaceManage)).Put("/onboarding-registration/config/update", tenantCommandController.UpdateOnboardingRegistrationConfig)
				})
			})

			// user module
			r.Route("/user", func(r chi.Router) {
				r.Post("/register", userCommandController.RegisterTenantUser)
				r.Get("/specialties", userQueryController.GetDoctorSpecialties)
				r.Get("/policies/registration", userQueryController.GetRegistrationPolicies)

				// superuser only
				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.FirebaseSuperUserGuard)

					r.Post("/owner/add", userCommandController.CreateTenantOwner)
				})

				r.Group(func(r chi.Router) {
					r.Use(iamMiddleware.TokenSessionAuthGuard)

					r.Get("/policies/status", userQueryController.GetCurrentUserPolicyStatus)
					r.Post("/policies/accept", userCommandController.AcceptPolicies)
					r.Post("/tutorial/reset", userCommandController.ResetTutorial)
					r.Get("/me", userQueryController.GetCurrentTenantUser)
					r.Get("/metadata", userQueryController.GetUserMetadata)
					r.Put("/password/update", userCommandController.UpdateTenantUserPassword)
					r.Put("/metadata/update", userCommandController.UpdateUserMetadata)
					mountUserViewerTourRoutes(r, userViewerTourHandlers{
						get:      userQueryController.GetUserViewerTour,
						complete: userCommandController.CompleteUserViewerTour,
						reset:    userCommandController.ResetUserViewerTour,
					})

					mountUserMemberRoutes(r, userMemberGuards{
						invite:       iamMiddleware.RequirePermission(accessEntity.PermMembersInvite),
						manage:       iamMiddleware.RequirePermission(accessEntity.PermMembersManage),
						ownerOrAdmin: iamMiddleware.RBACOwnerOrAdminGuard,
					}, userMemberHandlers{
						add:            userCommandController.CreateTenantUser,
						invite:         userCommandController.SendTenantEmailInvite,
						resendInvite:   userCommandController.ResendTenantEmailInvite,
						listInvites:    userQueryController.GetTenantUserEmailInvites,
						removeInvite:   userCommandController.RemoveTenantUserEmailInvite,
						listUsers:      userQueryController.GetTenantUsers,
						policyStatus:   userQueryController.GetTenantUserPolicyStatus,
						update:         userCommandController.UpdateTenantUser,
						suspend:        userCommandController.SuspendTenantUser,
						reactivate:     userCommandController.ReactivateTenantUser,
						remove:         userCommandController.DeleteTenantUser,
						myAccess:       accessController.GetMyAccess,
						listRoles:      accessController.ListRoles,
						createRole:     accessController.CreateRole,
						updateRole:     accessController.UpdateRole,
						deleteRole:     accessController.DeleteRole,
						assignRole:     accessController.AssignCustomRole,
						accessSettings: accessController.UpdateAccessSettings,
					})
				})
			})
		})

		// proxy routes
		r.Route("/proxy", func(r chi.Router) {
			r.Handle("/docker-inference/{containerName}/{viewerToken}/app/viewer/*", dockerInferenceProxy.AppViewerProxy())

			// protected routes
			r.Group(func(r chi.Router) {
				r.Use(iamMiddleware.TokenSessionOrthancProxyAuthGuard)
				r.Use(iamMiddleware.PolicyAcceptanceGuard)

				dicomWebProxy := requestbody.LimitWithScope(requestbody.PositiveInt64FromEnvironment(
					"DICOMWEB_MAX_REQUEST_BODY_BYTES",
					requestbody.DefaultDICOMWebMaxBytes,
				), "dicomweb")(orthancProxy.DICOMWebProxy())
				dicomWebReadTimeout := time.Duration(requestbody.PositiveInt64FromEnvironment(
					"DICOMWEB_READ_TIMEOUT_SECONDS",
					int64(requestbody.DefaultDICOMWebReadTimeout/time.Second),
				)) * time.Second
				r.Handle("/orthanc/dicom-web/*", requestbody.WithReadDeadline(dicomWebReadTimeout)(dicomWebProxy))
			})
		})
	})

	return r
}

// mountDocsRoutes serves /docs and /debug/vars behind basic auth. chi's
// BasicAuth accepts an empty password when the configured one is empty, so a
// blank password leaves the routes unmounted instead of open.
func mountDocsRoutes(r chi.Router, password string) {
	if strings.TrimSpace(password) == "" {
		log.Printf("[SERVER] OPENAPI_DOCS_PASSWORD is not set; /docs and /debug/vars are disabled")
		return
	}

	r.Group(func(r chi.Router) {
		r.Use(middleware.BasicAuth(os.Getenv("API_NAME"), map[string]string{
			"sudo": password,
		}))

		workDir, _ := os.Getwd()
		docsDir := http.Dir(filepath.Join(workDir, "docs"))
		FileServer(r, "/docs", docsDir)
		r.Handle("/debug/vars", expvar.Handler())

		// orthanc openapi
		orthancDocsDir := http.Dir(filepath.Join(workDir, "docs", "orthanc"))
		FileServer(r, "/docs/orthanc", orthancDocsDir)
	})
}

// FileServer conveniently sets up a http.FileServer handler to serve
// static files from a http.FileSystem.
func FileServer(r chi.Router, path string, root http.FileSystem) {
	if strings.ContainsAny(path, "{}*") {
		panic("FileServer does not permit any URL parameters.")
	}

	if path != "/" && path[len(path)-1] != '/' {
		r.Get(path, http.RedirectHandler(path+"/", 301).ServeHTTP)
		path += "/"
	}
	path += "*"

	r.Get(path, func(w http.ResponseWriter, r *http.Request) {
		rctx := chi.RouteContext(r.Context())
		pathPrefix := strings.TrimSuffix(rctx.RoutePattern(), "/*")
		fs := http.StripPrefix(pathPrefix, http.FileServer(root))
		fs.ServeHTTP(w, r)
	})
}

func (router *router) Serve(port int) {
	log.Printf("[SERVER] REST server running on :%d", port)
	server := newHTTPServer(port, router.InitRouter())
	shutdown := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		close(shutdown)
	}()
	if err := serveHTTPWithShutdown(server, shutdown, 15*time.Second, interfaces.StopBackgroundServices); err != nil {
		log.Fatalf("[SERVER] REST server failed %v", err)
	}
}

// serveHTTPWithShutdown serves until shutdown is signaled, then waits for
// onShutdown and server.Shutdown (or their timeout) before returning. Callers
// must treat http.ErrServerClosed as success when shutdown was requested.
func serveHTTPWithShutdown(
	server *http.Server,
	shutdown <-chan struct{},
	shutdownTimeout time.Duration,
	onShutdown func(),
) error {
	return serveHTTPWithShutdownFn(server.ListenAndServe, server, shutdown, shutdownTimeout, onShutdown)
}

// serveHTTPWithShutdownFn is the testable core of Serve: it runs serveFn
// (typically ListenAndServe or Serve on a listener). When shutdown is signaled
// it waits for onShutdown + server.Shutdown. Bind/startup failures return
// immediately without waiting for a signal that will never arrive.
func serveHTTPWithShutdownFn(
	serveFn func() error,
	server *http.Server,
	shutdown <-chan struct{},
	shutdownTimeout time.Duration,
	onShutdown func(),
) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- serveFn() }()

	select {
	case err := <-serveErr:
		// ListenAndServe failed or returned without a shutdown request
		// (e.g. bind error). Fail fast; do not wait on the signal channel.
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	case <-shutdown:
		if onShutdown != nil {
			onShutdown()
		}
		if shutdownTimeout <= 0 {
			shutdownTimeout = 15 * time.Second
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("[SERVER] REST shutdown incomplete: %v", err)
		}
		err := <-serveErr
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}
}

const (
	defaultReadHeaderTimeout = 10 * time.Second
	defaultReadTimeout       = 30 * time.Second
	defaultIdleTimeout       = 2 * time.Minute
)

func newHTTPServer(port int, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           handler,
		ReadHeaderTimeout: configuredServerDuration("HTTP_SERVER_READ_HEADER_TIMEOUT_SECONDS", defaultReadHeaderTimeout),
		ReadTimeout:       configuredServerDuration("HTTP_SERVER_READ_TIMEOUT_SECONDS", defaultReadTimeout),
		IdleTimeout:       configuredServerDuration("HTTP_SERVER_IDLE_TIMEOUT_SECONDS", defaultIdleTimeout),
		// Streaming worklist events intentionally prevent a server-wide
		// WriteTimeout. Nginx and non-streaming upstream calls remain bounded.
		WriteTimeout: 0,
	}
}

func configuredServerDuration(name string, fallback time.Duration) time.Duration {
	seconds, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(name)), 10, 64)
	if err != nil || seconds <= 0 {
		return fallback
	}
	return time.Duration(seconds) * time.Second
}

func registerHandlers() {}

// ChiRouter export instantiated chi router once
func ChiRouter() ChiRouterInterface {
	if m == nil {
		routerOnce.Do(func() {
			// register http handlers
			registerHandlers()

			m = &router{}
		})
	}
	return m
}
