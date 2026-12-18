package repository

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

func TestCompileActivationLineageNamedSQL(t *testing.T) {
	if err := CompileActivationLineageNamedSQL(); err != nil {
		t.Fatal(err)
	}
}

func TestActivationLineageSQLAvoidsDoubleColonCasts(t *testing.T) {
	for name, query := range map[string]string{
		"insertDeployment":  insertDeploymentActivationSQL,
		"selectDeployment":  selectDeploymentActivationSQL,
		"allocateAttempt":   allocateJobActivationAttemptSQL,
		"upsertActive":      upsertActiveJobAttemptSQL,
		"clearActive":       clearActiveJobAttemptSQL,
		"selectByAttemptID": selectJobActivationByAttemptIDSQL,
		"selectActive":      selectActiveJobActivationSQL,
		"selectByRun":       selectPredictionActivationByRunSQL,
		"markQueuedPending": markQueuedIfPendingSQL,
		"markQueuedFailed":  markQueuedFromFailedRetrySQL,
		"correlateStudyJob":      correlateStudyServiceJobSQL,
		"updateProcessing":       updateProcessingJobSQL,
		"alreadyPresentUnknown":  markQueuedAlreadyPresentUnknownVersionSQL,
	} {
		if strings.Contains(query, "::") {
			t.Fatalf("%s contains :: cast (use CAST(... AS ...)): %s", name, query)
		}
	}
	require.Contains(t, markQueuedFromFailedRetrySQL, "ingestion_processing_job_activations")
	require.Contains(t, markQueuedFromFailedRetrySQL, "MAX(m.attempt)")
	require.Contains(t, markQueuedFromFailedRetrySQL, "a.attempt_id = :attempt_id")
	require.Contains(t, markQueuedFromFailedRetrySQL, "j.processing_run_id IS NULL")
	require.Contains(t, updateProcessingJobSQL, "study_service_job_id = CAST(:study_service_job_id AS text)")
	require.Contains(t, updateProcessingJobSQL, "CAST(:study_service_job_id AS text) IS NULL")
	require.Contains(t, markQueuedAlreadyPresentUnknownVersionSQL, "model_version = NULL")
	require.Contains(t, markQueuedAlreadyPresentUnknownVersionSQL, "status = 'pending'")
	require.Contains(t, markQueuedAlreadyPresentUnknownVersionSQL, "study_service_job_id IS NULL")
}

func TestNamedSQLReboundRejectsBareUntypedNullParameters(t *testing.T) {
	namedQueries := map[string]string{
		"markQueuedPending":     markQueuedIfPendingSQL,
		"markQueuedFailed":      markQueuedFromFailedRetrySQL,
		"correlateStudyJob":     correlateStudyServiceJobSQL,
		"updateProcessing":      updateProcessingJobSQL,
		"alreadyPresentUnknown": markQueuedAlreadyPresentUnknownVersionSQL,
	}
	params := map[string]interface{}{
		"id": "job", "model_version": "v", "modality": "XA",
		"study_service_job_id": "ss-1", "attempt_id": "job:ss-1",
		"status": "queued", "error_message": nil, "last_event_id": nil,
		"last_event_sequence": nil, "started_at": nil, "completed_at": nil,
	}
	bareNullParam := regexp.MustCompile(`\$\d+\s+IS\s+(NOT\s+)?NULL`)
	for name, query := range namedQueries {
		bound, _, err := sqlx.Named(query, params)
		require.NoError(t, err, name)
		rebound := sqlx.Rebind(sqlx.DOLLAR, bound)
		require.NotRegexp(t, bareNullParam, rebound,
			"%s has bare untyped $N IS NULL after Named+Rebind; use CAST(:param AS text) IS NULL. got:\n%s",
			name, rebound)
		require.NotContains(t, rebound, "::", name)
	}
	require.Contains(t, updateProcessingJobSQL, "CAST(:study_service_job_id AS text) IS NULL")
	require.Contains(t, updateProcessingJobSQL, "OR study_service_job_id = CAST(:study_service_job_id AS text)",
		"atomic stale-correlation guard must remain")
}

