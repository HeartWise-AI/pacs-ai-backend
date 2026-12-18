package modelupgrade

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/segmentio/ksuid"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
)

// ErrSystemicDeploymentRecovery marks startup-blocking recovery failures such as
// a global Firestore listing outage where active-operation ownership is unknown.
var ErrSystemicDeploymentRecovery = errors.New("systemic deployment recovery failure")

type DeploymentExecutor interface {
	Upgrade(context.Context, UpgradeRequest) (UpgradeResult, error)
}

type DeploymentOperationPublisher interface {
	PublishModelDeploymentOperation(context.Context, entity.InferenceModelDeploymentOperation) error
}

// DeploymentAuditRecorder appends tamper-evident deployment history (A5).
// Local persistence failures block new mutations; sink delivery is separate.
type DeploymentAuditRecorder interface {
	RequireAvailable() error
	RecordTransition(context.Context, entity.InferenceModelDeploymentOperation, DeploymentAuditAttribution) error
	RecordDenied(ctx context.Context, tenantID, registrationID, reasonCode string, attr DeploymentAuditAttribution) error
	RecordUnknownHostChange(ctx context.Context, tenantID, registrationID, reasonCode string, observed entity.InferenceModelDeployment) error
}

// DeploymentAuditIntentWriter is the optional A7.2 MedLog path: durable local
// intent before mutation, abort/uncertain markers, and crash reconciliation.
// A5 recorders do not implement this interface.
type DeploymentAuditIntentWriter interface {
	DeploymentAuditRecorder
	PrepareTransition(context.Context, entity.InferenceModelDeploymentOperation, DeploymentAuditAttribution) error
	AbortTransition(context.Context, entity.InferenceModelDeploymentOperation) error
	MarkUncertain(context.Context, entity.InferenceModelDeploymentOperation) error
	ReconcileInterruptedWrites(context.Context) error
	// BlocksUnsafeContinuation reports whether open/uncertain/quarantined
	// audit state forbids Docker recovery or interrupt advancement.
	BlocksUnsafeContinuation(context.Context, entity.InferenceModelDeploymentOperation) (bool, error)
}

// DeploymentAuditAttribution is who requested, approved and executed a change.
// Empty fields are recorded as unknown rather than invented.
type DeploymentAuditAttribution struct {
	RequestingHuman    string
	AgentID            string
	EffectivePrincipal string
	ApproverID         string
	DelegatedHuman     string
	Origin             string
}

type StartDeploymentOperation struct {
	TargetGPUUUID string
	TenantID      string
	ModelID       string
	ActorUserID   string
	// Actor* fields capture the trusted principal for machine/delegated
	// reauthorization at execution time.
	ActorKind            string
	ActorSubject         string
	ActorScopes          []string
	ActorSiteID          string
	ActorServiceID       string
	ActorOnBehalfOf      string
	ActorRegistrationIDs []string
	ActorExpiresAt       int64
	AuthorizedAction     string
	Source               entity.InferenceModelDeployment
	Target               entity.InferenceModelVersion
	// KeepRunningImage and Automatic are described on UpgradeRequest.
	KeepRunningImage bool
	Automatic        bool
}

type OperationManagerConfig struct {
	RecoverIngestion   func(context.Context, entity.InferenceModelDeploymentOperation) (int, error)
	OperationTimeout   time.Duration
	PersistenceTimeout time.Duration
	// PublishTimeout bounds one progress publication. Publications run off
	// the deployment's critical path, in order, on their own goroutine.
	PublishTimeout time.Duration
	// TerminalRetryDelays are the waits between attempts to persist the
	// terminal state. The terminal write also releases the per-model lock,
	// so a transient failure must not leave the operation RUNNING.
	TerminalRetryDelays []time.Duration
	// AuthorizeActor re-checks that the recorded actor still holds the
	// permission required for this operation before irreversible execution.
	// A changed or revoked role fails the operation. Nil skips the check
	// (tests and hosts that have not wired access resolution).
	AuthorizeActor func(ctx context.Context, operation entity.InferenceModelDeploymentOperation) error
	// Admission coordinates Start with cutover BeginQuiesce/Activate so an
	// admitted operation cannot create Firestore after cutover without audit.
	// Nil skips admission (unit tests without a cutover store).
	Admission medlog.DeploymentStartAdmission
	// AdmissionWriterMode is "a5" or "medlog" for AdmitDeploymentStart.
	AdmissionWriterMode string
}

// publicationQueueSize bounds the progress events waiting for the auxiliary
// SSE transport. Events are full snapshots and the durable state stays in
// Firestore, so dropping one when the transport is stuck loses nothing that
// a reconnect or the stream's periodic re-read cannot recover.
const publicationQueueSize = 256

type OperationManager struct {
	repository repository.InferenceModelDeploymentOperationRepositoryInterface
	executor   DeploymentExecutor
	publisher  DeploymentOperationPublisher
	audit      DeploymentAuditRecorder
	config     OperationManagerConfig
	now        func() time.Time
	newID      func() string
	launch     func(func())
	sleep      func(time.Duration)

	publications        chan entity.InferenceModelDeploymentOperation
	pendingPublications sync.WaitGroup

	deferredMu         sync.Mutex
	deferredInterrupts map[string]entity.InferenceModelDeploymentOperation
	// deferredTerminals holds a proven runtime terminal snapshot (FAILED /
	// ROLLED_BACK / COMPLETED) when persistTerminal failed after the executor
	// finished. Recovery may persist that snapshot once audit unblocks; it
	// must never invent success without an entry here.
	deferredTerminals map[string]entity.InferenceModelDeploymentOperation

	activeRunsMu sync.Mutex
	activeRuns   map[string]struct{} // locally executing Start/run ownership

	inFlightRecoveryMu sync.Mutex
	inFlightRecovery   map[string]struct{} // async recoverInterrupted ownership
	ingestionRecovered map[string]ingestionRecoveryResult

	recoveryCancel context.CancelFunc

	// afterAdmitBeforeFirestore is a test hook invoked after admission succeeds
	// and before Firestore Create (R3.2 Start vs quiesce races).
	afterAdmitBeforeFirestore func()
}

// ingestionRecoveryResult remembers a completed RecoverIngestion outcome so a
// later persistTerminal retry does not replay ingestion side effects.
type ingestionRecoveryResult struct {
	jobs           int
	operatorReview bool
}

func NewOperationManager(
	repository repository.InferenceModelDeploymentOperationRepositoryInterface,
	executor DeploymentExecutor,
	publisher DeploymentOperationPublisher,
	config OperationManagerConfig,
) (*OperationManager, error) {
	return NewOperationManagerWithAudit(repository, executor, publisher, nil, config)
}

