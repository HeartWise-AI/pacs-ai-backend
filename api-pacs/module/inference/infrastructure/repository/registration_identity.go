package repository

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

const inferenceModelRegistrationKeyCollection = "inference_model_registration_keys"

type inferenceModelRegistrationKey struct {
	ModelID   string `firestore:"model_id"`
	TenantID  string `firestore:"tenant_id"`
	Name      string `firestore:"name"`
	CreatedAt int64  `firestore:"created_at"`
}

// ReserveInferenceModelRegistration creates the durable tenant+name key before
// Docker work. Concurrent callers and renamed display labels collide on the
// same key and return DuplicateRecord without deleting anything.
func (repository *InferenceCommandRepository) ReserveInferenceModelRegistration(
	ctx context.Context,
	data types.ReserveInferenceModelRegistration,
) error {
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.Name = strings.TrimSpace(data.Name)
	if data.ModelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	keyRef, err := registrationIdentityDocRef(firestoreClient, data.TenantID, data.Name)
	if err != nil {
		return err
	}
	var model entity.InferenceModel
	models := firestoreClient.Collection(model.GetModelName())
	err = firestoreClient.RunTransaction(ctx, func(ctx context.Context, transaction *firestore.Transaction) error {
		legacy, legacyErr := loadLegacyRegistrationClaims(transaction, models, data.TenantID)
		if legacyErr != nil {
			return legacyErr
		}
		existing, existingErr := loadRegistrationKey(transaction, keyRef)
		if existingErr != nil {
			return existingErr
		}
		createKey, decideErr := decideRegistrationReserve(data.ModelID, data.TenantID, data.Name, existing, legacy)
		if decideErr != nil {
			return decideErr
		}
		if !createKey {
			return nil
		}
		return transaction.Create(keyRef, inferenceModelRegistrationKey{
			ModelID: data.ModelID, TenantID: data.TenantID, Name: data.Name, CreatedAt: time.Now().Unix(),
		})
	})
	return mapRegistrationIdentityError(err)
}

// ReleaseInferenceModelRegistration removes a reservation owned by this create
// attempt. Foreign keys are left untouched.
func (repository *InferenceCommandRepository) ReleaseInferenceModelRegistration(
	ctx context.Context,
	data types.ReleaseInferenceModelRegistration,
) error {
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.Name = strings.TrimSpace(data.Name)
	if data.ModelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	keyRef, err := registrationIdentityDocRef(firestoreClient, data.TenantID, data.Name)
	if err != nil {
		return err
	}
	err = firestoreClient.RunTransaction(ctx, func(ctx context.Context, transaction *firestore.Transaction) error {
		existing, existingErr := loadRegistrationKey(transaction, keyRef)
		if existingErr != nil {
			return existingErr
		}
		deleteKey, decideErr := decideRegistrationRelease(data.ModelID, data.TenantID, existing)
		if decideErr != nil {
			return decideErr
		}
		if !deleteKey {
			return nil
		}
		return transaction.Delete(keyRef)
	})
	return mapRegistrationIdentityError(err)
}

func loadRegistrationKey(
	transaction *firestore.Transaction,
	keyRef *firestore.DocumentRef,
) (*inferenceModelRegistrationKey, error) {
	snapshot, getErr := transaction.Get(keyRef)
	if status.Code(getErr) == codes.NotFound {
		return nil, nil
	}
	if getErr != nil {
		return nil, getErr
	}
	var existing inferenceModelRegistrationKey
	if decodeErr := snapshot.DataTo(&existing); decodeErr != nil {
		return nil, decodeErr
	}
	return &existing, nil
}

func loadLegacyRegistrationClaims(
	transaction *firestore.Transaction,
	models *firestore.CollectionRef,
	tenantID string,
) ([]registrationNameClaim, error) {
	documents, err := transaction.Documents(models.Where("tenant_id", "==", tenantID)).GetAll()
	if err != nil {
		return nil, err
	}
	claims := make([]registrationNameClaim, 0, len(documents))
	for _, document := range documents {
		var existing entity.InferenceModel
		if decodeErr := document.DataTo(&existing); decodeErr != nil {
			return nil, decodeErr
		}
		claims = append(claims, registrationNameClaim{ModelID: document.Ref.ID, Name: existing.Name})
	}
	return claims, nil
}

func deleteRegistrationKeyInTransaction(
	transaction *firestore.Transaction,
	client *firestore.Client,
	tenantID, name, modelID string,
) error {
	keyRef, err := registrationIdentityDocRef(client, tenantID, name)
	if err != nil {
		return err
	}
	existing, existingErr := loadRegistrationKey(transaction, keyRef)
	if existingErr != nil {
		return existingErr
	}
	deleteKey, decideErr := decideRegistrationKeyDelete(modelID, tenantID, existing)
	if decideErr != nil {
		return decideErr
	}
	if !deleteKey {
		return nil
	}
	return transaction.Delete(keyRef)
}

// registrationIdentityDocRef resolves the single-segment Firestore document for
// a tenant registration name. All reserve/release/insert/delete paths use this.
func registrationIdentityDocRef(client *firestore.Client, tenantID, name string) (*firestore.DocumentRef, error) {
	keyID, err := registrationIdentityKey(tenantID, name)
	if err != nil {
		return nil, err
	}
	return client.Collection(inferenceModelRegistrationKeyCollection).Doc(keyID), nil
}

func mapRegistrationIdentityError(err error) error {
	if err == nil {
		return nil
	}
	switch err.Error() {
	case apiError.DuplicateRecord, apiError.InvalidPayload, apiError.MissingRecord, apiError.InferenceUpgradeConflict:
		return err
	default:
		if strings.HasPrefix(err.Error(), apiError.InferenceUpgradeConflict) {
			return errors.New(apiError.InferenceUpgradeConflict)
		}
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}
}
