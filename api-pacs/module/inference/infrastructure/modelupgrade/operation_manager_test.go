package modelupgrade

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type operationTestRepository struct {
	// failUpdates makes the next n updates fail as a transient Firestore error.
	failUpdates int
	// failCreate, when set, is returned from CreateInferenceModelDeploymentOperation.
	failCreate error
	// commitCreateDespiteError, when true with failCreate, applies the create
	// before returning failCreate (committed write with lost/timeout response).
	commitCreateDespiteError bool
	// failUpdateErr overrides the default FirestoreError for failUpdates.
	failUpdateErr error
	// failUpdateQueue returns errors in order for successive update attempts.
	failUpdateQueue []error
	// commitDespiteError, when true, applies the update before returning the queued error
	// (simulates a committed Firestore transaction with a lost response).
	commitDespiteError bool
	// failListNonTerminal, when set, is returned from ListNonTerminalInferenceModelDeploymentOperations.
	failListNonTerminal error

	mu           sync.Mutex
	items        map[string]entity.InferenceModelDeploymentOperation
	active       map[string]string
	updateCounts map[string]int
	receipts     map[string]map[int64]entity.DeploymentTransitionReceipt
}

func newOperationTestRepository() *operationTestRepository {
	return &operationTestRepository{
		items:        make(map[string]entity.InferenceModelDeploymentOperation),
		active:       make(map[string]string),
		updateCounts: make(map[string]int),
		receipts:     make(map[string]map[int64]entity.DeploymentTransitionReceipt),
	}
}

// strictOperationTestRepository mirrors production Firestore transition checks
// (validateDeploymentOperationUpdate) plus entity.Validate on create/update.
type strictOperationTestRepository struct {
	*operationTestRepository
}

func newStrictOperationTestRepository() *strictOperationTestRepository {
	return &strictOperationTestRepository{operationTestRepository: newOperationTestRepository()}
}

func (repository *strictOperationTestRepository) CreateInferenceModelDeploymentOperation(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if err := operation.Validate(); err != nil {
		return errors.New(apiError.InvalidPayload)
	}
	return repository.operationTestRepository.CreateInferenceModelDeploymentOperation(ctx, operation)
}

func (repository *strictOperationTestRepository) UpdateInferenceModelDeploymentOperation(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if err := operation.Validate(); err != nil {
		return errors.New(apiError.InvalidPayload)
	}
	repository.mu.Lock()
	current, exists := repository.items[operation.ID]
	repository.mu.Unlock()
	if !exists {
		return errors.New(apiError.MissingRecord)
	}
	if err := enforceProductionTransitionInvariants(current, operation); err != nil {
		return err
	}
	return repository.operationTestRepository.UpdateInferenceModelDeploymentOperation(ctx, operation)
}