// NewOperationManagerWithAudit wires the append-only deployment audit recorder.
func NewOperationManagerWithAudit(
	repository repository.InferenceModelDeploymentOperationRepositoryInterface,
	executor DeploymentExecutor,
	publisher DeploymentOperationPublisher,
	audit DeploymentAuditRecorder,
	config OperationManagerConfig,
) (*OperationManager, error) {
	if repository == nil || executor == nil {
		return nil, errors.New("model deployment operation dependencies are required")
	}
	if config.OperationTimeout <= 0 {
		config.OperationTimeout = 30 * time.Minute
	}
	if config.PersistenceTimeout <= 0 {
		config.PersistenceTimeout = 15 * time.Second
	}
	if config.PublishTimeout <= 0 {
		config.PublishTimeout = 5 * time.Second
	}
	if config.TerminalRetryDelays == nil {
		config.TerminalRetryDelays = []time.Duration{
			time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second,
		}
	}
	manager := &OperationManager{
		repository:         repository,
		executor:           executor,
		publisher:          publisher,
		audit:              audit,
		config:             config,
		now:                time.Now,
		newID:              func() string { return ksuid.New().String() },
		launch:             func(run func()) { go run() },
		sleep:              time.Sleep,
		deferredInterrupts: make(map[string]entity.InferenceModelDeploymentOperation),
		deferredTerminals:  make(map[string]entity.InferenceModelDeploymentOperation),
		activeRuns:         make(map[string]struct{}),
		inFlightRecovery:   make(map[string]struct{}),
		ingestionRecovered: make(map[string]ingestionRecoveryResult),
	}
	if publisher != nil {
		manager.publications = make(chan entity.InferenceModelDeploymentOperation, publicationQueueSize)
		go manager.publishLoop()
	}
	return manager, nil
}

// HasActiveDeployment reports whether any deployment is still pending or
// running on this host. Manual container lifecycle controls use it to stay
// out of an upgrade's way: the Docker host and its GPUs are shared.
func (manager *OperationManager) HasActiveDeployment(ctx context.Context) (bool, error) {
	operations, err := manager.repository.ListNonTerminalInferenceModelDeploymentOperations(ctx)
	if err != nil {
		return false, err
	}
	return len(operations) > 0, nil
}

func (manager *OperationManager) Start(
	ctx context.Context,
	request StartDeploymentOperation,
) (entity.InferenceModelDeploymentOperation, error) {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.ModelID = strings.TrimSpace(request.ModelID)
	request.ActorUserID = strings.TrimSpace(request.ActorUserID)
	request.Target.Normalize()
	if err := manager.requireAudit(); err != nil {
		return entity.InferenceModelDeploymentOperation{}, err
	}
	attr := AttributionFromContext(ctx, request.ActorUserID, request.Automatic)
	now := manager.now().UnixMilli()
	operation := entity.InferenceModelDeploymentOperation{
		TargetGPUUUID: request.TargetGPUUUID, ID: manager.newID(), TenantID: request.TenantID, ModelID: request.ModelID, ActorUserID: request.ActorUserID,
		ActorKind: request.ActorKind, ActorSubject: request.ActorSubject, ActorScopes: append([]string(nil), request.ActorScopes...),
		ActorSiteID: request.ActorSiteID, ActorServiceID: request.ActorServiceID, ActorOnBehalfOf: request.ActorOnBehalfOf,
		ActorRegistrationIDs: append([]string(nil), request.ActorRegistrationIDs...), ActorExpiresAt: request.ActorExpiresAt,
		AuthorizedAction: strings.TrimSpace(request.AuthorizedAction),
		RequestingHuman:  attr.RequestingHuman, AgentID: attr.AgentID, EffectivePrincipal: attr.EffectivePrincipal,
		ApproverID: attr.ApproverID, DelegatedHuman: attr.DelegatedHuman, AttributionOrigin: attr.Origin,
		CatalogVersionID: request.Target.ID, RequestedVersion: request.Target.Version,
		RequestedImage: request.Target.ImageReference, RequestedImageDigest: request.Target.ImageDigest,
		KeepRunningImage: request.KeepRunningImage, Automatic: request.Automatic,
		Source: request.Source, Status: entity.InferenceModelDeploymentOperationPending,
		Stage: entity.InferenceModelDeploymentStageResolveActive, Sequence: 1, CreatedAt: now, UpdatedAt: now,
	}
	operation.Normalize()
	if err := operation.Validate(); err != nil {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.InvalidPayload)
	}
	admitted, err := manager.admitStart(ctx, operation.ID)
	if err != nil {
		return entity.InferenceModelDeploymentOperation{}, err
	}
	// Protect the entire handoff, including the window between Firestore
	// commit and the initial audit. The executor inherits ownership on success.
	manager.markActiveRun(operation.ID)
	handedOff := false
	defer func() {
		if !handedOff {
			manager.clearActiveRun(operation.ID)
		}
	}()
	// firestoreAttempted is set once Confirm marks outcome=firestore_uncertain.
	// Deferred abort only abandons pre-create admitted rows; uncertain outcomes
	// must remain open until reconciled or operator-resolved.
	firestoreAttempted := false
	if admitted {
		defer func() {
			if !admitted {
				return
			}
			cleanupCtx, cancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
			defer cancel()
			if firestoreAttempted {
				// Never close an uncertain admission. If yielding fails, recovery
				// will pick it up after the original owner's lease expires.
				_ = manager.config.Admission.YieldDeploymentStart(cleanupCtx, operation.ID)
			} else {
				_ = manager.abortStartAdmission(cleanupCtx, operation.ID)
			}
		}()
	}
	if manager.afterAdmitBeforeFirestore != nil {
		manager.afterAdmitBeforeFirestore()
	}
	if err := manager.prepareAudit(ctx, operation); err != nil {
		return entity.InferenceModelDeploymentOperation{}, err
	}
	createCtx := ctx
	var createCancel context.CancelFunc
	if admitted {
		deadline, confirmErr := manager.confirmStart(ctx, operation.ID)
		if confirmErr != nil {
			_ = manager.abortAudit(ctx, operation)
			return entity.InferenceModelDeploymentOperation{}, confirmErr
		}
		firestoreAttempted = true
		deadline = deadline.Add(-medlog.AdmissionFirestoreSafetyMargin)
		if !deadline.After(manager.now()) {
			_ = manager.abortAudit(ctx, operation)
			// Lease too short after confirm: still uncertain — do not abandon.
			manager.rememberDeferredInterrupt(operation)
			return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		createCtx, createCancel = context.WithDeadline(ctx, deadline)
		defer createCancel()
	}
	if manager.config.PersistenceTimeout > 0 {
		var timeoutCancel context.CancelFunc
		createCtx, timeoutCancel = context.WithTimeout(createCtx, manager.config.PersistenceTimeout)
		defer timeoutCancel()
	}
	if err := manager.repository.CreateInferenceModelDeploymentOperation(createCtx, operation); err != nil {
		_ = manager.handleFirestoreWriteFailure(ctx, operation, err)
		if isDefinitiveFirestoreRejection(err) {
			if admitted {
				rejectCtx, rejectCancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
				_ = manager.rejectStartAdmission(rejectCtx, operation.ID)
				rejectCancel()
				admitted = false
			}
		} else {
			// Uncertain create may still have committed — keep admission open
			// and track for bounded recovery (A5 and MedLog).
			manager.rememberDeferredInterrupt(operation)
		}
		return entity.InferenceModelDeploymentOperation{}, err
	}
	if err := manager.recordAudit(ctx, operation); err != nil {
		// MedLog intents: leave seq=1 for ReconcileAuditIntents; do not advance
		// Firestore to a FAILED seq=2 without the intent/audit lifecycle.
		if _, ok := manager.intentWriter(); ok {
			manager.rememberDeferredInterrupt(operation)
			return entity.InferenceModelDeploymentOperation{}, err
		}
		// A5 with admission: Firestore committed but initial audit failed —
		// keep firestore_uncertain open; recovery must reconcile before cutover.
		if firestoreAttempted {
			manager.rememberDeferredInterrupt(operation)
			return entity.InferenceModelDeploymentOperation{}, err
		}
		now = manager.now().UnixMilli()
		operation.Status = entity.InferenceModelDeploymentOperationFailed
		operation.ErrorCode = apiError.InferenceDeploymentAuditUnavailable
		operation.ErrorMessage = "Deployment audit could not be persisted."
		operation.Sequence++
		operation.UpdatedAt = now
		operation.FinishedAt = now
		_ = manager.repository.UpdateInferenceModelDeploymentOperation(ctx, operation)
		return entity.InferenceModelDeploymentOperation{}, err
	}
	if admitted {
		completeCtx, completeCancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
		completeErr := manager.completeStartAdmission(completeCtx, operation.ID)
		completeCancel()
		if completeErr != nil {
			manager.rememberDeferredInterrupt(operation)
			return entity.InferenceModelDeploymentOperation{}, completeErr
		}
		admitted = false
	}
	manager.publish(operation)
	log.Printf(
		"[model-deployment] event=accepted deployment_id=%s tenant_id=%s model_id=%s version_id=%s actor_user_id=%s",
		operation.ID, operation.TenantID, operation.ModelID, operation.CatalogVersionID, operation.ActorUserID,
	)
	handedOff = true
	manager.launch(func() {
		defer manager.clearActiveRun(operation.ID)
		manager.run(operation)
	})
	return operation, nil
}