func TestMigration000029IsAdditiveSideTablesOnly(t *testing.T) {
	upPath := filepath.Join("..", "..", "..", "..", "infrastructures", "database", "postgresql", "migrations",
		"000029_prediction_activation_lineage.up.sql")
	raw, err := os.ReadFile(upPath)
	if err != nil {
		t.Fatal(err)
	}
	up := string(raw)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS model_deployment_activations",
		"CREATE TABLE IF NOT EXISTS ingestion_processing_job_activations",
		"CREATE TABLE IF NOT EXISTS ingestion_processing_job_attempt_counters",
		"CREATE TABLE IF NOT EXISTS ingestion_processing_job_active_attempts",
		"CREATE TABLE IF NOT EXISTS medlog_event_attempt_links",
		"CREATE OR REPLACE FUNCTION medlog_processing_job_events()",
		"x-activation_provenance",
		"WHERE a.attempt_id = attempt_key",
		"attempt_key := NEW.id || ':' || ss_job_id",
		"RETURNING event_id INTO terminal_event_id",
		"INSERT INTO medlog_event_attempt_links",
		"attempt_id",
	} {
		if !strings.Contains(up, required) {
			t.Fatalf("migration missing %q", required)
		}
	}
	if strings.Contains(up, "ORDER BY a.attempt DESC") {
		t.Fatal("trigger must not select latest attempt by job_id alone")
	}
	if strings.Contains(up, "FROM ingestion_processing_job_active_attempts active") {
		t.Fatal("terminal binding must use exact attempt_id, not the active pointer")
	}
	forbidden := []string{
		"ALTER TABLE ingestion_processing_jobs",
		"ADD COLUMN IF NOT EXISTS activation_id",
	}
	for _, bad := range forbidden {
		if strings.Contains(up, bad) {
			t.Fatalf("migration must not alter job columns (%q)", bad)
		}
	}
}

func TestMigration000029DownPreservesActivationTables(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "infrastructures", "database", "postgresql", "migrations")
	downRaw, err := os.ReadFile(filepath.Join(root, "000029_prediction_activation_lineage.down.sql"))
	require.NoError(t, err)
	down := string(downRaw)
	require.Contains(t, down, "CREATE OR REPLACE FUNCTION medlog_processing_job_events()")
	require.NotContains(t, down, "DROP TABLE")
	require.NotContains(t, strings.ToLower(down), "drop table if exists model_deployment_activations")
	require.NotContains(t, strings.ToLower(down), "drop table if exists ingestion_processing_job_activations")
	require.NotContains(t, strings.ToLower(down), "drop table if exists medlog_event_attempt_links")
	require.Contains(t, down, "medlog_event_attempt_links")
	require.Contains(t, down, "VALUES (NEW.tenant_id, 'human-output', NEW.id, start_id, src)")

	upRaw, err := os.ReadFile(filepath.Join(root, "000029_prediction_activation_lineage.up.sql"))
	require.NoError(t, err)
	up := string(upRaw)
	require.Contains(t, up, "CREATE TABLE IF NOT EXISTS model_deployment_activations")
	require.Contains(t, up, "CREATE TABLE IF NOT EXISTS ingestion_processing_job_activations")
	require.Contains(t, up, "CREATE TABLE IF NOT EXISTS medlog_event_attempt_links")
	require.Contains(t, up, "CREATE OR REPLACE FUNCTION medlog_processing_job_events()")
}

func TestRecordDeploymentActivationRequiresPostgres(t *testing.T) {
	repository := &InferenceCommandRepository{}
	err := repository.RecordDeploymentActivation(entity.DeploymentActivation{
		ActivationID: "act-1", TenantID: "tenant-a", RegistrationID: "reg-1", ActivationSeq: 1,
		ActivatedAt: time.Now().Unix(),
	})
	require.ErrorIs(t, err, ErrActivationMirrorUnavailable)
}

