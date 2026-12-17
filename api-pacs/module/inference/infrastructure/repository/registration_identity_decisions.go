package repository

import (
	"errors"
	"strings"
	"unicode"

	apiError "api-pacs/internal/errors"
)

// RegistrationIdentityKey is the durable create-only document ID for one tenant
// registration name. Display-label case does not create a second slot. The
// tenant segment is trimmed but not case-folded, matching the Firestore key.
func RegistrationIdentityKey(tenantID, name string) (string, error) {
	return registrationIdentityKey(tenantID, name)
}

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

type registrationNameClaim struct {
	ModelID string
	Name    string
}

// decideRegistrationReserve is the transactional create-only decision for a
// tenant+name key. Concurrent callers race on CreateKey; exactly one may win.
func decideRegistrationReserve(
	claimModelID, claimTenantID, claimName string,
	existing *inferenceModelRegistrationKey,
	legacy []registrationNameClaim,
) (createKey bool, err error) {
	claimModelID = strings.TrimSpace(claimModelID)
	claimTenantID = strings.TrimSpace(claimTenantID)
	claimName = strings.TrimSpace(claimName)
	if claimModelID == "" || claimTenantID == "" || claimName == "" {
		return false, errors.New(apiError.InvalidPayload)
	}
	if conflict := legacyRegistrationConflict(legacy, claimName, claimModelID); conflict != nil {
		return false, conflict
	}
	if existing == nil {
		return true, nil
	}
	if strings.TrimSpace(existing.ModelID) == claimModelID &&
		strings.TrimSpace(existing.TenantID) == claimTenantID {
		return false, nil
	}
	return false, errors.New(apiError.DuplicateRecord)
}

// decideRegistrationRelease deletes a key only when this create attempt owns it.
func decideRegistrationRelease(
	claimModelID, claimTenantID string,
	existing *inferenceModelRegistrationKey,
) (deleteKey bool, err error) {
	claimModelID = strings.TrimSpace(claimModelID)
	claimTenantID = strings.TrimSpace(claimTenantID)
	if claimModelID == "" || claimTenantID == "" {
		return false, errors.New(apiError.InvalidPayload)
	}
	if existing == nil {
		return false, nil
	}
	if strings.TrimSpace(existing.ModelID) != claimModelID ||
		strings.TrimSpace(existing.TenantID) != claimTenantID {
		return false, errors.New(apiError.InferenceUpgradeConflict)
	}
	return true, nil
}

// decideRegistrationInsert requires a matching reservation and refuses overwrite.
func decideRegistrationInsert(
	claimModelID, claimTenantID, claimName string,
	existing *inferenceModelRegistrationKey,
	modelExists bool,
	legacy []registrationNameClaim,
) error {
	claimModelID = strings.TrimSpace(claimModelID)
	claimTenantID = strings.TrimSpace(claimTenantID)
	claimName = strings.TrimSpace(claimName)
	if claimModelID == "" || claimTenantID == "" || claimName == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if existing == nil {
		return errors.New(apiError.InvalidPayload)
	}
	if strings.TrimSpace(existing.ModelID) != claimModelID ||
		strings.TrimSpace(existing.TenantID) != claimTenantID {
		return errors.New(apiError.DuplicateRecord)
	}
	if conflict := legacyRegistrationConflict(legacy, claimName, claimModelID); conflict != nil {
		return conflict
	}
	if modelExists {
		return errors.New(apiError.DuplicateRecord)
	}
	return nil
}

// decideRegistrationKeyDelete refuses deleting a key owned by another model.
func decideRegistrationKeyDelete(
	claimModelID, claimTenantID string,
	existing *inferenceModelRegistrationKey,
) (deleteKey bool, err error) {
	claimModelID = strings.TrimSpace(claimModelID)
	claimTenantID = strings.TrimSpace(claimTenantID)
	if claimModelID == "" || claimTenantID == "" {
		return false, errors.New(apiError.InvalidPayload)
	}
	if existing == nil {
		return false, nil
	}
	if strings.TrimSpace(existing.ModelID) != claimModelID ||
		strings.TrimSpace(existing.TenantID) != claimTenantID {
		return false, errors.New(apiError.InferenceUpgradeConflict)
	}
	return true, nil
}

func legacyRegistrationConflict(legacy []registrationNameClaim, claimName, claimModelID string) error {
	for _, existing := range legacy {
		if !strings.EqualFold(strings.TrimSpace(existing.Name), claimName) {
			continue
		}
		if strings.TrimSpace(existing.ModelID) == claimModelID {
			continue
		}
		return errors.New(apiError.DuplicateRecord)
	}
	return nil
}