func (manager *OperationManager) Get(
	ctx context.Context,
	tenantID, modelID, operationID string,
) (entity.InferenceModelDeploymentOperation, error) {
	tenantID = strings.TrimSpace(tenantID)
	modelID = strings.TrimSpace(modelID)
	operationID = strings.TrimSpace(operationID)
	if tenantID == "" || modelID == "" || operationID == "" {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.InvalidPayload)
	}
	operation, err := manager.repository.SelectInferenceModelDeploymentOperation(ctx, operationID)
	if err != nil {
		return entity.InferenceModelDeploymentOperation{}, err
	}
	if operation.TenantID != tenantID || operation.ModelID != modelID {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.MissingRecord)
	}
	return operation, nil
}

// ReconcileInterrupted closes operations left non-terminal by the previous API
// process. The coordinator cannot safely resume an unknown Docker stage.
// Also reconciles firestore_uncertain admissions when Admission is wired.
func (manager *OperationManager) ReconcileInterrupted(ctx context.Context) error {
	operations, err := manager.repository.ListNonTerminalInferenceModelDeploymentOperations(ctx)
	if err != nil {
		// Global listing failure is systemic: ownership of active operations
		// cannot be determined. Wrap the typed sentinel — never string-match
		// FirestoreError, which also appears on isolated per-operation updates.
		return errors.Join(ErrSystemicDeploymentRecovery, err)
	}
	// Reserve uncertain starts for the ordered recovery path. Ordinary
	// interruption would otherwise advance Firestore before auditing seq 1.
	uncertain, err := manager.uncertainStarts(ctx)
	if err != nil {
		// Retry the ownership check on the next pass, without advancing
		// operations while the admission table is unavailable.
		for _, operation := range operations {
			manager.rememberDeferredInterrupt(operation)
		}
		return err
	}
	var reconciliationErrors []error
	for _, operation := range operations {
		if manager.config.Admission != nil && manager.isActiveRun(operation.ID) {
			continue
		}
		if _, reserved := uncertain[operation.ID]; reserved {
			continue
		}
		if manager.auditBlocksOperation(ctx, operation) {
			// Keep unsafe operations blocked without failing startup for healthy ones.
			// Remember them so background recovery can interrupt once audit resolves.
			manager.rememberDeferredInterrupt(operation)
			log.Printf(
				"[model-deployment] event=interrupt_skipped_unsafe_audit deployment_id=%s",
				operation.ID,
			)
			continue
		}
		done, err := manager.interruptNonTerminal(operation)
		if err != nil {
			// Keep retryable startup failures visible to background recovery.
			manager.rememberDeferredInterrupt(operation)
			reconciliationErrors = append(reconciliationErrors, err)
			continue
		}
		if !done {
			manager.rememberDeferredInterrupt(operation)
			continue
		}
	}
	for _, adm := range uncertain {
		if err := manager.reconcileOneUncertainAdmission(ctx, adm); err != nil {
			reconciliationErrors = append(reconciliationErrors, err)
		}
	}
	return errors.Join(reconciliationErrors...)
}

func (manager *OperationManager) rememberDeferredInterrupt(operation entity.InferenceModelDeploymentOperation) {
	manager.deferredMu.Lock()
	defer manager.deferredMu.Unlock()
	if manager.deferredInterrupts == nil {
		manager.deferredInterrupts = make(map[string]entity.InferenceModelDeploymentOperation)
	}
	manager.deferredInterrupts[operation.ID] = operation
}

func (manager *OperationManager) rememberDeferredTerminal(operation entity.InferenceModelDeploymentOperation) {
	manager.deferredMu.Lock()
	defer manager.deferredMu.Unlock()
	if manager.deferredInterrupts == nil {
		manager.deferredInterrupts = make(map[string]entity.InferenceModelDeploymentOperation)
	}
	if manager.deferredTerminals == nil {
		manager.deferredTerminals = make(map[string]entity.InferenceModelDeploymentOperation)
	}
	manager.deferredInterrupts[operation.ID] = operation
	manager.deferredTerminals[operation.ID] = operation
}

// preserveDurableOperationIdentity copies immutable Firestore identity fields
// from the current durable operation onto dst. Sequence/status/stage/error and
// other mutable transition fields are left to the caller. Matches the contract
// enforced by validateDeploymentOperationUpdate in the Firestore repository.
func preserveDurableOperationIdentity(
	dst *entity.InferenceModelDeploymentOperation,
	current entity.InferenceModelDeploymentOperation,
) {
	if dst == nil {
		return
	}
	dst.ID = current.ID
	dst.TenantID = current.TenantID
	dst.ModelID = current.ModelID
	dst.ActorUserID = current.ActorUserID
	dst.ActorKind = current.ActorKind
	dst.ActorSubject = current.ActorSubject
	dst.ActorScopes = append([]string(nil), current.ActorScopes...)
	dst.ActorSiteID = current.ActorSiteID
	dst.ActorServiceID = current.ActorServiceID
	dst.ActorOnBehalfOf = current.ActorOnBehalfOf
	dst.ActorRegistrationIDs = append([]string(nil), current.ActorRegistrationIDs...)
	dst.ActorExpiresAt = current.ActorExpiresAt
	dst.AuthorizedAction = current.AuthorizedAction
	dst.RequestingHuman = current.RequestingHuman
	dst.AgentID = current.AgentID
	dst.EffectivePrincipal = current.EffectivePrincipal
	dst.ApproverID = current.ApproverID
	dst.DelegatedHuman = current.DelegatedHuman
	dst.AttributionOrigin = current.AttributionOrigin
	dst.CatalogVersionID = current.CatalogVersionID
	dst.RequestedVersion = current.RequestedVersion
	dst.RequestedImage = current.RequestedImage
	dst.RequestedImageDigest = current.RequestedImageDigest
	dst.Source = current.Source
	dst.CreatedAt = current.CreatedAt
	if current.StartedAt != 0 {
		dst.StartedAt = current.StartedAt
	}
}

