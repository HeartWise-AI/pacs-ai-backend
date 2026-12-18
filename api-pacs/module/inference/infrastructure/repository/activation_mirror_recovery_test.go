package repository

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type memoryActivationMirrorDB struct {
	mu         sync.Mutex
	rows       map[string]entity.DeploymentActivation
	executeErr error
}

func newMemoryActivationMirrorDB() *memoryActivationMirrorDB {
	return &memoryActivationMirrorDB{rows: map[string]entity.DeploymentActivation{}}
}

func (h *memoryActivationMirrorDB) key(tenantID, registrationID, activationID string) string {
	return tenantID + "/" + registrationID + "/" + activationID
}

type memoryActivationMirrorHandler struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
	db *memoryActivationMirrorDB
}

func (h *memoryActivationMirrorHandler) Begin() (*sqlx.Tx, error) { return nil, sql.ErrConnDone }
func (h *memoryActivationMirrorHandler) Connect(postgresqlTypes.ConnectionParams) error {
	return nil
}
func (h *memoryActivationMirrorHandler) Query(string, interface{}, interface{}) error {
	return sql.ErrNoRows
}
func (h *memoryActivationMirrorHandler) QueryRow(_ string, model interface{}, bindModel interface{}) error {
	params, _ := model.(map[string]interface{})
	tenantID, _ := params["tenant_id"].(string)
	registrationID, _ := params["registration_id"].(string)
	activationID, _ := params["activation_id"].(string)
	h.db.mu.Lock()
	defer h.db.mu.Unlock()
	activation, ok := h.db.rows[h.db.key(tenantID, registrationID, activationID)]
	if !ok {
		return sql.ErrNoRows
	}
	row, ok := bindModel.(*deploymentActivationRow)
	if !ok {
		return sql.ErrNoRows
	}
	*row = deploymentActivationRow{
		ActivationID: activation.ActivationID, TenantID: activation.TenantID,
		RegistrationID: activation.RegistrationID, ActivationSeq: activation.ActivationSeq,
		OperationID: activation.OperationID, Generation: activation.Generation,
		CatalogVersionID: activation.CatalogVersionID, ImageDigest: activation.ImageDigest,
		ImageReference: activation.ImageReference, LocalImageID: activation.LocalImageID,
		ContainerID: activation.ContainerID, ModelName: activation.ModelName,
		ModelVersion: activation.ModelVersion, RestoredFromActivationID: activation.RestoredFromActivationID,
		ActivatedAtUnix: activation.ActivatedAt,
	}
	return nil
}
func (h *memoryActivationMirrorHandler) Execute(_ string, model interface{}) (sql.Result, error) {
	h.db.mu.Lock()
	defer h.db.mu.Unlock()
	if h.db.executeErr != nil {
		return nil, h.db.executeErr
	}
	params, _ := model.(map[string]interface{})
	activation := entity.DeploymentActivation{
		ActivationID:             params["activation_id"].(string),
		TenantID:                 params["tenant_id"].(string),
		RegistrationID:           params["registration_id"].(string),
		ActivationSeq:            params["activation_seq"].(int64),
		OperationID:              params["operation_id"].(string),
		Generation:               params["generation"].(int64),
		CatalogVersionID:         params["catalog_version_id"].(string),
		ImageDigest:              params["image_digest"].(string),
		ImageReference:           params["image_reference"].(string),
		LocalImageID:             params["local_image_id"].(string),
		ContainerID:              params["container_id"].(string),
		ModelName:                params["model_name"].(string),
		ModelVersion:             params["model_version"].(string),
		RestoredFromActivationID: params["restored_from_activation_id"].(string),
	}
	if activatedAt, ok := params["activated_at"].(time.Time); ok {
		activation.ActivatedAt = activatedAt.Unix()
	}
	h.db.rows[h.db.key(activation.TenantID, activation.RegistrationID, activation.ActivationID)] = activation
	return mirrorExecResult{}, nil
}

type mirrorExecResult struct{}

func (mirrorExecResult) LastInsertId() (int64, error) { return 0, nil }
func (mirrorExecResult) RowsAffected() (int64, error) { return 1, nil }

func TestActivationMirrorFailurePreservesFirestoreFallbackAndBackfill(t *testing.T) {
	db := newMemoryActivationMirrorDB()
	handler := &memoryActivationMirrorHandler{db: db}
	firestore := map[string]entity.DeploymentActivation{}
	activation := entity.DeploymentActivation{
		ActivationID: "act-live", ActivationSeq: 4, TenantID: "tenant-a", RegistrationID: "reg-1",
		OperationID: "op-1", Generation: 4, ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
		ActivatedAt: time.Now().Unix(),
	}
	firestore["tenant-a/reg-1/act-live"] = activation

	repository := &InferenceCommandRepository{
		PostgresSQLDBHandlerInterface: handler,
		firestoreActivationLookup: func(tenantID, registrationID, activationID string) (entity.DeploymentActivation, error) {
			got, ok := firestore[tenantID+"/"+registrationID+"/"+activationID]
			if !ok {
				return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
			}
			return got, nil
		},
	}

	// Postgres mirror write fails on the best-effort backfill — Firestore remains.
	db.executeErr = ErrActivationMirrorUnavailable
	got, err := repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, "act-live", got.ActivationID)
	require.Equal(t, activation.ImageDigest, got.ImageDigest)
	_, err = repository.selectDeploymentActivationFromPostgres("tenant-a", "reg-1", "act-live")
	require.EqualError(t, err, apiError.MissingRecord)

	// Simulated restart: wipe postgres; production SelectDeploymentActivation
	// falls back to Firestore and best-effort backfills when the mirror recovers.
	db.rows = map[string]entity.DeploymentActivation{}
	db.executeErr = nil
	afterRestart, err := repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, activation.ImageDigest, afterRestart.ImageDigest)
	require.Equal(t, activation.ActivationSeq, afterRestart.ActivationSeq)

	fromPostgres, err := repository.selectDeploymentActivationFromPostgres("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, "act-live", fromPostgres.ActivationID)
	require.Equal(t, activation.OperationID, fromPostgres.OperationID)
}