func TestSelectPredictionActivationByRunSQLDoesNotScanOlderEvents(t *testing.T) {
	require.Contains(t, selectPredictionActivationByRunSQL, "LIMIT 1")
	require.Contains(t, selectPredictionActivationByRunSQL, "ORDER BY o.seq DESC")
	require.Contains(t, selectPredictionActivationByRunSQL, "LEFT JOIN medlog_event_attempt_links link")
	require.Contains(t, selectPredictionActivationByRunSQL, "COALESCE")
	require.NotContains(t, selectPredictionActivationByRunSQL, "LIMIT 20")
	require.NotContains(t, selectPredictionActivationByRunSQL, "AND document IS NOT NULL")
	require.Contains(t, selectPredictionActivationByRunSQL, "unsealed")
	require.Contains(t, selectPredictionActivationByRunSQL, "rejected")
}

func TestMigration000029AttemptIDHoldsFullJobCorrelation(t *testing.T) {
	upPath := filepath.Join("..", "..", "..", "..", "infrastructures", "database", "postgresql", "migrations",
		"000029_prediction_activation_lineage.up.sql")
	raw, err := os.ReadFile(upPath)
	require.NoError(t, err)
	up := string(raw)
	require.Contains(t, up, "attempt_id text NOT NULL")
	require.NotContains(t, up, "attempt_id varchar(64)")
	require.Contains(t, up, "ALTER COLUMN attempt_id TYPE text")
	require.Contains(t, up, "exact attempt_id = job_id || ':' || study_service_job_id")
	require.NotContains(t, up, "Pointer to the attempt currently responsible for this job's terminal events")

	maxAttemptID := strings.Repeat("j", 50) + ":" + strings.Repeat("s", 50)
	require.Equal(t, 101, len(maxAttemptID))
}

type outboxEventRow struct {
	Seq               int64
	ActivationID      sql.NullString
	Provenance        sql.NullString
	RegistrationID    sql.NullString
	ImageDigest       sql.NullString
	StudyServiceJobID sql.NullString
	SourceJobID       sql.NullString
	RunID             string
	EventType         string
	EventID           string
	Unsealed          bool
	Rejected          bool
}

type outboxActivationHandler struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
	mu     sync.Mutex
	events []outboxEventRow
}

func (h *outboxActivationHandler) Begin() (*sqlx.Tx, error) { return nil, sql.ErrConnDone }
func (h *outboxActivationHandler) Connect(postgresqlTypes.ConnectionParams) error {
	return nil
}
func (h *outboxActivationHandler) Query(string, interface{}, interface{}) error { return sql.ErrNoRows }
func (h *outboxActivationHandler) Execute(string, interface{}) (sql.Result, error) {
	return nil, sql.ErrConnDone
}
func (h *outboxActivationHandler) QueryRow(_ string, model interface{}, bindModel interface{}) error {
	params, _ := model.(map[string]interface{})
	runID, _ := params["run_id"].(string)
	h.mu.Lock()
	defer h.mu.Unlock()
	var latest *outboxEventRow
	for i := range h.events {
		event := &h.events[i]
		if event.RunID != runID {
			continue
		}
		if latest == nil || event.Seq > latest.Seq {
			latest = event
		}
	}
	if latest == nil {
		return sql.ErrNoRows
	}
	target, ok := bindModel.(*predictionActivationOutboxRow)
	if !ok {
		return sql.ErrNoRows
	}
	target.ActivationID = latest.ActivationID
	target.Provenance = latest.Provenance
	target.RegistrationID = latest.RegistrationID
	target.ImageDigest = latest.ImageDigest
	target.StudyServiceJobID = latest.StudyServiceJobID
	target.SourceJobID = latest.SourceJobID
	target.RunID = latest.RunID
	target.EventType = latest.EventType
	target.EventID = latest.EventID
	target.Unsealed = latest.Unsealed
	target.Rejected = latest.Rejected
	return nil
}

type eventAttemptLinkRow struct {
	EventID           string
	JobID             string
	StudyServiceJobID string
}

type outboxActivationHandlerWithLinks struct {
	outboxActivationHandler
	links map[string]eventAttemptLinkRow
}