func (manager *OperationManager) clearDeferredInterrupt(operationID string) {
	manager.deferredMu.Lock()
	defer manager.deferredMu.Unlock()
	delete(manager.deferredInterrupts, operationID)
	delete(manager.deferredTerminals, operationID)
}

// ReconcileDeferredInterrupts resumes interrupt decisions only for operations
// that were skipped at startup because audit was blocking. It never walks all
// live non-terminal deployments, so healthy in-flight work is untouched.
func (manager *OperationManager) ReconcileDeferredInterrupts(ctx context.Context) error {
	manager.deferredMu.Lock()
	pending := make([]entity.InferenceModelDeploymentOperation, 0, len(manager.deferredInterrupts))
	for _, op := range manager.deferredInterrupts {
		pending = append(pending, op)
	}
	manager.deferredMu.Unlock()

	if len(pending) == 0 {
		return nil
	}
	uncertain, err := manager.uncertainStarts(ctx)
	if err != nil {
		return err
	}
	var joined error
	for _, deferred := range pending {
		if adm, reserved := uncertain[deferred.ID]; reserved {
			if err := manager.reconcileOneUncertainAdmission(ctx, adm); err != nil {
				joined = errors.Join(joined, err)
			}
			continue
		}
		live, err := manager.repository.SelectInferenceModelDeploymentOperation(ctx, deferred.ID)
		if err != nil {
			if err.Error() == apiError.MissingRecord {
				manager.clearDeferredInterrupt(deferred.ID)
				continue
			}
			joined = errors.Join(joined, err)
			continue
		}
		if live.TenantID != deferred.TenantID || live.ModelID != deferred.ModelID {
			manager.clearDeferredInterrupt(deferred.ID)
			continue
		}
		if live.Terminal() {
			manager.clearDeferredInterrupt(deferred.ID)
			continue
		}
		if manager.isActiveRun(live.ID) {
			// Local Start/run ownership acquired during the delay — do not interrupt.
			continue
		}
		if manager.auditBlocksOperation(ctx, live) {
			continue
		}
		manager.deferredMu.Lock()
		proven, hasProven := manager.deferredTerminals[live.ID]
		manager.deferredMu.Unlock()
		if hasProven && proven.Terminal() && live.Sequence == proven.Sequence-1 {
			// Align immutable identity with live Firestore before retrying so a
			// stale in-memory snapshot cannot violate StartedAt/CreatedAt/etc.
			preserveDurableOperationIdentity(&proven, live)
			proven.Sequence = live.Sequence + 1
			// Persist the runtime-proven terminal outcome; never invent success.
			if err := manager.persistTerminal(proven); err != nil {
				joined = errors.Join(joined, err)
				continue
			}
			manager.clearDeferredInterrupt(live.ID)
			continue
		}
		if hasProven {
			// Durable state no longer matches the proven pre-terminal sequence —
			// drop the stale snapshot and interrupt safely instead of fabricating.
			manager.deferredMu.Lock()
			delete(manager.deferredTerminals, live.ID)
			manager.deferredMu.Unlock()
		}
		done, err := manager.interruptNonTerminal(live)
		if err != nil {
			joined = errors.Join(joined, err)
			continue
		}
		if done {
			manager.clearDeferredInterrupt(live.ID)
		}
	}
	return joined
}

// interruptNonTerminal advances a non-terminal operation to interrupted.
// done is false when ingestion recovery was launched asynchronously; callers
// must keep deferred tracking until recoverInterrupted persists durably.
func (manager *OperationManager) interruptNonTerminal(operation entity.InferenceModelDeploymentOperation) (done bool, err error) {
	// Re-check fencing immediately before any side effects (async recovery
	// may run after the gate flipped).
	if manager.auditBlocksOperation(context.Background(), operation) {
		return false, nil
	}
	// Capture only operations present at startup. A managed refresh pulls
	// the registry back from this API, so it must not block HTTP startup.
	if manager.config.RecoverIngestion != nil && (operation.Stage == UpgradeStageDrain ||
		operation.Stage == UpgradeStagePrepare || operation.Stage == UpgradeStageActivate) {
		if !manager.tryBeginInFlightRecovery(operation.ID) {
			return false, nil
		}
		opCopy := operation
		manager.launch(func() {
			defer manager.endInFlightRecovery(opCopy.ID)
			manager.recoverInterrupted(opCopy)
		})
		return false, nil
	}
	now := manager.now().UnixMilli()
	operation.Status = entity.InferenceModelDeploymentOperationInterrupted
	operation.ErrorCode = apiError.InferenceDeploymentInterrupted
	operation.ErrorMessage = "The API restarted before the deployment reached a terminal state. Verify the active model before retrying."
	operation.Sequence++
	operation.UpdatedAt = now
	operation.FinishedAt = now
	prepareCtx, prepareCancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
	if prepareErr := manager.prepareAudit(prepareCtx, operation); prepareErr != nil {
		prepareCancel()
		return false, fmt.Errorf("deployment %s audit prepare: %w", operation.ID, prepareErr)
	}
	prepareCancel()
	if updateErr := manager.updateOnce(operation); updateErr != nil {
		failCtx, failCancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
		_ = manager.handleFirestoreWriteFailure(failCtx, operation, updateErr)
		failCancel()
		return false, fmt.Errorf("deployment %s: %w", operation.ID, updateErr)
	}
	if auditErr := manager.recordAuditWithRetry(operation); auditErr != nil {
		return false, fmt.Errorf("deployment %s audit: %w", operation.ID, auditErr)
	}
	manager.publish(operation)
	log.Printf(
		"[model-deployment] event=interrupted deployment_id=%s tenant_id=%s model_id=%s",
		operation.ID, operation.TenantID, operation.ModelID,
	)
	return true, nil
}

func (manager *OperationManager) needsBackgroundRecovery() bool {
	if manager == nil {
		return false
	}
	if _, ok := manager.intentWriter(); ok {
		return true
	}
	// A5 path: admission-aware recovery for uncertain/completion orphans.
	return manager.config.Admission != nil
}

// StartBackgroundRecovery starts the cancellable recovery loop owned by this
// manager (MedLog intents and/or A5 admission cleanup). StopBackgroundRecovery
// cancels it for orderly shutdown.
func (manager *OperationManager) StartBackgroundRecovery(parent context.Context, interval time.Duration) {
	if !manager.needsBackgroundRecovery() {
		return
	}
	manager.StopBackgroundRecovery()
	ctx, cancel := context.WithCancel(parent)
	manager.recoveryCancel = cancel
	go manager.RunBackgroundRecovery(ctx, interval)
}

// StopBackgroundRecovery cancels the background recovery loop, if running.
func (manager *OperationManager) StopBackgroundRecovery() {
	if manager == nil || manager.recoveryCancel == nil {
		return
	}
	manager.recoveryCancel()
	manager.recoveryCancel = nil
}

