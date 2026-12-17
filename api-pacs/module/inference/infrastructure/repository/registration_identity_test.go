package repository

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

func TestRegistrationIdentityKeyIsValidFirestoreDocumentID(t *testing.T) {
	first, err := RegistrationIdentityKey("tenant-a", "CathEF-CLIP")
	require.NoError(t, err)
	second, err := RegistrationIdentityKey(" tenant-a ", "cathef-clip")
	require.NoError(t, err)
	require.Equal(t, first, second, "display-label case must not create a second slot")
	require.NotContains(t, first, "/")
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{64}$`), first)
	require.NotEqual(t, ".", first)
	require.NotEqual(t, "..", first)
	require.LessOrEqual(t, len(first), 1500)

	left, err := RegistrationIdentityKey("Tenant-A", "Model")
	require.NoError(t, err)
	right, err := RegistrationIdentityKey("tenant-a", "Model")
	require.NoError(t, err)
	require.NotEqual(t, left, right, "tenant input must not be case-folded")
}

func TestRegistrationIdentityKeySeparatesSlashContainingSegments(t *testing.T) {
	abC, err := RegistrationIdentityKey("a/b", "c")
	require.NoError(t, err)
	aBc, err := RegistrationIdentityKey("a", "b/c")
	require.NoError(t, err)
	require.NotEqual(t, abC, aBc, "slash in tenant vs name must not collide under concatenation")
	require.NotContains(t, abC, "/")
	require.NotContains(t, aBc, "/")

	withSlashName, err := RegistrationIdentityKey("tenant-a", "foo/bar")
	require.NoError(t, err)
	plain, err := RegistrationIdentityKey("tenant-a", "foobar")
	require.NoError(t, err)
	require.NotEqual(t, withSlashName, plain)
}

func TestRegistrationIdentityCallSitesUseDocRefHelper(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(thisFile)
	fset := token.NewFileSet()

	callSites := map[string]bool{
		"ReserveInferenceModelRegistration":  false,
		"ReleaseInferenceModelRegistration":  false,
		"InsertInferenceModel":               false,
		"deleteRegistrationKeyInTransaction": false,
	}
	var helperBuildsDoc bool
	for _, name := range []string{"registration_identity.go", "InferenceCommandRepository.go"} {
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(node ast.Node) bool {
			fn, ok := node.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Body == nil {
				return true
			}
			fnName := fn.Name.Name
			if fnName == "registrationIdentityDocRef" {
				ast.Inspect(fn.Body, func(inner ast.Node) bool {
					if callUsesRegistrationKeyCollectionDoc(inner) {
						helperBuildsDoc = true
					}
					return true
				})
				return false
			}
			if _, wanted := callSites[fnName]; !wanted {
				return true
			}
			ast.Inspect(fn.Body, func(inner ast.Node) bool {
				require.False(t, callUsesRegistrationKeyCollectionDoc(inner),
					"%s must not call Collection(inferenceModelRegistrationKeyCollection).Doc directly", fnName)
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				ident, ok := call.Fun.(*ast.Ident)
				if ok && ident.Name == "registrationIdentityDocRef" {
					callSites[fnName] = true
				}
				return true
			})
			return false
		})
	}
	require.True(t, helperBuildsDoc, "registrationIdentityDocRef must build the Collection(...).Doc path")
	for name, used := range callSites {
		require.True(t, used, "%s must call registrationIdentityDocRef", name)
	}
}

func callUsesRegistrationKeyCollectionDoc(node ast.Node) bool {
	call, ok := node.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "Doc" {
		return false
	}
	outer, ok := sel.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	outerSel, ok := outer.Fun.(*ast.SelectorExpr)
	if !ok || outerSel.Sel == nil || outerSel.Sel.Name != "Collection" {
		return false
	}
	if len(outer.Args) != 1 {
		return false
	}
	ident, ok := outer.Args[0].(*ast.Ident)
	return ok && ident.Name == "inferenceModelRegistrationKeyCollection"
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
	for keyID := range ledger.keys {
		require.NotContains(t, keyID, "/", "ledger must store Firestore-safe document IDs")
	}
}
