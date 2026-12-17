package repository

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

func TestRegistrationIdentityKeyNormalizesDisplayLabelCaseOnly(t *testing.T) {
	first, err := RegistrationIdentityKey("tenant-a", "CathEF-CLIP")
	require.NoError(t, err)
	second, err := RegistrationIdentityKey(" tenant-a ", "cathef-clip")
	require.NoError(t, err)
	require.Equal(t, "tenant-a/cathef-clip", first)
	require.Equal(t, first, second)

	left, err := RegistrationIdentityKey("Tenant-A", "Model")
	require.NoError(t, err)
	right, err := RegistrationIdentityKey("tenant-a", "Model")
	require.NoError(t, err)
	require.NotEqual(t, left, right, "tenant segment must not be case-folded")
}

func TestDecideRegistrationReserveDuplicateAndCaseRename(t *testing.T) {
	existing := &inferenceModelRegistrationKey{ModelID: "model-1", TenantID: "tenant-a", Name: "CathEF-CLIP"}
	_, err := decideRegistrationReserve("model-2", "tenant-a", "cathef-clip", existing, nil)
	require.EqualError(t, err, apiError.DuplicateRecord)

	create, err := decideRegistrationReserve("model-1", "tenant-a", "CathEF-CLIP", existing, nil)
	require.NoError(t, err)
	require.False(t, create)

	create, err = decideRegistrationReserve("model-3", "tenant-a", "Fresh", nil, nil)
	require.NoError(t, err)
	require.True(t, create)

	_, err = decideRegistrationReserve("model-4", "tenant-a", "CathEF-CLIP", nil, []registrationNameClaim{
		{ModelID: "model-1", Name: "cathef-clip"},
	})
	require.EqualError(t, err, apiError.DuplicateRecord)
}

func TestDecideRegistrationInsertRequiresReservation(t *testing.T) {
	err := decideRegistrationInsert("model-1", "tenant-a", "Fresh", nil, false, nil)
	require.EqualError(t, err, apiError.InvalidPayload)

	key := &inferenceModelRegistrationKey{ModelID: "other", TenantID: "tenant-a", Name: "Fresh"}
	err = decideRegistrationInsert("model-1", "tenant-a", "Fresh", key, false, nil)
	require.EqualError(t, err, apiError.DuplicateRecord)

	key.ModelID = "model-1"
	err = decideRegistrationInsert("model-1", "tenant-a", "Fresh", key, true, nil)
	require.EqualError(t, err, apiError.DuplicateRecord)

	require.NoError(t, decideRegistrationInsert("model-1", "tenant-a", "Fresh", key, false, nil))
}

func TestDecideRegistrationReleaseAndDeleteRejectForeignKeys(t *testing.T) {
	foreign := &inferenceModelRegistrationKey{ModelID: "owner", TenantID: "tenant-a", Name: "Fresh"}
	_, err := decideRegistrationRelease("intruder", "tenant-a", foreign)
	require.EqualError(t, err, apiError.InferenceUpgradeConflict)
	_, err = decideRegistrationKeyDelete("intruder", "tenant-a", foreign)
	require.EqualError(t, err, apiError.InferenceUpgradeConflict)

	deleteKey, err := decideRegistrationRelease("owner", "tenant-a", foreign)
	require.NoError(t, err)
	require.True(t, deleteKey)

	deleteKey, err = decideRegistrationKeyDelete("owner", "tenant-a", nil)
	require.NoError(t, err)
	require.False(t, deleteKey)
}

func TestRegistrationIdentityLedgerDuplicateAndCaseRename(t *testing.T) {
	ledger := newRegistrationIdentityLedger()
	require.NoError(t, ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: "model-1", TenantID: "tenant-a", Name: "CathEF-CLIP",
	}))
	require.EqualError(t, ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: "model-2", TenantID: "tenant-a", Name: "cathef-clip",
	}), apiError.DuplicateRecord)
	require.NoError(t, ledger.Insert(repositoryTypes.AddInferenceModel{
		ID: "model-1", TenantID: "tenant-a", Name: "CathEF-CLIP", ContainerID: "c1", DockerImage: "heartwisehub/m:1.0.0",
	}))
	require.EqualError(t, ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: "model-3", TenantID: "tenant-a", Name: "CATHEF-CLIP",
	}), apiError.DuplicateRecord)
}

func TestRegistrationIdentityLedgerInsertWithoutReservation(t *testing.T) {
	ledger := newRegistrationIdentityLedger()
	require.EqualError(t, ledger.Insert(repositoryTypes.AddInferenceModel{
		ID: "model-1", TenantID: "tenant-a", Name: "Fresh", ContainerID: "c1", DockerImage: "heartwisehub/m:1.0.0",
	}), apiError.InvalidPayload)
}

func TestRegistrationIdentityLedgerDeleteWithForeignKey(t *testing.T) {
	ledger := newRegistrationIdentityLedger()
	require.NoError(t, ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: "model-1", TenantID: "tenant-a", Name: "Fresh",
	}))
	require.NoError(t, ledger.Insert(repositoryTypes.AddInferenceModel{
		ID: "model-1", TenantID: "tenant-a", Name: "Fresh", ContainerID: "c1", DockerImage: "heartwisehub/m:1.0.0",
	}))
	require.NoError(t, ledger.seedForeignKey("tenant-a", "Fresh", "someone-else"))
	require.EqualError(t, ledger.Delete("model-1"), apiError.InferenceUpgradeConflict)
	require.Contains(t, ledger.models, "model-1")
}

func TestRegistrationIdentityLedgerRetryAfterFailedInsert(t *testing.T) {
	ledger := newRegistrationIdentityLedger()
	require.NoError(t, ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: "attempt-1", TenantID: "tenant-a", Name: "Fresh",
	}))
	// Simulate a failed create after reservation: release owned key, then retry.
	require.NoError(t, ledger.Release(repositoryTypes.ReleaseInferenceModelRegistration{
		ModelID: "attempt-1", TenantID: "tenant-a", Name: "Fresh",
	}))
	require.NoError(t, ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: "attempt-2", TenantID: "tenant-a", Name: "Fresh",
	}))
	require.NoError(t, ledger.Insert(repositoryTypes.AddInferenceModel{
		ID: "attempt-2", TenantID: "tenant-a", Name: "Fresh", ContainerID: "c2", DockerImage: "heartwisehub/m:1.0.0",
	}))
	require.Equal(t, entity.InferenceModel{
		ID: "attempt-2", TenantID: "tenant-a", Name: "Fresh", ContainerID: "c2", DockerImage: "heartwisehub/m:1.0.0",
	}, ledger.models["attempt-2"])
	require.NotContains(t, ledger.models, "attempt-1")
}

func TestRegistrationIdentityLedgerConcurrentReservesExactlyOneWins(t *testing.T) {
	ledger := newRegistrationIdentityLedger()
	const goroutines = 32
	var wg sync.WaitGroup
	var successes atomic.Int64
	var duplicates atomic.Int64
	errs := make(chan error, goroutines)

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(i int) {
			defer wg.Done()
			err := ledger.Reserve(repositoryTypes.ReserveInferenceModelRegistration{
				ModelID: "model-" + strconv.Itoa(i), TenantID: "tenant-a", Name: "Race-Model",
			})
			switch {
			case err == nil:
				successes.Add(1)
			case err.Error() == apiError.DuplicateRecord:
				duplicates.Add(1)
			default:
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("unexpected reserve error: %v", err)
	}
	require.Equal(t, int64(1), successes.Load())
	require.Equal(t, int64(goroutines-1), duplicates.Load())
	require.Len(t, ledger.keys, 1)
}