// RunBackgroundRecovery periodically reconciles MedLog intents, deferred
// interrupts, and uncertain A5 admissions. Bounded per pass.
func (manager *OperationManager) RunBackgroundRecovery(ctx context.Context, interval time.Duration) {
	if !manager.needsBackgroundRecovery() {
		return
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	passTimeout := manager.config.PersistenceTimeout * 4
	if passTimeout < 30*time.Second {
		passTimeout = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			passCtx, cancel := context.WithTimeout(ctx, passTimeout)
			_ = manager.ReconcileAuditIntents(passCtx)
			_ = manager.ReconcileDeferredInterrupts(passCtx)
			_ = manager.ReconcileUncertainAdmissions(passCtx)
			cancel()
		}
	}
}

func (manager *OperationManager) markActiveRun(operationID string) {
	manager.activeRunsMu.Lock()
	defer manager.activeRunsMu.Unlock()
	if manager.activeRuns == nil {
		manager.activeRuns = make(map[string]struct{})
	}
	manager.activeRuns[operationID] = struct{}{}
}

func (manager *OperationManager) clearActiveRun(operationID string) {
	manager.activeRunsMu.Lock()
	defer manager.activeRunsMu.Unlock()
	delete(manager.activeRuns, operationID)
}

func (manager *OperationManager) isActiveRun(operationID string) bool {
	manager.activeRunsMu.Lock()
	defer manager.activeRunsMu.Unlock()
	_, ok := manager.activeRuns[operationID]
	return ok
}

func (manager *OperationManager) tryBeginInFlightRecovery(operationID string) bool {
	manager.inFlightRecoveryMu.Lock()
	defer manager.inFlightRecoveryMu.Unlock()
	if manager.inFlightRecovery == nil {
		manager.inFlightRecovery = make(map[string]struct{})
	}
	if _, ok := manager.inFlightRecovery[operationID]; ok {
		return false
	}
	manager.inFlightRecovery[operationID] = struct{}{}
	return true
}

func (manager *OperationManager) endInFlightRecovery(operationID string) {
	manager.inFlightRecoveryMu.Lock()
	defer manager.inFlightRecoveryMu.Unlock()
	delete(manager.inFlightRecovery, operationID)
}

func (manager *OperationManager) rememberIngestionRecovery(operationID string, result ingestionRecoveryResult) {
	manager.inFlightRecoveryMu.Lock()
	defer manager.inFlightRecoveryMu.Unlock()
	if manager.ingestionRecovered == nil {
		manager.ingestionRecovered = make(map[string]ingestionRecoveryResult)
	}
	manager.ingestionRecovered[operationID] = result
}

func (manager *OperationManager) takeIngestionRecovery(operationID string) (ingestionRecoveryResult, bool) {
	manager.inFlightRecoveryMu.Lock()
	defer manager.inFlightRecoveryMu.Unlock()
	result, ok := manager.ingestionRecovered[operationID]
	return result, ok
}

func (manager *OperationManager) clearIngestionRecovery(operationID string) {
	manager.inFlightRecoveryMu.Lock()
	defer manager.inFlightRecoveryMu.Unlock()
	delete(manager.ingestionRecovered, operationID)
}

func (manager *OperationManager) recoverInterrupted(operation entity.InferenceModelDeploymentOperation) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if manager.auditBlocksOperation(ctx, operation) {
		log.Printf(
			"[model-deployment] event=interrupt_recovery_skipped_fenced deployment_id=%s",
			operation.ID,
		)
		manager.rememberDeferredInterrupt(operation)
		return
	}

	var (
		count          int
		operatorReview bool
	)
	if prior, ok := manager.takeIngestionRecovery(operation.ID); ok {
		count = prior.jobs
		operatorReview = prior.operatorReview
	} else {
		var err error
		count, err = manager.config.RecoverIngestion(ctx, operation)
		// During startup study-service may be reachable before it can call
		// back into our registry. Retry only unavailability, never a conflict.
		for err != nil && err.Error() == apiError.InferenceUpgradeUnavailable && ctx.Err() == nil {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(time.Second):
				count, err = manager.config.RecoverIngestion(ctx, operation)
			}
		}
		operatorReview = err != nil
		manager.rememberIngestionRecovery(operation.ID, ingestionRecoveryResult{
			jobs: count, operatorReview: operatorReview,
		})
	}

	operation.Status = entity.InferenceModelDeploymentOperationInterrupted
	operation.ErrorCode = apiError.InferenceDeploymentInterrupted
	operation.ErrorMessage = "Deployment interrupted. Verify the active model before retrying."
	if operatorReview {
		operation.ErrorMessage = "Deployment interrupted. Ingestion recovery requires operator review. Verify the active registration and paused jobs."
	} else if count > 0 {
		operation.UpdatedIngestionJobs = count
		operation.ErrorMessage = "Deployment interrupted. Linked ingestion jobs were reconciled with the active model. Verify the deployment before retrying."
	}
	operation.Sequence++
	operation.UpdatedAt = manager.now().UnixMilli()
	operation.FinishedAt = operation.UpdatedAt
	log.Printf("[model-deployment] event=interrupted deployment_id=%s jobs=%d operator_review=%t", operation.ID, count, operatorReview)
	if persistErr := manager.persistTerminal(operation); persistErr != nil {
		log.Printf("[model-deployment] event=interrupted_persist_failed deployment_id=%s", operation.ID)
		return
	}
	manager.clearIngestionRecovery(operation.ID)
	manager.clearDeferredInterrupt(operation.ID)
}

func (manager *OperationManager) run(operation entity.InferenceModelDeploymentOperation) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf(
				"[model-deployment] event=panic deployment_id=%s panic_type=%T stack=%s",
				operation.ID, recovered, debug.Stack(),
			)
			manager.finishFailure(&operation, &UpgradeError{
				Stage: operation.Stage, Err: errors.New(apiError.ServerError),
			})
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), manager.config.OperationTimeout)
	defer cancel()
	if manager.config.AuthorizeActor != nil {
		if authErr := manager.config.AuthorizeActor(ctx, operation); authErr != nil {
			_ = manager.recordDenied(
				ctx, operation.TenantID, operation.ModelID,
				deploymentaudit.ReasonCode(authErr.Error()),
				attributionFromOperation(operation),
			)
			manager.finishFailure(&operation, &UpgradeError{
				Stage: operation.Stage, Err: authErr,
			})
			return
		}
	}
	result, err := manager.executor.Upgrade(ctx, UpgradeRequest{
		OperationID: operation.ID,
		TenantID:    operation.TenantID, ModelID: operation.ModelID, VersionID: operation.CatalogVersionID,
		TargetGPUUUID: operation.TargetGPUUUID, ExpectedContainerID: operation.Source.ContainerID,
		KeepRunningImage: operation.KeepRunningImage, Automatic: operation.Automatic,
		OnStage: func(_ context.Context, stage UpgradeStage) error {
			now := manager.now().UnixMilli()
			next := operation
			next.Status = entity.InferenceModelDeploymentOperationRunning
			next.Stage = stage
			next.Sequence++
			if next.StartedAt == 0 {
				next.StartedAt = now
			}
			next.UpdatedAt = now
			if persistErr := manager.persist(next); persistErr != nil {
				return persistErr
			}
			operation = next
			return nil
		},
	})
	if err != nil {
		manager.finishFailure(&operation, err)
		return
	}
	now := manager.now().UnixMilli()
	operation.Status = entity.InferenceModelDeploymentOperationCompleted
	operation.Active = &result.Active
	operation.ContainerName = result.ContainerName
	operation.UpdatedIngestionJobs = result.UpdatedIngestionJobs
	operation.CleanupWarning = result.CleanupWarning
	if operation.KeepRunningImage {
		operation.ImageSource = result.ImageSource
		operation.ImageDrift = result.Image != nil && result.Image.Drift
	}
	operation.Sequence++
	operation.UpdatedAt = now
	operation.FinishedAt = now
	if err = manager.persistTerminal(operation); err != nil {
		log.Printf("[model-deployment] event=completion_persist_failed deployment_id=%s err=%v", operation.ID, err)
		manager.rememberDeferredTerminal(operation)
		return
	}
	log.Printf(
		"[model-deployment] event=completed deployment_id=%s tenant_id=%s model_id=%s version_id=%s updated_ingestion_jobs=%d",
		operation.ID, operation.TenantID, operation.ModelID, operation.CatalogVersionID, operation.UpdatedIngestionJobs,
	)
}