// enforceProductionTransitionInvariants mirrors repository.validateDeploymentOperationUpdate.
func enforceProductionTransitionInvariants(
	current entity.InferenceModelDeploymentOperation,
	next entity.InferenceModelDeploymentOperation,
) error {
	if current.Terminal() || current.ID != next.ID || current.TenantID != next.TenantID || current.ModelID != next.ModelID ||
		current.ActorUserID != next.ActorUserID || current.CatalogVersionID != next.CatalogVersionID ||
		current.RequestedVersion != next.RequestedVersion || current.RequestedImage != next.RequestedImage ||
		current.RequestedImageDigest != next.RequestedImageDigest || !reflect.DeepEqual(current.Source, next.Source) ||
		current.ActorKind != next.ActorKind || current.ActorSubject != next.ActorSubject ||
		current.ActorSiteID != next.ActorSiteID || current.ActorServiceID != next.ActorServiceID ||
		current.ActorOnBehalfOf != next.ActorOnBehalfOf || current.ActorExpiresAt != next.ActorExpiresAt ||
		current.AuthorizedAction != next.AuthorizedAction ||
		!reflect.DeepEqual(current.ActorScopes, next.ActorScopes) ||
		!reflect.DeepEqual(current.ActorRegistrationIDs, next.ActorRegistrationIDs) ||
		current.RequestingHuman != next.RequestingHuman || current.AgentID != next.AgentID ||
		current.EffectivePrincipal != next.EffectivePrincipal || current.ApproverID != next.ApproverID ||
		current.DelegatedHuman != next.DelegatedHuman || current.AttributionOrigin != next.AttributionOrigin ||
		next.Sequence != current.Sequence+1 || next.CreatedAt != current.CreatedAt || next.UpdatedAt < current.UpdatedAt {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	if current.StartedAt > 0 && next.StartedAt != current.StartedAt {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	if current.Status == entity.InferenceModelDeploymentOperationPending {
		if next.Status != entity.InferenceModelDeploymentOperationRunning && !next.Terminal() {
			return errors.New(apiError.InferenceUpgradeConflict)
		}
	} else if current.Status == entity.InferenceModelDeploymentOperationRunning &&
		next.Status != entity.InferenceModelDeploymentOperationRunning && !next.Terminal() {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	return nil
}

func operationTestKey(tenantID, modelID string) string { return tenantID + "\x00" + modelID }

func (repository *operationTestRepository) CreateInferenceModelDeploymentOperation(
	_ context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	queued := repository.failCreate
	if queued != nil && !repository.commitCreateDespiteError {
		return queued
	}
	key := operationTestKey(operation.TenantID, operation.ModelID)
	if _, exists := repository.active[key]; exists {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	repository.items[operation.ID] = operation
	repository.active[key] = operation.ID
	repository.storeReceiptLocked(operation)
	if queued != nil {
		return queued
	}
	return nil
}

func (repository *operationTestRepository) UpdateInferenceModelDeploymentOperation(
	_ context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	var queued error
	if len(repository.failUpdateQueue) > 0 && operation.Terminal() {
		queued = repository.failUpdateQueue[0]
		repository.failUpdateQueue = repository.failUpdateQueue[1:]
	} else if repository.failUpdates > 0 && operation.Terminal() {
		repository.failUpdates--
		if repository.failUpdateErr != nil {
			queued = repository.failUpdateErr
		} else {
			queued = errors.New(apiError.FirestoreError)
		}
	}
	current, exists := repository.items[operation.ID]
	if !exists {
		return errors.New(apiError.MissingRecord)
	}
	if operation.Sequence != current.Sequence+1 {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	apply := queued == nil || repository.commitDespiteError
	if apply {
		repository.items[operation.ID] = operation
		repository.updateCounts[operation.ID]++
		repository.storeReceiptLocked(operation)
		if operation.Terminal() {
			delete(repository.active, operationTestKey(operation.TenantID, operation.ModelID))
		}
	}
	if queued != nil {
		return queued
	}
	return nil
}

func (repository *operationTestRepository) storeReceiptLocked(operation entity.InferenceModelDeploymentOperation) {
	if repository.receipts[operation.ID] == nil {
		repository.receipts[operation.ID] = make(map[int64]entity.DeploymentTransitionReceipt)
	}
	activeDigest := ""
	if operation.Active != nil {
		activeDigest = operation.Active.ImageDigest
	}
	repository.receipts[operation.ID][operation.Sequence] = entity.DeploymentTransitionReceipt{
		OperationID:      operation.ID,
		Sequence:         operation.Sequence,
		TenantID:         operation.TenantID,
		RegistrationID:   operation.ModelID,
		Status:           string(operation.Status),
		Stage:            string(operation.Stage),
		ErrorCode:        operation.ErrorCode,
		RequestedDigest:  operation.RequestedImageDigest,
		ActiveDigest:     activeDigest,
		TransitionDigest: entity.TransitionDigestFromOperation(operation),
		UpdatedAt:        operation.UpdatedAt,
	}
}

func (repository *operationTestRepository) SelectDeploymentTransitionReceipt(
	_ context.Context,
	operationID string,
	sequence int64,
) (entity.DeploymentTransitionReceipt, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	bySeq, ok := repository.receipts[operationID]
	if !ok {
		return entity.DeploymentTransitionReceipt{}, errors.New(apiError.MissingRecord)
	}
	receipt, ok := bySeq[sequence]
	if !ok {
		return entity.DeploymentTransitionReceipt{}, errors.New(apiError.MissingRecord)
	}
	return receipt, nil
}

func (repository *operationTestRepository) updateCountFor(id string) int {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return repository.updateCounts[id]
}

func (repository *operationTestRepository) SelectInferenceModelDeploymentOperation(
	_ context.Context,
	id string,
) (entity.InferenceModelDeploymentOperation, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	operation, exists := repository.items[id]
	if !exists {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.MissingRecord)
	}
	return operation, nil
}

func (repository *operationTestRepository) ListNonTerminalInferenceModelDeploymentOperations(
	context.Context,
) ([]entity.InferenceModelDeploymentOperation, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.failListNonTerminal != nil {
		return nil, repository.failListNonTerminal
	}
	operations := make([]entity.InferenceModelDeploymentOperation, 0)
	for _, operation := range repository.items {
		if !operation.Terminal() {
			operations = append(operations, operation)
		}
	}
	return operations, nil
}

func (repository *operationTestRepository) snapshot(id string) entity.InferenceModelDeploymentOperation {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return repository.items[id]
}

type operationTestExecutor func(context.Context, UpgradeRequest) (UpgradeResult, error)

func (executor operationTestExecutor) Upgrade(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
	return executor(ctx, request)
}

func operationTestVersion() entity.InferenceModelVersion {
	sourceRevision := strings.Repeat("a", 40)
	return entity.InferenceModelVersion{
		ID: "catalog-version", ModelID: "artifact-model", Version: "2.0.0",
		ImageReference: "heartwisehub/model:2.0.0", ImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status: entity.InferenceModelVersionAvailable,
		Provenance: &entity.InferenceModelProvenance{
			SourceRepository: "HeartWise-AI/pacs-ai-backend", SourceRevision: &sourceRevision,
			ModelRepository: "HeartWise-AI/model", ModelRevision: strings.Repeat("c", 40),
			WeightsPath: "weights/model.pt", WeightsSHA256: strings.Repeat("d", 64),
		},
	}
}

func operationTestRequest() StartDeploymentOperation {
	return StartDeploymentOperation{
		TenantID: "tenant-1", ModelID: "registration-1", ActorUserID: "user-1",
		Source: entity.InferenceModelDeployment{ContainerID: "old-container", ImageReference: "heartwisehub/model:1.0.0"},
		Target: operationTestVersion(),
	}
}

func newControlledOperationManager(
	t *testing.T,
	repository *operationTestRepository,
	executor DeploymentExecutor,
) (*OperationManager, *func()) {
	return newControlledOperationManagerWithPublisher(t, repository, executor, nil)
}

type availableTestAudit struct{}

func (availableTestAudit) RequireAvailable() error { return nil }

func (availableTestAudit) RecordTransition(
	context.Context,
	entity.InferenceModelDeploymentOperation,
	DeploymentAuditAttribution,
) error {
	return nil
}

func (availableTestAudit) RecordDenied(context.Context, string, string, string, DeploymentAuditAttribution) error {
	return nil
}

func (availableTestAudit) RecordUnknownHostChange(
	context.Context, string, string, string, entity.InferenceModelDeployment,
) error {
	return nil
}

func newControlledOperationManagerWithPublisher(
	t *testing.T,
	repository *operationTestRepository,
	executor DeploymentExecutor,
	publisher DeploymentOperationPublisher,
) (*OperationManager, *func()) {
	t.Helper()
	manager, err := NewOperationManagerWithAudit(repository, executor, publisher, availableTestAudit{}, OperationManagerConfig{
		OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-1" }
	manager.sleep = func(time.Duration) {}
	var queued func()
	manager.launch = func(run func()) { queued = run }
	return manager, &queued
}

type recordingDeploymentOperationPublisher struct {
	mu         sync.Mutex
	operations []entity.InferenceModelDeploymentOperation
}

func (publisher *recordingDeploymentOperationPublisher) PublishModelDeploymentOperation(
	_ context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	publisher.operations = append(publisher.operations, operation)
	return nil
}

func (publisher *recordingDeploymentOperationPublisher) sequences() []int64 {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	sequences := make([]int64, 0, len(publisher.operations))
	for _, operation := range publisher.operations {
		sequences = append(sequences, operation.Sequence)
	}
	return sequences
}

func TestOperationManagerDetachesFromRequestAndPersistsEveryStage(t *testing.T) {
	repository := newOperationTestRepository()
	executor := operationTestExecutor(func(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
		if request.OperationID != "operation-1" {
			t.Fatalf("missing deployment identity: %q", request.OperationID)
		}
		if ctx.Err() != nil {
			t.Fatalf("background deployment inherited caller cancellation: %v", ctx.Err())
		}
		stages := []UpgradeStage{
			UpgradeStageResolveActive, UpgradeStageResolveVersion, UpgradeStagePull, UpgradeStageCreate,
			UpgradeStageValidate, UpgradeStageDrain, UpgradeStagePrepare, UpgradeStageActivate,
		}
		for _, stage := range stages {
			if err := request.OnStage(ctx, stage); err != nil {
				return UpgradeResult{}, err
			}
		}
		return UpgradeResult{
			Active: entity.InferenceModelDeployment{
				ContainerID: "new-container", ImageReference: "heartwisehub/model:2.0.0",
			},
			ContainerName:  "model-candidate",
			CleanupWarning: "stop_failed",
		}, nil
	})
	publisher := &recordingDeploymentOperationPublisher{}
	manager, queued := newControlledOperationManagerWithPublisher(t, repository, executor, publisher)
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	operation, err := manager.Start(callerCtx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	cancelCaller()
	if *queued == nil {
		t.Fatal("deployment was not scheduled")
	}
	(*queued)()

	completed := repository.snapshot(operation.ID)
	if completed.Status != entity.InferenceModelDeploymentOperationCompleted || completed.Stage != UpgradeStageActivate ||
		completed.Sequence != 10 || completed.Active == nil || completed.Active.ContainerID != "new-container" ||
		completed.CleanupWarning != "stop_failed" {
		t.Fatalf("completed operation = %+v", completed)
	}
	expectedSequences := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	manager.waitForPublications()
	actualSequences := publisher.sequences()
	if len(actualSequences) != len(expectedSequences) {
		t.Fatalf("published sequences = %v", actualSequences)
	}
	for index := range expectedSequences {
		if actualSequences[index] != expectedSequences[index] {
			t.Fatalf("published sequences = %v", actualSequences)
		}
	}
}

func TestOperationManagerRejectsConcurrentDeploymentForSameModel(t *testing.T) {
	repository := newOperationTestRepository()
	manager, _ := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		return UpgradeResult{}, nil
	}))
	if _, err := manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatal(err)
	}
	manager.newID = func() string { return "operation-2" }
	if _, err := manager.Start(context.Background(), operationTestRequest()); err == nil || err.Error() != apiError.InferenceUpgradeConflict {
		t.Fatalf("concurrent deployment returned %v", err)
	}
}

func TestOperationManagerRecordsSafeRollbackFailureState(t *testing.T) {
	repository := newOperationTestRepository()
	executor := operationTestExecutor(func(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
		if err := request.OnStage(ctx, UpgradeStageResolveActive); err != nil {
			return UpgradeResult{}, err
		}
		if err := request.OnStage(ctx, UpgradeStageDrain); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{}, &UpgradeError{
			Stage: UpgradeStageDrain, Err: errors.New("registry secret=do-not-expose"), RollbackAttempted: true,
		}
	})
	manager, queued := newControlledOperationManager(t, repository, executor)
	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	(*queued)()
	failed := repository.snapshot(operation.ID)
	if failed.Status != entity.InferenceModelDeploymentOperationRolledBack || failed.ErrorCode != apiError.InferenceDeploymentFailed {
		t.Fatalf("failed operation = %+v", failed)
	}
	if strings.Contains(failed.ErrorMessage, "secret") || failed.RollbackError != "" {
		t.Fatalf("unsafe failure details = %+v", failed)
	}
}

func TestInterruptedIngestionHoldsDeploymentLockUntilRecovery(t *testing.T) {
	repo := newOperationTestRepository()
	manager, queued := newControlledOperationManager(t, repo, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		t.Fatal("recovery must not restart the deployment")
		return UpgradeResult{}, nil
	}))
	op, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	op.Stage, op.Status = UpgradeStageDrain, entity.InferenceModelDeploymentOperationRunning
	op.Sequence++
	if err := repo.UpdateInferenceModelDeploymentOperation(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	manager.config.RecoverIngestion = func(ctx context.Context, pending entity.InferenceModelDeploymentOperation) (int, error) {
		if pending.ID != op.ID || pending.Stage != UpgradeStageDrain || ctx.Err() != nil {
			t.Fatalf("invalid interrupted operation: %+v", pending)
		}
		return 0, errors.New("sensitive details")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := manager.ReconcileInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if repo.snapshot(op.ID).Terminal() {
		t.Fatal("model lock released before recovery")
	}
	(*queued)()
	got := repo.snapshot(op.ID)
	if got.Status != entity.InferenceModelDeploymentOperationInterrupted || !strings.Contains(got.ErrorMessage, "operator review") ||
		strings.Contains(got.ErrorMessage, "sensitive") {
		t.Fatalf("expected safe operator warning: %+v", got)
	}
}

func TestOperationManagerReconcilesInterruptedOperationsAndReleasesConflict(t *testing.T) {
	repository := newOperationTestRepository()
	manager, _ := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		return UpgradeResult{}, nil
	}))
	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if err = manager.ReconcileInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	interrupted := repository.snapshot(operation.ID)
	if interrupted.Status != entity.InferenceModelDeploymentOperationInterrupted ||
		interrupted.ErrorCode != apiError.InferenceDeploymentInterrupted || !interrupted.Terminal() {
		t.Fatalf("interrupted operation = %+v", interrupted)
	}
	manager.newID = func() string { return "operation-2" }
	if _, err = manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatalf("reconciled lock remained active: %v", err)
	}
}

