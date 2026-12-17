package repository

import (
	"errors"
	"strings"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// registrationIdentityLedger applies the same create-only decisions as the
// Firestore transactions, under one mutex so concurrent reserves can be tested
// without an emulator.
type registrationIdentityLedger struct {
	mu     sync.Mutex
	keys   map[string]inferenceModelRegistrationKey
	models map[string]entity.InferenceModel
}

func newRegistrationIdentityLedger() *registrationIdentityLedger {
	return &registrationIdentityLedger{
		keys:   map[string]inferenceModelRegistrationKey{},
		models: map[string]entity.InferenceModel{},
	}
}

func (ledger *registrationIdentityLedger) Reserve(data types.ReserveInferenceModelRegistration) error {
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.Name = strings.TrimSpace(data.Name)
	keyID, err := registrationIdentityKey(data.TenantID, data.Name)
	if err != nil || data.ModelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	ledger.mu.Lock()
	defer ledger.mu.Unlock()

	existing, ok := ledger.keys[keyID]
	var existingPtr *inferenceModelRegistrationKey
	if ok {
		copy := existing
		existingPtr = &copy
	}
	createKey, decideErr := decideRegistrationReserve(
		data.ModelID, data.TenantID, data.Name, existingPtr, ledger.legacyClaims(data.TenantID),
	)
	if decideErr != nil {
		return decideErr
	}
	if createKey {
		ledger.keys[keyID] = inferenceModelRegistrationKey{
			ModelID: data.ModelID, TenantID: data.TenantID, Name: data.Name, CreatedAt: time.Now().Unix(),
		}
	}
	return nil
}

func (ledger *registrationIdentityLedger) Release(data types.ReleaseInferenceModelRegistration) error {
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.Name = strings.TrimSpace(data.Name)
	keyID, err := registrationIdentityKey(data.TenantID, data.Name)
	if err != nil || data.ModelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	ledger.mu.Lock()
	defer ledger.mu.Unlock()

	existing, ok := ledger.keys[keyID]
	var existingPtr *inferenceModelRegistrationKey
	if ok {
		copy := existing
		existingPtr = &copy
	}
	deleteKey, decideErr := decideRegistrationRelease(data.ModelID, data.TenantID, existingPtr)
	if decideErr != nil {
		return decideErr
	}
	if deleteKey {
		delete(ledger.keys, keyID)
	}
	return nil
}

func (ledger *registrationIdentityLedger) Insert(data types.AddInferenceModel) error {
	data.ID = strings.TrimSpace(data.ID)
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.Name = strings.TrimSpace(data.Name)
	keyID, err := registrationIdentityKey(data.TenantID, data.Name)
	if err != nil || data.ID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	ledger.mu.Lock()
	defer ledger.mu.Unlock()

	existing, ok := ledger.keys[keyID]
	var existingPtr *inferenceModelRegistrationKey
	if ok {
		copy := existing
		existingPtr = &copy
	}
	_, modelExists := ledger.models[data.ID]
	if decideErr := decideRegistrationInsert(
		data.ID, data.TenantID, data.Name, existingPtr, modelExists, ledger.legacyClaims(data.TenantID),
	); decideErr != nil {
		return decideErr
	}
	ledger.models[data.ID] = entity.InferenceModel{
		ID: data.ID, TenantID: data.TenantID, Name: data.Name, ContainerID: data.ContainerID, DockerImage: data.DockerImage,
	}
	return nil
}

func (ledger *registrationIdentityLedger) Delete(modelID string) error {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	ledger.mu.Lock()
	defer ledger.mu.Unlock()

	model, ok := ledger.models[modelID]
	if !ok {
		return errors.New(apiError.MissingRecord)
	}
	keyID, err := registrationIdentityKey(model.TenantID, model.Name)
	if err != nil {
		return err
	}
	existing, keyOK := ledger.keys[keyID]
	var existingPtr *inferenceModelRegistrationKey
	if keyOK {
		copy := existing
		existingPtr = &copy
	}
	deleteKey, decideErr := decideRegistrationKeyDelete(model.ID, model.TenantID, existingPtr)
	if decideErr != nil {
		return decideErr
	}
	if deleteKey {
		delete(ledger.keys, keyID)
	}
	delete(ledger.models, modelID)
	return nil
}

func (ledger *registrationIdentityLedger) legacyClaims(tenantID string) []registrationNameClaim {
	claims := make([]registrationNameClaim, 0)
	for _, model := range ledger.models {
		if model.TenantID != tenantID {
			continue
		}
		claims = append(claims, registrationNameClaim{ModelID: model.ID, Name: model.Name})
	}
	return claims
}

func (ledger *registrationIdentityLedger) seedForeignKey(tenantID, name, ownerModelID string) error {
	keyID, err := registrationIdentityKey(tenantID, name)
	if err != nil {
		return err
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	ledger.keys[keyID] = inferenceModelRegistrationKey{
		ModelID: ownerModelID, TenantID: tenantID, Name: name, CreatedAt: time.Now().Unix(),
	}
	return nil
}