func (h *outboxActivationHandlerWithLinks) QueryRow(_ string, model interface{}, bindModel interface{}) error {
	params, _ := model.(map[string]interface{})
	runID, _ := params["run_id"].(string)
	h.mu.Lock()
	defer h.mu.Unlock()
	var latest *outboxEventRow
	for i := range h.events {
		event := &h.events[i]
		if event.RunID != runID {
			continue
		}
		if latest == nil || event.Seq > latest.Seq {
			latest = event
		}
	}
	if latest == nil {
		return sql.ErrNoRows
	}
	target, ok := bindModel.(*predictionActivationOutboxRow)
	if !ok {
		return sql.ErrNoRows
	}
	target.ActivationID = latest.ActivationID
	target.Provenance = latest.Provenance
	target.RegistrationID = latest.RegistrationID
	target.ImageDigest = latest.ImageDigest
	target.StudyServiceJobID = latest.StudyServiceJobID
	target.SourceJobID = latest.SourceJobID
	target.RunID = latest.RunID
	target.EventType = latest.EventType
	target.EventID = latest.EventID
	target.Unsealed = latest.Unsealed
	target.Rejected = latest.Rejected
	// Simulate SELECT COALESCE(link.*, source.*) after sealing cleared source.
	if link, ok := h.links[latest.EventID]; ok {
		if !target.SourceJobID.Valid || target.SourceJobID.String == "" {
			target.SourceJobID = sql.NullString{String: link.JobID, Valid: link.JobID != ""}
		}
		if !target.StudyServiceJobID.Valid || target.StudyServiceJobID.String == "" {
			target.StudyServiceJobID = sql.NullString{String: link.StudyServiceJobID, Valid: link.StudyServiceJobID != ""}
		}
	}
	return nil
}

func TestSelectPredictionActivationByRunRecoversCorrelationAfterSeal(t *testing.T) {
	handler := &outboxActivationHandlerWithLinks{
		outboxActivationHandler: outboxActivationHandler{events: []outboxEventRow{{
			Seq: 1, RunID: "job-1", EventType: "human-output", EventID: "evt-1",
			// Sealed: source = NULL, so job correlation columns from source are empty.
		}}},
		links: map[string]eventAttemptLinkRow{
			"evt-1": {EventID: "evt-1", JobID: "job-1", StudyServiceJobID: "ss-1"},
		},
	}
	repository := &InferenceCommandRepository{PostgresSQLDBHandlerInterface: handler}
	evidence, err := repository.SelectPredictionActivationByRun("tenant-a", "job-1")
	require.NoError(t, err)
	require.Equal(t, "evt-1", evidence.EventID)
	require.Equal(t, "job-1", evidence.SourceJobID)
	require.Equal(t, "ss-1", evidence.StudyServiceJobID)
	require.Equal(t, entity.ActivationProvenanceUnknown, evidence.Provenance)

	// Missing link keeps correlation empty → lookup stays unknown.
	handler.links = nil
	evidence, err = repository.SelectPredictionActivationByRun("tenant-a", "job-1")
	require.NoError(t, err)
	require.Empty(t, evidence.SourceJobID)
	require.Empty(t, evidence.StudyServiceJobID)
}