func (manager *OperationManager) finishFailure(operation *entity.InferenceModelDeploymentOperation, err error) {
	stage := operation.Stage
	var upgradeErr *UpgradeError
	if errors.As(err, &upgradeErr) {
		stage = upgradeErr.Stage
	}
	// Re-read durable state so a successful Firestore stage update that
	// failed MedLog append cannot reuse a stale in-memory sequence or drop
	// immutable fields (StartedAt, CreatedAt, identity) required by the
	// Firestore transition contract.
	if current, readErr := manager.repository.SelectInferenceModelDeploymentOperation(
		context.Background(), operation.ID,
	); readErr == nil {
		preserveDurableOperationIdentity(operation, current)
		operation.Sequence = current.Sequence
	}
	now := manager.now().UnixMilli()
	operation.Stage = stage
	operation.Status = entity.InferenceModelDeploymentOperationFailed
	operation.ErrorCode = deploymentPublicErrorCode(err)
	operation.ErrorMessage = deploymentPublicErrorMessage(stage)
	operation.RollbackError = ""
	if errors.As(err, &upgradeErr) && upgradeErr.RollbackAttempted {
		if upgradeErr.RollbackErr == nil {
			operation.Status = entity.InferenceModelDeploymentOperationRolledBack
		} else {
			operation.RollbackError = "The previous deployment could not be fully restored automatically."
		}
		if upgradeErr.RestoredActivation != nil {
			restored := *upgradeErr.RestoredActivation
			operation.RestoredActivation = &restored
		}
	}
	operation.Sequence++
	operation.UpdatedAt = now
	operation.FinishedAt = now
	if isUnknownHostFailure(err) {
		ctx, cancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
		_ = manager.ObserveUnknownHostChange(ctx, operation.TenantID, operation.ModelID, operation.ErrorCode, operation.Source)
		cancel()
	}
	if persistErr := manager.persistTerminal(*operation); persistErr != nil {
		log.Printf("[model-deployment] event=failure_persist_failed deployment_id=%s err=%v", operation.ID, persistErr)
		manager.rememberDeferredTerminal(*operation)
		return
	}
	log.Printf(
		"[model-deployment] event=failed deployment_id=%s tenant_id=%s model_id=%s stage=%s status=%s error_code=%s rollback_error=%t",
		operation.ID, operation.TenantID, operation.ModelID, stage, operation.Status, operation.ErrorCode,
		operation.RollbackError != "",
	)
}

func isUnknownHostFailure(err error) bool {
	if err == nil {
		return false
	}
	var upgradeErr *UpgradeError
	if errors.As(err, &upgradeErr) {
		return upgradeErr.Stage == UpgradeStageResolveActive && errors.Is(upgradeErr.Err, ErrActiveContainerMissing)
	}
	return errors.Is(err, ErrActiveContainerMissing)
}

func (manager *OperationManager) persist(operation entity.InferenceModelDeploymentOperation) error {
	ctx, cancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
	defer cancel()
	if err := manager.prepareAudit(ctx, operation); err != nil {
		return err
	}
	if err := manager.repository.UpdateInferenceModelDeploymentOperation(ctx, operation); err != nil {
		_ = manager.handleFirestoreWriteFailure(ctx, operation, err)
		return err
	}
	if err := manager.recordAudit(ctx, operation); err != nil {
		return err
	}
	manager.publish(operation)
	return nil
}

func (manager *OperationManager) persistUpdate(operation entity.InferenceModelDeploymentOperation) error {
	sawUncertain := false
	err := manager.updateOnce(operation)
	for attempt, delay := range manager.config.TerminalRetryDelays {
		if err == nil {
			return nil
		}
		if !isDefinitiveFirestoreRejection(err) {
			sawUncertain = true
		}
		// A conflict after an uncertain attempt may mean the earlier write
		// committed. Prove durable terminal state before treating it as abort.
		if sawUncertain && err.Error() == apiError.InferenceUpgradeConflict {
			if proved, proveErr := manager.proveDurableTransition(operation); proveErr == nil && proved {
				return nil
			}
			return errors.New(apiError.FirestoreError)
		}
		log.Printf(
			"[model-deployment] event=terminal_update_retry deployment_id=%s attempt=%d err=%v",
			operation.ID, attempt+1, err,
		)
		manager.sleep(delay)
		err = manager.updateOnce(operation)
	}
	if err != nil && sawUncertain && err.Error() == apiError.InferenceUpgradeConflict {
		if proved, proveErr := manager.proveDurableTransition(operation); proveErr == nil && proved {
			return nil
		}
		return errors.New(apiError.FirestoreError)
	}
	return err
}

// proveDurableTransition reports whether Firestore already holds the intended
// terminal transition (operation document + immutable per-sequence receipt).
func (manager *OperationManager) proveDurableTransition(
	operation entity.InferenceModelDeploymentOperation,
) (bool, error) {
	current, err := manager.repository.SelectInferenceModelDeploymentOperation(
		context.Background(), operation.ID,
	)
	if err != nil {
		return false, err
	}
	if current.TenantID != operation.TenantID || current.Sequence != operation.Sequence {
		return false, nil
	}
	if current.Status != operation.Status || current.Stage != operation.Stage {
		return false, nil
	}
	if current.ErrorCode != operation.ErrorCode {
		return false, nil
	}
	prover, ok := manager.repository.(deploymentTransitionReceiptReader)
	if !ok {
		// Repository without receipts can still match the durable operation
		// document fields above for synthetic tests.
		return true, nil
	}
	receipt, receiptErr := prover.SelectDeploymentTransitionReceipt(
		context.Background(), operation.ID, operation.Sequence,
	)
	if receiptErr != nil {
		if receiptErr.Error() == apiError.MissingRecord {
			return false, nil
		}
		return false, receiptErr
	}
	wantDigest := entity.TransitionDigestFromOperation(operation)
	return receipt.TransitionDigest == wantDigest &&
		receipt.TenantID == operation.TenantID &&
		receipt.Status == string(operation.Status) &&
		receipt.Stage == string(operation.Stage), nil
}

type deploymentTransitionReceiptReader interface {
	SelectDeploymentTransitionReceipt(context.Context, string, int64) (entity.DeploymentTransitionReceipt, error)
}

func (manager *OperationManager) updateOnce(operation entity.InferenceModelDeploymentOperation) error {
	ctx, cancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
	defer cancel()
	return manager.repository.UpdateInferenceModelDeploymentOperation(ctx, operation)
}

