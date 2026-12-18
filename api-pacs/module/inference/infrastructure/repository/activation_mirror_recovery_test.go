package repository

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// dualPlaneActivationStore simulates the production control flow: Firestore swap
// commits first, Postgres mirror is best-effort, and lookup falls back to
// Firestore when the mirror is missing.
type dualPlaneActivationStore struct {
	mu        sync.Mutex
	firestore map[string]entity.DeploymentActivation
	postgres  map[string]entity.DeploymentActivation
	mirrorErr error
}

func newDualPlaneActivationStore() *dualPlaneActivationStore {
	return &dualPlaneActivationStore{
		firestore: map[string]entity.DeploymentActivation{},
		postgres:  map[string]entity.DeploymentActivation{},
	}
}

func (s *dualPlaneActivationStore) key(tenantID, registrationID, activationID string) string {
	return tenantID + "/" + registrationID + "/" + activationID
}

func (s *dualPlaneActivationStore) commitFirestore(activation entity.DeploymentActivation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.firestore[s.key(activation.TenantID, activation.RegistrationID, activation.ActivationID)] = activation
}

func (s *dualPlaneActivationStore) mirrorPostgres(activation entity.DeploymentActivation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mirrorErr != nil {
		return s.mirrorErr
	}
	s.postgres[s.key(activation.TenantID, activation.RegistrationID, activation.ActivationID)] = activation
	return nil
}

func (s *dualPlaneActivationStore) selectWithFallback(tenantID, registrationID, activationID string) (entity.DeploymentActivation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := s.key(tenantID, registrationID, activationID)
	if activation, ok := s.postgres[key]; ok {
		return activation, nil
	}
	if activation, ok := s.firestore[key]; ok {
		return activation, nil
	}
	return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
}

func (s *dualPlaneActivationStore) selectPostgresOnly(tenantID, registrationID, activationID string) (entity.DeploymentActivation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	activation, ok := s.postgres[s.key(tenantID, registrationID, activationID)]
	if !ok {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	return activation, nil
}

func (s *dualPlaneActivationStore) dropPostgres() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.postgres = map[string]entity.DeploymentActivation{}
}

func TestActivationMirrorFailurePreservesFirestoreFallbackAndBackfill(t *testing.T) {
	store := newDualPlaneActivationStore()
	activation := entity.DeploymentActivation{
		ActivationID: "act-live", ActivationSeq: 4, TenantID: "tenant-a", RegistrationID: "reg-1",
		OperationID: "op-1", Generation: 4, ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
		ActivatedAt: time.Now().Unix(),
	}

	// Firestore swap commits.
	store.commitFirestore(activation)
	// Postgres mirror fails — must not roll back Firestore.
	store.mirrorErr = ErrActivationMirrorUnavailable
	err := store.mirrorPostgres(activation)
	require.ErrorIs(t, err, ErrActivationMirrorUnavailable)

	firestoreOnly, err := store.selectWithFallback("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, "act-live", firestoreOnly.ActivationID)
	_, err = store.selectPostgresOnly("tenant-a", "reg-1", "act-live")
	require.EqualError(t, err, apiError.MissingRecord)

	// Simulated restart: wipe in-process postgres view; Firestore history remains.
	store.dropPostgres()
	afterRestart, err := store.selectWithFallback("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, activation.ImageDigest, afterRestart.ImageDigest)
	require.Equal(t, activation.ActivationSeq, afterRestart.ActivationSeq)

	// Mirror backfill/recovery succeeds; postgres-only lookup works again.
	store.mirrorErr = nil
	require.NoError(t, store.mirrorPostgres(activation))
	fromPostgres, err := store.selectPostgresOnly("tenant-a", "reg-1", "act-live")
	require.NoError(t, err)
	require.Equal(t, "act-live", fromPostgres.ActivationID)
	require.Equal(t, activation.OperationID, fromPostgres.OperationID)
}
