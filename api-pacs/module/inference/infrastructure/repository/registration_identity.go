package repository

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode"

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

// registrationIdentityKey is the durable create-only identity for one tenant
// registration name. Display-label case does not create a second slot.
func registrationIdentityKey(tenantID, name string) (string, error) {
	tenantID = strings.TrimSpace(tenantID)
	name = strings.TrimSpace(name)
	if tenantID == "" || name == "" {
		return "", errors.New(apiError.InvalidPayload)
	}
	var normalized strings.Builder
	normalized.Grow(len(name))
	for _, r := range name {
		normalized.WriteRune(unicode.ToLower(r))
	}
	return tenantID + "/" + normalized.String(), nil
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
	keyID, err := registrationIdentityKey(data.TenantID, data.Name)
	if err != nil || data.ModelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	var model entity.InferenceModel
	keyRef := firestoreClient.Collection(inferenceModelRegistrationKeyCollection).Doc(keyID)
	models := firestoreClient.Collection(model.GetModelName())
	err = firestoreClient.RunTransaction(ctx, func(ctx context.Context, transaction *firestore.Transaction) error {
		if conflict := existingRegistrationConflict(transaction, models, data.TenantID, data.Name, data.ModelID); conflict != nil {
			return conflict
		}
		snapshot, getErr := transaction.Get(keyRef)
		if status.Code(getErr) == codes.NotFound {
			return transaction.Create(keyRef, inferenceModelRegistrationKey{
				ModelID: data.ModelID, TenantID: data.TenantID, Name: data.Name, CreatedAt: time.Now().Unix(),
			})
		}
		if getErr != nil {
			return getErr
		}
		var existing inferenceModelRegistrationKey
		if decodeErr := snapshot.DataTo(&existing); decodeErr != nil {
			return decodeErr
		}
		if strings.TrimSpace(existing.ModelID) == data.ModelID &&
			strings.TrimSpace(existing.TenantID) == data.TenantID {
			return nil
		}
		return errors.New(apiError.DuplicateRecord)
	})
	if err != nil {
		switch err.Error() {
		case apiError.DuplicateRecord, apiError.InvalidPayload:
			return err
		default:
			log.Println(err)
			return errors.New(apiError.FirestoreError)
		}
	}
	return nil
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
	keyID, err := registrationIdentityKey(data.TenantID, data.Name)
	if err != nil || data.ModelID == "" {
		return errors.New(apiError.InvalidPayload)
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}

	keyRef := firestoreClient.Collection(inferenceModelRegistrationKeyCollection).Doc(keyID)
	err = firestoreClient.RunTransaction(ctx, func(ctx context.Context, transaction *firestore.Transaction) error {
		snapshot, getErr := transaction.Get(keyRef)
		if status.Code(getErr) == codes.NotFound {
			return nil
		}
		if getErr != nil {
			return getErr
		}
		var existing inferenceModelRegistrationKey
		if decodeErr := snapshot.DataTo(&existing); decodeErr != nil {
			return decodeErr
		}
		if strings.TrimSpace(existing.ModelID) != data.ModelID ||
			strings.TrimSpace(existing.TenantID) != data.TenantID {
			return errors.New(apiError.InferenceUpgradeConflict)
		}
		return transaction.Delete(keyRef)
	})
	if err != nil {
		switch err.Error() {
		case apiError.InferenceUpgradeConflict, apiError.InvalidPayload:
			return err
		default:
			log.Println(err)
			return errors.New(apiError.FirestoreError)
		}
	}
	return nil
}

func existingRegistrationConflict(
	transaction *firestore.Transaction,
	models *firestore.CollectionRef,
	tenantID, name, modelID string,
) error {
	documents, err := transaction.Documents(models.Where("tenant_id", "==", tenantID)).GetAll()
	if err != nil {
		return err
	}
	for _, document := range documents {
		var existing entity.InferenceModel
		if decodeErr := document.DataTo(&existing); decodeErr != nil {
			return decodeErr
		}
		existing.ID = document.Ref.ID
		if !strings.EqualFold(strings.TrimSpace(existing.Name), name) {
			continue
		}
		if existing.ID == modelID {
			continue
		}
		return errors.New(apiError.DuplicateRecord)
	}
	return nil
}

func deleteRegistrationKeyInTransaction(
	transaction *firestore.Transaction,
	client *firestore.Client,
	tenantID, name, modelID string,
) error {
	keyID, err := registrationIdentityKey(tenantID, name)
	if err != nil {
		return err
	}
	keyRef := client.Collection(inferenceModelRegistrationKeyCollection).Doc(keyID)
	snapshot, getErr := transaction.Get(keyRef)
	if status.Code(getErr) == codes.NotFound {
		return nil
	}
	if getErr != nil {
		return getErr
	}
	var existing inferenceModelRegistrationKey
	if decodeErr := snapshot.DataTo(&existing); decodeErr != nil {
		return decodeErr
	}
	if strings.TrimSpace(existing.ModelID) != modelID || strings.TrimSpace(existing.TenantID) != tenantID {
		return fmt.Errorf("%s: registration key owned by another model", apiError.InferenceUpgradeConflict)
	}
	return transaction.Delete(keyRef)
}