func (manager *OperationManager) requireAudit() error {
	if manager.audit == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return manager.audit.RequireAvailable()
}

func (manager *OperationManager) admissionWriterMode() string {
	mode := strings.TrimSpace(manager.config.AdmissionWriterMode)
	if mode == "" {
		return medlog.WriterA5
	}
	return mode
}

func (manager *OperationManager) mapAdmissionErr(err error) error {
	if err == nil {
		return nil
	}
	switch err.Error() {
	case medlog.ReasonAdmissionInFlight,
		medlog.ReasonAdmissionExpired,
		medlog.ReasonCheckFailed,
		medlog.ReasonWriterFenced,
		apiError.InferenceDeploymentAuditUnavailable:
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	default:
		return err
	}
}

func (manager *OperationManager) admitStart(ctx context.Context, operationID string) (bool, error) {
	if manager.config.Admission == nil {
		return false, nil
	}
	if err := manager.config.Admission.AdmitDeploymentStart(ctx, operationID, manager.admissionWriterMode()); err != nil {
		return false, manager.mapAdmissionErr(err)
	}
	return true, nil
}

func (manager *OperationManager) confirmStart(ctx context.Context, operationID string) (time.Time, error) {
	if manager.config.Admission == nil {
		return time.Time{}, nil
	}
	expiresAt, err := manager.config.Admission.ConfirmDeploymentStart(ctx, operationID, manager.admissionWriterMode())
	if err != nil {
		return time.Time{}, manager.mapAdmissionErr(err)
	}
	return expiresAt, nil
}

func (manager *OperationManager) completeStartAdmission(ctx context.Context, operationID string) error {
	if manager.config.Admission == nil {
		return nil
	}
	if err := manager.config.Admission.CompleteDeploymentStart(ctx, operationID); err != nil {
		return manager.mapAdmissionErr(err)
	}
	return nil
}

func (manager *OperationManager) abortStartAdmission(ctx context.Context, operationID string) error {
	if manager.config.Admission == nil {
		return nil
	}
	return manager.config.Admission.AbortDeploymentStart(ctx, operationID)
}

func (manager *OperationManager) rejectStartAdmission(ctx context.Context, operationID string) error {
	if manager.config.Admission == nil {
		return nil
	}
	return manager.config.Admission.RejectDeploymentStart(ctx, operationID)
}

// Keep even unexpired admissions in the index so generic startup and
// deferred handlers cannot bypass the owner's lease.
func (manager *OperationManager) uncertainStarts(ctx context.Context) (map[string]medlog.AdmissionRecord, error) {
	if manager.config.Admission == nil {
		return nil, nil
	}
	rows, err := manager.config.Admission.ListUncertainAdmissions(ctx)
	if err != nil {
		return nil, err
	}
	index := make(map[string]medlog.AdmissionRecord, len(rows))
	for _, adm := range rows {
		index[adm.OperationID] = adm
	}
	return index, nil
}

// ReconcileUncertainAdmissions cleans up firestore_uncertain admissions using
// durable Firestore receipts/operations. A missing operation does NOT prove
// that a commit cannot still arrive — those rows stay unresolved and continue
// blocking BeginQuiesce/Activate until observed or operator-resolved.
func (manager *OperationManager) ReconcileUncertainAdmissions(ctx context.Context) error {
	if manager == nil || manager.config.Admission == nil {
		return nil
	}
	uncertain, err := manager.config.Admission.ListUncertainAdmissions(ctx)
	if err != nil {
		return err
	}
	var joined error
	for _, adm := range uncertain {
		if err := manager.reconcileOneUncertainAdmission(ctx, adm); err != nil {
			joined = errors.Join(joined, err)
		}
	}
	return joined
}

func (manager *OperationManager) reconcileOneUncertainAdmission(
	ctx context.Context,
	adm medlog.AdmissionRecord,
) error {
	// Confirmation precedes Firestore create, so an uncertain row alone
	// is not proof of a crash. Only the store clock can retire the owner.
	if !adm.RecoveryReady || manager.isActiveRun(adm.OperationID) {
		return nil
	}
	live, err := manager.repository.SelectInferenceModelDeploymentOperation(ctx, adm.OperationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			// Do not resolve: a late commit may still appear after a timeout.
			return nil
		}
		return err
	}
	if manager.auditBlocksOperation(ctx, live) {
		manager.rememberDeferredInterrupt(live)
		return nil
	}
	if !live.Terminal() {
		if manager.isActiveRun(live.ID) {
			return nil
		}
		// Ensure initial audit exists (idempotent on A5), then interrupt so the
		// model lock is released without Docker replay.
		if auditErr := manager.recordAuditWithRetry(live); auditErr != nil {
			manager.rememberDeferredInterrupt(live)
			return auditErr
		}
		done, interruptErr := manager.interruptNonTerminal(live)
		if interruptErr != nil {
			manager.rememberDeferredInterrupt(live)
			return interruptErr
		}
		if !done {
			manager.rememberDeferredInterrupt(live)
			return nil
		}
	} else if auditErr := manager.recordAuditWithRetry(live); auditErr != nil {
		manager.rememberDeferredInterrupt(live)
		return auditErr
	}
	completeCtx, completeCancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
	completeErr := manager.config.Admission.CompleteRecoveredDeploymentStart(completeCtx, adm.OperationID)
	completeCancel()
	if completeErr != nil {
		return completeErr
	}
	manager.clearDeferredInterrupt(adm.OperationID)
	return nil
}

func attributionFromOperation(operation entity.InferenceModelDeploymentOperation) DeploymentAuditAttribution {
	return DeploymentAuditAttribution{
		RequestingHuman:    operation.RequestingHuman,
		AgentID:            operation.AgentID,
		EffectivePrincipal: operation.EffectivePrincipal,
		ApproverID:         operation.ApproverID,
		DelegatedHuman:     operation.DelegatedHuman,
		Origin:             operation.AttributionOrigin,
	}
}

