package errors

const (
	// DatabaseError is the code for any database changes errors
	DatabaseError string = "DATABASE_ERROR"
	// DuplicateRecord is the code for duplicate records
	DuplicateRecord string = "DUPLICATE_RECORD"
	// ForbiddenAccess is the code for accessing forbidden resources
	ForbiddenAccess string = "FORBIDDEN_ACCESS"
	// HystrixTimeout is the code for hystrix timeouts
	HystrixTimeout string = "HYSTRIX_TIMEOUT"
	// InvalidRequestPayload is the code for binding errors
	InvalidRequestPayload string = "INVALID_REQUEST_PAYLOAD"
	// InvalidPayload is the code for payload not satisfying requirements
	InvalidPayload string = "INVALID_PAYLOAD"
	// MaximumLimitReached is the code when the max limit is reached
	MaximumLimitReached string = "MAX_LIMIT_REACHED"
	// MissingAPIEndpoint is the code for 404 API endpoints
	MissingAPIEndpoint string = "MISSING_API_ENDPOINT"
	// MissingConfiguration is the code for configurations not found error
	MissingConfiguration string = "MISSING_CONFIGURATION"
	// MissingRecord is the code for no record found
	MissingRecord string = "MISSING_RECORD"
	// ServerError is the code for server error
	ServerError string = "SERVER_ERROR"
	// ServerMaintenance is the code for server maintenance
	ServerMaintenance string = "SERVER_MAINTENANCE"
	// StorageUploadFailed is the code when storage upload (like to s3) failed
	StorageUploadFailed string = "STORAGE_UPLOAD_FAILED"
	// SystemScriptFailed is the code when scripts failed
	SystemScriptFailed string = "SYSTEM_SCRIPT_FAILED"
	// UnauthorizedAccess is the code for accessing restricted routes
	UnauthorizedAccess string = "UNAUTHORIZED_ACCESS"
	// AccountSuspended is returned when an account is blocked from creating or using sessions.
	AccountSuspended string = "ACCOUNT_SUSPENDED"
	// AccountAccessTransitionInProgress is returned when another account access change holds the per-user lock.
	AccountAccessTransitionInProgress string = "ACCOUNT_ACCESS_TRANSITION_IN_PROGRESS"
	// RegistrationRateLimited is returned when public registration exceeds an anti-abuse limit.
	RegistrationRateLimited string = "REGISTRATION_RATE_LIMITED"
	// LeadRateLimited is returned when public newsletter or contact-form writes exceed an anti-abuse limit.
	LeadRateLimited string = "LEAD_RATE_LIMITED"
	// LoginChallengeRequired tells the client to obtain a fresh login Turnstile token.
	LoginChallengeRequired string = "LOGIN_CHALLENGE_REQUIRED"
	// LoginRateLimited is returned when adaptive login protection reaches a hard limit.
	LoginRateLimited string = "LOGIN_RATE_LIMITED"
	// SessionRevoked is returned when a session cannot be issued because its user was revoked during the sign-in.
	SessionRevoked string = "SESSION_REVOKED"
	// LoginProtectionUnavailable is returned when adaptive login protection cannot make a safe decision.
	LoginProtectionUnavailable string = "LOGIN_PROTECTION_UNAVAILABLE"
	// RequestBodyTooLarge is returned when an HTTP request exceeds its configured body limit.
	RequestBodyTooLarge string = "REQUEST_BODY_TOO_LARGE"
	// RequestInputLimitExceeded is returned when a decoded variable-length field exceeds a safe bound.
	RequestInputLimitExceeded string = "REQUEST_INPUT_LIMIT_EXCEEDED"
	// PolicyAcceptanceRequired is returned when one or more current required policies were omitted.
	PolicyAcceptanceRequired string = "POLICY_ACCEPTANCE_REQUIRED"
	// PolicyVersionStale is returned when a client submits a policy version that is no longer current.
	PolicyVersionStale string = "POLICY_VERSION_STALE"
	// PolicyConfigurationUnavailable fails closed when current policy metadata is invalid.
	PolicyConfigurationUnavailable string = "POLICY_CONFIGURATION_UNAVAILABLE"

	// Firebase-related errors
	FirebaseAuthError            string = "FIREBASE_AUTH_ERROR"
	FirebaseAuthEmailNotVerified string = "FIREBASE_AUTH_EMAIL_NOT_VERIFIED"
	FirestoreError               string = "FIRESTORE_ERROR"

	// AWS-related errors
	SESError string = "SES_ERROR"

	// Orthanc-related errors
	OrthancError string = "ORTHANC_ERROR"

	// Kibana-related errors
	KibanaError           string = "KIBANA_ERROR"
	KibanaDuplicateRecord string = "KIBANA_DUPLICATE_RECORD"

	// Mailchimp-related errors
	MailchimpAPIError string = "MAILCHIMP_API_ERROR"

	// Mailgun-related errors
	MailgunError string = "MAILGUN_ERROR"

	// Inference-related errors
	DICOMParseError      string = "DICOM_PARSE_ERROR"
	DockerError          string = "DOCKER_ERROR"
	DockerInferenceError string = "DOCKER_INFERENCE_ERROR"
	InferenceError       string = "INFERENCE_ERROR"
	// InferenceQuotaExceeded is returned when the user's fixed-window allowance is exhausted.
	InferenceQuotaExceeded string = "INFERENCE_QUOTA_EXCEEDED"
	// InferenceConcurrencyExceeded is returned when the user's active reservation limit is reached.
	InferenceConcurrencyExceeded string = "INFERENCE_CONCURRENCY_EXCEEDED"
	// InferenceQueueLimitExceeded is returned when the user's active queued-run safety cap is reached.
	InferenceQueueLimitExceeded string = "INFERENCE_QUEUE_LIMIT_EXCEEDED"
	// InferenceQuotaUnavailable is returned when quota enforcement cannot make a safe decision.
	InferenceQuotaUnavailable string = "INFERENCE_QUOTA_UNAVAILABLE"
	// InferenceModelInputOutOfRange is returned when the selected series count is outside the model contract.
	InferenceModelInputOutOfRange string = "INFERENCE_MODEL_INPUT_OUT_OF_RANGE"
	// InferenceInputInvalid is returned when inference UIDs or metadata violate bounded input rules.
	InferenceInputInvalid string = "INFERENCE_INPUT_INVALID"
	// InferenceInputTooLarge is returned when the selected series exceed the instance or byte limits of a prediction.
	InferenceInputTooLarge string = "INFERENCE_INPUT_TOO_LARGE"
	// InferenceInputCapacityExceeded is returned when the payloads of running predictions fill the process byte budget.
	InferenceInputCapacityExceeded string = "INFERENCE_INPUT_CAPACITY_EXCEEDED"
	// InferenceModelConfigurationInvalid is returned when a model publishes unsafe upload bounds.
	InferenceModelConfigurationInvalid string = "INFERENCE_MODEL_CONFIGURATION_INVALID"
	// InferenceExecutionResultNotAvailable is returned when an execution is not completed and result-ready.
	InferenceExecutionResultNotAvailable string = "INFERENCE_EXECUTION_RESULT_NOT_AVAILABLE"
	// InferenceExecutionResultInvalid is returned when a completed execution has no valid authoritative JSON result.
	InferenceExecutionResultInvalid string = "INFERENCE_EXECUTION_RESULT_INVALID"
	// InferenceResultServiceUnavailable is returned when authoritative result retrieval is temporarily unavailable.
	InferenceResultServiceUnavailable string = "INFERENCE_RESULT_SERVICE_UNAVAILABLE"
	// ExportPseudonymKeyMissing is returned when a pseudonymised export is
	// asked for and PACS_AI_EXPORT_PSEUDONYM_KEY is not configured.
	ExportPseudonymKeyMissing string = "EXPORT_PSEUDONYM_KEY_MISSING"
	// ExportAuditUnavailable is returned when an export cannot be logged in
	// the AI usage log (MedLog) before it starts.
	ExportAuditUnavailable string = "EXPORT_AUDIT_UNAVAILABLE"
	// CohortAuditUnavailable is returned when a research cohort change
	// cannot be logged in MedLog; the change is rolled back.
	CohortAuditUnavailable string = "COHORT_AUDIT_UNAVAILABLE"
	// InferenceAdmissionTimeout asks callers to retry after managed GPU admission times out.
	InferenceAdmissionTimeout string = "INFERENCE_ADMISSION_TIMEOUT"
	// InferenceAdmissionBlocked asks callers to retry after a deployment transition completes.
	InferenceAdmissionBlocked string = "INFERENCE_ADMISSION_BLOCKED"
	// RunCannotBeChosen rejects the choice of a run without a completed result as the best one.
	RunCannotBeChosen string = "RUN_CANNOT_BE_CHOSEN"
	// RunAlreadyActive rejects a viewer run while the same model is already pending/queued/running for the study.
	RunAlreadyActive string = "RUN_ALREADY_ACTIVE"
	// DispatchUnderWay refuses the claim of an execution another path claimed and has not sent yet.
	DispatchUnderWay string = "DISPATCH_UNDER_WAY"
	// ProcessingRunNotCancellable rejects a cancellation while every remaining model of the run is already computing.
	ProcessingRunNotCancellable string = "PROCESSING_RUN_NOT_CANCELLABLE"
	// PhaseRequired refuses a run on hand-picked series of a model with procedure phases when the phase is not declared.
	PhaseRequired string = "PHASE_REQUIRED"
	// PhasesUnavailable refuses such a run when the model is listed as having phases and they cannot be read: there is nothing to choose from.
	PhasesUnavailable string = "PHASES_UNAVAILABLE"
	// FeedbackPhaseNotSupported refuses a vote on the run of a procedure phase other than the diagnostic one.
	FeedbackPhaseNotSupported string = "FEEDBACK_PHASE_NOT_SUPPORTED"
	// ReportNotAvailable is returned when the result's model cannot re-render an HTML report.
	ReportNotAvailable string = "REPORT_NOT_AVAILABLE"
	// ReportRenderRejected is returned when the model refuses to render a stored result.
	ReportRenderRejected string = "REPORT_RENDER_REJECTED"
	// ReportRenderFailed is returned when report rendering times out, is too large, or fails upstream.
	ReportRenderFailed string = "REPORT_RENDER_FAILED"
	// StudyNotAvailableLocally rejects a viewer run for a study that is not stored in the local Orthanc.
	StudyNotAvailableLocally string = "STUDY_NOT_AVAILABLE_LOCALLY"
	// StudyStillBeingRetrieved rejects a run asked for a study that a retrieval from its PACS is still moving.
	StudyStillBeingRetrieved string = "STUDY_STILL_BEING_RETRIEVED"
	// StudyStillBeingUploaded rejects a run asked for a study whose upload is still under way.
	StudyStillBeingUploaded string = "STUDY_STILL_BEING_UPLOADED"
	// StudyNotCompleteLocally rejects a run asked for a study, or picked series, that are not wholly stored and that nothing is moving.
	StudyNotCompleteLocally string = "STUDY_NOT_COMPLETE_LOCALLY"
	// StudyCannotBeVerified rejects a run asked for a study that cannot be compared with its PACS now.
	StudyCannotBeVerified string = "STUDY_CANNOT_BE_VERIFIED"
	// NotEnoughSeriesStored rejects a run asked on an exam that is not complete, for a model that runs on a partial exam, when fewer series than it needs are wholly stored.
	NotEnoughSeriesStored string = "NOT_ENOUGH_SERIES_STORED"
	// StudyAlreadyExists refuses a DICOMweb upload into a study already in PACS-AI that is not the caller's own upload
	StudyAlreadyExists string = "STUDY_ALREADY_EXISTS"
	// InferenceModelUnavailable is returned when a registered model container cannot be made ready.
	InferenceModelUnavailable string = "INFERENCE_MODEL_UNAVAILABLE"
	// InferenceUpgradeConflict rejects a stale or conflicting registration replacement.
	InferenceUpgradeConflict string = "INFERENCE_UPGRADE_CONFLICT"
	// InferenceUpgradeUnavailable indicates that managed deployment is disabled or not configured.
	InferenceUpgradeUnavailable string = "INFERENCE_UPGRADE_UNAVAILABLE"
	// InferenceIngestionJobUpgradeConflict rejects stale or unsafe ingestion-job retargeting.
	InferenceIngestionJobUpgradeConflict string = "INFERENCE_INGESTION_JOB_UPGRADE_CONFLICT"
	// InferenceIngestionJobPausedForDeploy refuses to start or stop a job that a model deployment paused.
	InferenceIngestionJobPausedForDeploy string = "INFERENCE_INGESTION_JOB_PAUSED_FOR_DEPLOY"
	// InferenceCandidateDeploymentDisabled prevents development artifacts from running in protected environments.
	InferenceCandidateDeploymentDisabled string = "INFERENCE_CANDIDATE_DEPLOYMENT_DISABLED"
	// InferenceDeploymentFailed is the safe public code for an asynchronous deployment failure.
	InferenceDeploymentFailed string = "INFERENCE_DEPLOYMENT_FAILED"
	// InferenceDeploymentInterrupted marks an operation abandoned by an API process restart.
	InferenceDeploymentInterrupted string = "INFERENCE_DEPLOYMENT_INTERRUPTED"
	// ModelWakeNoGPUCapacity refuses to start a sleeping model when no GPU it can use has room for it.
	ModelWakeNoGPUCapacity string = "MODEL_WAKE_NO_GPU_CAPACITY"
	// ModelWakeRateLimited refuses a repeated wake request of one user for one model.
	ModelWakeRateLimited string = "MODEL_WAKE_RATE_LIMITED"
	// ModelGoingToSleep refuses a prediction on a woken model that auto-sleep is stopping.
	ModelGoingToSleep string = "MODEL_GOING_TO_SLEEP"
	// ModelRetired refuses a run or a wake of a model the site retired (RETIRED_MODELS).
	ModelRetired string = "MODEL_RETIRED"
	// ReportTemplateInvalid refuses a report template; the answer names the field and the reason.
	ReportTemplateInvalid string = "REPORT_TEMPLATE_INVALID"
	// ReportDotPhraseTaken refuses a dot phrase another of the user's templates, a shared one or a built-in one has.
	ReportDotPhraseTaken string = "REPORT_DOT_PHRASE_TAKEN"
	// ReportTemplateLimit refuses one more template to a user who has the most allowed.
	ReportTemplateLimit string = "REPORT_TEMPLATE_LIMIT"
	// ReportTemplateChanged refuses to save over a version the user has not seen.
	ReportTemplateChanged string = "REPORT_TEMPLATE_CHANGED"
	// ReportTemplateAIShare refuses to give the workspace an AI field, or another one, to a user without report_templates.manage.
	ReportTemplateAIShare string = "REPORT_TEMPLATE_AI_SHARE"
	// ReportElementUnknown refuses to add an element the registry does not have.
	ReportElementUnknown string = "REPORT_ELEMENT_UNKNOWN"
	// ReportElementsUnavailable is returned when study-service cannot answer for the report elements.
	ReportElementsUnavailable string = "REPORT_ELEMENTS_UNAVAILABLE"
	// ReportTemplateAuditUnavailable is returned when a change of a template cannot be logged in MedLog; it is rolled back.
	ReportTemplateAuditUnavailable string = "REPORT_TEMPLATE_AUDIT_UNAVAILABLE"

	// Cloudflare-related errors
	CloudflareAPIError string = "CLOUDFLARE_API_ERROR"
	TurnstileInvalid   string = "TURNSTILE_INVALID"

	// Docusign-related errors
	DocusignError string = "DOCUSIGN_ERROR"
)