func TestSelectDeploymentActivationFallsBackOnPostgresReadError(t *testing.T) {
	activation := entity.DeploymentActivation{
		ActivationID: "act-live", ActivationSeq: 4, TenantID: "tenant-a", RegistrationID: "reg-1",
		OperationID: "op-1", Generation: 4, ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
		ActivatedAt: time.Now().Unix(),
	}
	firestore := map[string]entity.DeploymentActivation{
		"tenant-a/reg-1/act-live": activation,
	}
	backfill := newMemoryActivationMirrorDB()
	dual := &postgresReadErrorThenBackfillHandler{
		db: backfill, readErr: errors.New("connection reset by peer"),
	}
	repository := &InferenceCommandRepository{
		PostgresSQLDBHandlerInterface: dual,
		firestoreActivationLookup: func(tenantID, registrationID, activationID string) (entity.DeploymentActivation, error) {
			got, ok := firestore[tenantID+"/"+registrationID+"/"+activationID]
			if !ok {
				return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
			}
			return got, nil
		},
	}

	got, err := repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, "act-live", got.ActivationID)
	require.Equal(t, activation.ImageDigest, got.ImageDigest)

	// Synchronous best-effort backfill must have written the verified activation.
	fromPostgres, err := repository.selectDeploymentActivationFromPostgres("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, activation.ActivationSeq, fromPostgres.ActivationSeq)

	// Missing-row fallback still works (sql.ErrNoRows → Firestore).
	dual.readErr = sql.ErrNoRows
	dual.db.rows = map[string]entity.DeploymentActivation{}
	got, err = repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-missing")
	require.EqualError(t, err, apiError.MissingRecord)

	firestore["tenant-a/reg-1/act-missing"] = entity.DeploymentActivation{
		ActivationID: "act-missing", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:miss", ActivatedAt: time.Now().Unix(),
	}
	got, err = repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-missing")
	require.NoError(t, err)
	require.Equal(t, "act-missing", got.ActivationID)
}

// postgresReadErrorThenBackfillHandler injects a non-ErrNoRows read failure until a
// row exists (modeling an outage that later recovers via synchronous backfill).
type postgresReadErrorThenBackfillHandler struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
	db      *memoryActivationMirrorDB
	readErr error
}

func (h *postgresReadErrorThenBackfillHandler) Begin() (*sqlx.Tx, error) { return nil, sql.ErrConnDone }
func (h *postgresReadErrorThenBackfillHandler) Connect(postgresqlTypes.ConnectionParams) error {
	return nil
}
func (h *postgresReadErrorThenBackfillHandler) Query(string, interface{}, interface{}) error {
	return h.readErr
}
func (h *postgresReadErrorThenBackfillHandler) QueryRow(_ string, model interface{}, bindModel interface{}) error {
	params, _ := model.(map[string]interface{})
	tenantID, _ := params["tenant_id"].(string)
	registrationID, _ := params["registration_id"].(string)
	activationID, _ := params["activation_id"].(string)
	h.db.mu.Lock()
	activation, ok := h.db.rows[h.db.key(tenantID, registrationID, activationID)]
	h.db.mu.Unlock()
	if ok {
		row, ok := bindModel.(*deploymentActivationRow)
		if !ok {
			return sql.ErrNoRows
		}
		*row = deploymentActivationRow{
			ActivationID: activation.ActivationID, TenantID: activation.TenantID,
			RegistrationID: activation.RegistrationID, ActivationSeq: activation.ActivationSeq,
			OperationID: activation.OperationID, Generation: activation.Generation,
			CatalogVersionID: activation.CatalogVersionID, ImageDigest: activation.ImageDigest,
			ImageReference: activation.ImageReference, LocalImageID: activation.LocalImageID,
			ContainerID: activation.ContainerID, ModelName: activation.ModelName,
			ModelVersion: activation.ModelVersion, RestoredFromActivationID: activation.RestoredFromActivationID,
			ActivatedAtUnix: activation.ActivatedAt,
		}
		return nil
	}
	if h.readErr != nil {
		return h.readErr
	}
	return sql.ErrNoRows
}
func (h *postgresReadErrorThenBackfillHandler) Execute(_ string, model interface{}) (sql.Result, error) {
	return (&memoryActivationMirrorHandler{db: h.db}).Execute("", model)
}