func TestOperationManagerGetEnforcesTenantAndModelScope(t *testing.T) {
	repository := newOperationTestRepository()
	manager, _ := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		return UpgradeResult{}, nil
	}))
	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = manager.Get(context.Background(), "tenant-1", "registration-1", operation.ID); err != nil {
		t.Fatal(err)
	}
	for _, scope := range [][2]string{{"tenant-2", "registration-1"}, {"tenant-1", "registration-2"}} {
		if _, err = manager.Get(context.Background(), scope[0], scope[1], operation.ID); err == nil || err.Error() != apiError.MissingRecord {
			t.Fatalf("cross-scope lookup returned %v", err)
		}
	}
}

// A transient failure of the terminal write must be retried: that write also
// releases the per-model lock (Codex review on #386).
func TestOperationManagerRetriesTheTerminalWrite(t *testing.T) {
	repository := newOperationTestRepository()
	repository.failUpdates = 2
	manager, queued := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		return UpgradeResult{Active: entity.InferenceModelDeployment{ContainerID: "new-container"}}, nil
	}))
	var waits []time.Duration
	manager.sleep = func(delay time.Duration) { waits = append(waits, delay) }

	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	(*queued)()

	completed := repository.snapshot(operation.ID)
	if completed.Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatalf("operation after transient terminal failures = %+v", completed)
	}
	if len(waits) != 2 {
		t.Fatalf("retry waits = %v, want 2", waits)
	}
	if active, err := manager.HasActiveDeployment(context.Background()); err != nil || active {
		t.Fatalf("HasActiveDeployment = %v, %v after completion", active, err)
	}
}