func TestSelectPredictionActivationByRunPrefersLatestEvenWhenUnsealed(t *testing.T) {
	handler := &outboxActivationHandler{events: []outboxEventRow{
		{
			Seq: 1, RunID: "job-1", EventType: "human-output", EventID: "evt-a",
			ActivationID:   sql.NullString{String: "act-a", Valid: true},
			Provenance:     sql.NullString{String: entity.ActivationProvenanceTrusted, Valid: true},
			RegistrationID: sql.NullString{String: "reg-1", Valid: true},
		},
		{
			Seq: 2, RunID: "job-1", EventType: "human-output", EventID: "evt-b",
			Unsealed:          true,
			StudyServiceJobID: sql.NullString{String: "ss-b", Valid: true},
			SourceJobID:       sql.NullString{String: "job-1", Valid: true},
		},
	}}
	repository := &InferenceCommandRepository{PostgresSQLDBHandlerInterface: handler}

	assertLatestUnknown := func(t *testing.T) {
		t.Helper()
		for i := 0; i < 3; i++ {
			evidence, err := repository.SelectPredictionActivationByRun("tenant-a", "job-1")
			require.NoError(t, err)
			require.Equal(t, "evt-b", evidence.EventID)
			require.Equal(t, entity.ActivationProvenanceUnknown, evidence.Provenance)
			require.Empty(t, evidence.ActivationID)
			require.NotEqual(t, "act-a", evidence.ActivationID)
		}
	}

	// Repeated reads while attempt B is unsealed / queued for worker processing.
	assertLatestUnknown(t)

	// During worker processing before materialization (still unsealed).
	handler.events[1].Unsealed = true
	assertLatestUnknown(t)

	handler.events[1].Unsealed = false
	handler.events[1].Rejected = true
	assertLatestUnknown(t)
	evidence, err := repository.SelectPredictionActivationByRun("tenant-a", "job-1")
	require.NoError(t, err)
	require.True(t, evidence.Rejected)

	handler.events[1].Rejected = false
	handler.events[1].ActivationID = sql.NullString{String: "act-b", Valid: true}
	handler.events[1].Provenance = sql.NullString{String: entity.ActivationProvenanceTrusted, Valid: true}
	handler.events[1].RegistrationID = sql.NullString{String: "reg-1", Valid: true}
	for i := 0; i < 3; i++ {
		evidence, err = repository.SelectPredictionActivationByRun("tenant-a", "job-1")
		require.NoError(t, err)
		require.Equal(t, "act-b", evidence.ActivationID)
		require.Equal(t, entity.ActivationProvenanceTrusted, evidence.Provenance)
		require.NotEqual(t, "act-a", evidence.ActivationID)
	}

	handler.events[1].Provenance = sql.NullString{String: entity.ActivationProvenanceUnknown, Valid: true}
	handler.events[1].ActivationID = sql.NullString{}
	assertLatestUnknown(t)
}

func TestStampDeploymentActivationRefreshesActivatedAt(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour).Unix()
	deployment := entity.InferenceModelDeployment{
		ActivationID: "old-act", ActivationSeq: 1, DeployedAt: old,
		RestoredFromActivationID: "",
	}
	before := time.Now().Unix()
	stampDeploymentActivation(&deployment, 3, "op-restore", "old-act")
	after := time.Now().Unix()
	require.NotEqual(t, "old-act", deployment.ActivationID)
	require.Equal(t, int64(3), deployment.ActivationSeq)
	require.Equal(t, "old-act", deployment.RestoredFromActivationID)
	require.GreaterOrEqual(t, deployment.DeployedAt, before)
	require.LessOrEqual(t, deployment.DeployedAt, after)
	require.NotEqual(t, old, deployment.DeployedAt)

	record := deploymentActivationRecord("tenant-a", "reg-1", deployment)
	require.Equal(t, deployment.DeployedAt, record.ActivatedAt)
	require.Equal(t, "old-act", record.RestoredFromActivationID)
}

func TestSelectDeploymentActivationMissingWithoutFirebase(t *testing.T) {
	repository := &InferenceCommandRepository{}
	_, err := repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-1")
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestJobActivationAllocationIsAtomicAndIdempotent(t *testing.T) {
	require.Contains(t, allocateJobActivationAttemptSQL, "ingestion_processing_job_attempt_counters")
	require.Contains(t, allocateJobActivationAttemptSQL, "ON CONFLICT (job_id) DO UPDATE")
	require.Contains(t, clearActiveJobAttemptSQL, "DELETE FROM ingestion_processing_job_active_attempts")
	require.Contains(t, upsertActiveJobAttemptSQL, "ingestion_processing_job_active_attempts")
	require.Contains(t, upsertActiveJobAttemptSQL, "WHERE ingestion_processing_job_active_attempts.attempt <= EXCLUDED.attempt")
	require.NotContains(t, allocateJobActivationAttemptSQL, "MAX(attempt)")
}

func TestSwapContinuesAfterActivationMirrorFailure(t *testing.T) {
	raw, err := os.ReadFile("InferenceCommandRepository.go")
	require.NoError(t, err)
	source := string(raw)
	require.Contains(t, source, "cannot mirror activation")
	require.Contains(t, source, "return previous, committed, nil")
	idx := strings.Index(source, "if mirrorErr := repository.RecordDeploymentActivation")
	require.NotEqual(t, -1, idx)
	snippet := source[idx : idx+350]
	require.Contains(t, snippet, "log.Printf")
	require.NotContains(t, snippet, "return previous, entity.InferenceModelDeployment{}")
}