// RecordDenied appends an authorization denial before a durable operation exists.
func (manager *OperationManager) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
) error {
	if manager.audit == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	attr := AttributionFromContext(ctx, "", false)
	if err := manager.audit.RecordDenied(ctx, tenantID, registrationID, reasonCode, attr); err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

// ObserveUnknownHostChange records an unattributed host observation.
func (manager *OperationManager) ObserveUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed entity.InferenceModelDeployment,
) error {
	if manager.audit == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := manager.audit.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, observed); err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (manager *OperationManager) recordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAuditAttribution,
) error {
	if manager.audit == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := manager.audit.RecordDenied(ctx, tenantID, registrationID, reasonCode, attr); err != nil {
		log.Printf("[model-deployment] event=audit_denied_failed tenant_id=%s model_id=%s err=%v", tenantID, registrationID, err)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (manager *OperationManager) recordAudit(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if manager.audit == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	attr := attributionFromOperation(operation)
	if err := manager.audit.RecordTransition(ctx, operation, attr); err != nil {
		log.Printf(
			"[model-deployment] event=audit_persist_failed deployment_id=%s sequence=%d err=%v",
			operation.ID, operation.Sequence, err,
		)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (manager *OperationManager) recordAuditWithRetry(operation entity.InferenceModelDeploymentOperation) error {
	err := manager.recordAuditOnce(operation)
	for attempt, delay := range manager.config.TerminalRetryDelays {
		if err == nil {
			return nil
		}
		log.Printf(
			"[model-deployment] event=audit_persist_retry deployment_id=%s sequence=%d attempt=%d err=%v",
			operation.ID, operation.Sequence, attempt+1, err,
		)
		manager.sleep(delay)
		err = manager.recordAuditOnce(operation)
	}
	return err
}

func (manager *OperationManager) recordAuditOnce(operation entity.InferenceModelDeploymentOperation) error {
	ctx, cancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
	defer cancel()
	return manager.recordAudit(ctx, operation)
}

// persistTerminal writes the terminal Firestore snapshot once (with retries),
// then retries only the audit append. Replaying Update with the same Sequence
// would conflict; append is idempotent on (operation_id, operation_seq).
// Each attempt gets its own PersistenceTimeout context so sleep between retries
// cannot exhaust a shared deadline.
func (manager *OperationManager) persistTerminal(operation entity.InferenceModelDeploymentOperation) error {
	ctx, cancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
	if err := manager.prepareAudit(ctx, operation); err != nil {
		cancel()
		return err
	}
	cancel()
	if err := manager.persistUpdate(operation); err != nil {
		failCtx, failCancel := context.WithTimeout(context.Background(), manager.config.PersistenceTimeout)
		_ = manager.handleFirestoreWriteFailure(failCtx, operation, err)
		failCancel()
		return err
	}
	if err := manager.recordAuditWithRetry(operation); err != nil {
		return err
	}
	manager.publish(operation)
	return nil
}

func (manager *OperationManager) intentWriter() (DeploymentAuditIntentWriter, bool) {
	writer, ok := manager.audit.(DeploymentAuditIntentWriter)
	return writer, ok
}

func (manager *OperationManager) prepareAudit(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	writer, ok := manager.intentWriter()
	if !ok {
		return nil
	}
	attr := attributionFromOperation(operation)
	if err := writer.PrepareTransition(ctx, operation, attr); err != nil {
		log.Printf(
			"[model-deployment] event=audit_prepare_failed deployment_id=%s sequence=%d",
			operation.ID, operation.Sequence,
		)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (manager *OperationManager) abortAudit(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	writer, ok := manager.intentWriter()
	if !ok {
		return nil
	}
	return writer.AbortTransition(ctx, operation)
}

func (manager *OperationManager) markUncertainAudit(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	writer, ok := manager.intentWriter()
	if !ok {
		return nil
	}
	return writer.MarkUncertain(ctx, operation)
}

// handleFirestoreWriteFailure classifies Firestore mutation failures.
// Definitive rejections abort the intent; timeouts/unavailable/unknown outcomes
// mark uncertain so unsafe continuation is blocked until reconciled.
func (manager *OperationManager) handleFirestoreWriteFailure(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	err error,
) error {
	if isDefinitiveFirestoreRejection(err) {
		return manager.abortAudit(ctx, operation)
	}
	return manager.markUncertainAudit(ctx, operation)
}

func isDefinitiveFirestoreRejection(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	switch err.Error() {
	case apiError.InvalidPayload,
		apiError.MissingRecord,
		apiError.ForbiddenAccess,
		apiError.UnauthorizedAccess:
		return true
	case apiError.InferenceUpgradeConflict:
		// Conflicts are definitive only when the write is known not to have
		// committed (first attempt / no prior uncertain outcome). Callers that
		// already saw an uncertain failure must prove durable state instead.
		return true
	default:
		return false
	}
}

func (manager *OperationManager) auditBlocksOperation(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) bool {
	// Fail closed when the configured recorder refuses writes (A5 FencedRecorder
	// enforces AssertWriterAllowed). Must run before Firestore / ingestion /
	// Docker recovery side effects.
	if err := manager.requireAudit(); err != nil {
		return true
	}
	writer, ok := manager.intentWriter()
	if !ok {
		// Authoritative A5 writer with an inactive gate may recover.
		return false
	}
	blocking, err := writer.BlocksUnsafeContinuation(ctx, operation)
	return err != nil || blocking
}

// ReconcileAuditIntents recovers MedLog deployment intents left open after a
// crash. It appends audit evidence only — never Docker, routing, or inference.
func (manager *OperationManager) ReconcileAuditIntents(ctx context.Context) error {
	writer, ok := manager.intentWriter()
	if !ok {
		return nil
	}
	return writer.ReconcileInterruptedWrites(ctx)
}

// publish queues a progress event for the SSE transport. It never blocks the
// deployment: the queue is drained in order by publishLoop, each publication
// bounded by PublishTimeout.
func (manager *OperationManager) publish(operation entity.InferenceModelDeploymentOperation) {
	if manager.publisher == nil || manager.publications == nil {
		return
	}
	manager.pendingPublications.Add(1)
	select {
	case manager.publications <- operation:
	default:
		manager.pendingPublications.Done()
		log.Printf(
			"[model-deployment] event=progress_publish_dropped deployment_id=%s sequence=%d",
			operation.ID, operation.Sequence,
		)
	}
}

func (manager *OperationManager) publishLoop() {
	for operation := range manager.publications {
		manager.publishNow(operation)
		manager.pendingPublications.Done()
	}
}

func (manager *OperationManager) publishNow(operation entity.InferenceModelDeploymentOperation) {
	ctx, cancel := context.WithTimeout(context.Background(), manager.config.PublishTimeout)
	defer cancel()
	if err := manager.publisher.PublishModelDeploymentOperation(ctx, operation); err != nil {
		log.Printf(
			"[model-deployment] event=progress_publish_failed deployment_id=%s sequence=%d err=%v",
			operation.ID, operation.Sequence, err,
		)
	}
}

// waitForPublications blocks until every queued publication was attempted.
func (manager *OperationManager) waitForPublications() {
	manager.pendingPublications.Wait()
}

func deploymentPublicErrorCode(err error) string {
	var upgradeErr *UpgradeError
	if errors.As(err, &upgradeErr) && upgradeErr.Err != nil {
		switch upgradeErr.Err.Error() {
		case apiError.InvalidPayload,
			apiError.MissingRecord,
			apiError.InferenceUpgradeConflict,
			apiError.InferenceUpgradeUnavailable,
			apiError.InferenceCandidateDeploymentDisabled:
			return upgradeErr.Err.Error()
		}
		if errors.Is(upgradeErr.Err, ErrModelBusy) || errors.Is(upgradeErr.Err, ErrMoveWouldChangeImage) {
			return apiError.InferenceUpgradeConflict
		}
	}
	return apiError.InferenceDeploymentFailed
}

func deploymentPublicErrorMessage(stage UpgradeStage) string {
	switch stage {
	case UpgradeStageResolveActive:
		return "The active model deployment could not be resolved."
	case UpgradeStageResolveVersion:
		return "The selected model version could not be resolved."
	case UpgradeStagePull:
		return "The selected model image could not be pulled or verified."
	case UpgradeStageCreate:
		return "The candidate model container could not be created."
	case UpgradeStageValidate:
		return "The candidate model container failed validation."
	case UpgradeStageDrain:
		return "Active inference requests could not be drained safely."
	case UpgradeStagePrepare:
		return "The candidate model could not be prepared for activation."
	case UpgradeStageActivate:
		return "The candidate model could not be activated."
	default:
		return "The model deployment failed."
	}
}