type blockingDeploymentOperationPublisher struct {
	release chan struct{}
	calls   chan int64
}

func (publisher *blockingDeploymentOperationPublisher) PublishModelDeploymentOperation(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	publisher.calls <- operation.Sequence
	select {
	case <-publisher.release:
	case <-ctx.Done():
	}
	return nil
}

// A stuck SSE transport must not slow the deployment itself (Codex review on
// #387): publication happens off the deployment's path.
func TestOperationManagerDoesNotWaitForAStuckPublisher(t *testing.T) {
	repository := newOperationTestRepository()
	publisher := &blockingDeploymentOperationPublisher{release: make(chan struct{}), calls: make(chan int64, 64)}
	manager, queued := newControlledOperationManagerWithPublisher(t, repository, operationTestExecutor(func(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
		for _, stage := range []UpgradeStage{UpgradeStageActivate} {
			if err := request.OnStage(ctx, stage); err != nil {
				return UpgradeResult{}, err
			}
		}
		return UpgradeResult{Active: entity.InferenceModelDeployment{ContainerID: "new-container"}}, nil
	}), publisher)

	done := make(chan struct{})
	go func() {
		defer close(done)
		operation, err := manager.Start(context.Background(), operationTestRequest())
		if err != nil {
			t.Error(err)
			return
		}
		(*queued)()
		if status := repository.snapshot(operation.ID).Status; status != entity.InferenceModelDeploymentOperationCompleted {
			t.Errorf("status = %s", status)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deployment waited for the stuck publisher")
	}
	close(publisher.release)
	manager.waitForPublications()
	if got := len(publisher.calls); got != 3 {
		t.Fatalf("publications = %d, want 3 (accepted, stage, completed)", got)
	}
}

func TestOperationManagerReportsActiveDeployment(t *testing.T) {
	repository := newOperationTestRepository()
	manager, _ := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		return UpgradeResult{}, nil
	}))
	if active, err := manager.HasActiveDeployment(context.Background()); err != nil || active {
		t.Fatalf("before start: %v, %v", active, err)
	}
	if _, err := manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatal(err)
	}
	if active, err := manager.HasActiveDeployment(context.Background()); err != nil || !active {
		t.Fatalf("after start: %v, %v", active, err)
	}
}

func TestOperationManagerReauthFailsWhenActorLosesPermission(t *testing.T) {
	repository := newOperationTestRepository()
	upgraded := false
	manager, queued := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		upgraded = true
		return UpgradeResult{}, nil
	}))
	manager.config.AuthorizeActor = func(context.Context, entity.InferenceModelDeploymentOperation) error {
		return errors.New(apiError.ForbiddenAccess)
	}
	if _, err := manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatal(err)
	}
	if queued == nil || *queued == nil {
		t.Fatal("expected queued run")
	}
	(*queued)()
	if upgraded {
		t.Fatal("upgrade ran after authorization failure")
	}
	operation, err := repository.SelectInferenceModelDeploymentOperation(context.Background(), "operation-1")
	if err != nil {
		t.Fatal(err)
	}
	if operation.Status != entity.InferenceModelDeploymentOperationFailed {
		t.Fatalf("status = %s, want failed", operation.Status)
	}
}
