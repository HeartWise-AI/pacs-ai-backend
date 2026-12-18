package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/inference/domain/entity"
)

func newCutoverFixture(t *testing.T) (*CutoverService, *MemoryCutoverStore, *deploymentaudit.MemoryPreflight) {
	t.Helper()
	logredact.SetKeyForTest("cutover-test-key")
	store := NewMemoryCutoverStore()
	preflight := &deploymentaudit.MemoryPreflight{SchemaPresent: true}
	svc := &CutoverService{
		Store:  store,
		A5:     preflight,
		SiteID: "site-a",
		// Use wall clock so MemoryCutoverStore GetGate expiry matches QuiesceExpiresAt.
		Now:        func() time.Time { return time.Now().UTC() },
		QuiesceTTL: time.Minute,
	}
	return svc, store, preflight
}

func TestCutoverPreflightReadyFreshSite(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	report, err := svc.Preflight(context.Background(), WriterA5)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Ready {
		t.Fatalf("report=%+v", report)
	}
	if store.Writes != 0 {
		t.Fatalf("preflight must be read-only, writes=%d", store.Writes)
	}
	raw, _ := json.Marshal(report)
	for _, banned := range []string{"site-a", "tenant-a", "password", "secret", "2.25."} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("preflight leaked %q in %s", banned, raw)
		}
	}
}

func TestCutoverPreflightBlocksA5EventWithoutModeChange(t *testing.T) {
	svc, store, preflight := newCutoverFixture(t)
	preflight.OutboxBySite = map[string]int64{"site-a": 1}
	before, _ := store.GetGate(context.Background(), "site-a")
	report, err := svc.Preflight(context.Background(), WriterA5)
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready {
		t.Fatal("expected not ready")
	}
	after, _ := store.GetGate(context.Background(), "site-a")
	if after.State != before.State {
		t.Fatalf("mode changed: %+v -> %+v", before, after)
	}
	if store.Writes != 0 {
		t.Fatalf("writes=%d", store.Writes)
	}
}

func TestCutoverActivateQuiesceRecheckAndFence(t *testing.T) {
	svc, _, preflight := newCutoverFixture(t)
	token := "11111111-1111-4111-8111-111111111111"
	gate, err := svc.BeginQuiesce(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverQuiescing {
		t.Fatalf("gate=%+v", gate)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("expected A5 fenced during quiesce")
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err == nil {
		t.Fatal("expected MedLog refused before activate")
	}

	// Late A5 evidence after preflight / during quiesce blocks activation.
	preflight.OutboxBySite = map[string]int64{"site-a": 1}
	if _, err := svc.Activate(context.Background(), token); err == nil || err.Error() != ReasonA5NotReady {
		t.Fatalf("activate err=%v", err)
	}
	preflight.OutboxBySite = nil
	activated, err := svc.Activate(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if activated.State != CutoverActive || activated.Generation != 1 {
		t.Fatalf("activated=%+v", activated)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("expected stale A5 fenced after activate")
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverConcurrentQuiesceOnlyOneWins(t *testing.T) {
	svc, _, _ := newCutoverFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			token := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeee" + string(rune('0'+i))
			_, err := svc.BeginQuiesce(context.Background(), token)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	ok, fail := 0, 0
	for err := range errs {
		if err == nil {
			ok++
		} else {
			fail++
		}
	}
	if ok != 1 || fail != 7 {
		t.Fatalf("ok=%d fail=%d", ok, fail)
	}
}

func TestCutoverAbortBeforeActivate(t *testing.T) {
	svc, _, _ := newCutoverFixture(t)
	token := "22222222-2222-4222-8222-222222222222"
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	gate, err := svc.AbortQuiesce(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverInactive {
		t.Fatalf("gate=%+v", gate)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverRollbackBeforeAndAfterFirstMedLogWrite(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	token := "33333333-3333-4333-8333-333333333333"
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	// Before first MedLog deployment event: safe clear.
	gate, err := svc.Rollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverInactive {
		t.Fatalf("gate=%+v", gate)
	}

	token = "44444444-4444-4444-8444-444444444444"
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	store.DeploymentCount["site-a"] = 1
	gate, err = svc.Rollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverRollbackReview || gate.LastReasonCode != ReasonHistorySplit {
		t.Fatalf("gate=%+v", gate)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("must not re-enable A5 as recovery shortcut")
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err == nil {
		t.Fatal("mutations blocked in rollback review")
	}
}

func TestFencedWritersSingleWriterAndLocalFailure(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	memStore := NewMemoryDeploymentStore()
	writer := &DeploymentWriter{Store: memStore, SiteID: "site-a", Now: svc.Now}
	fencedMed := &FencedDeploymentWriter{Writer: writer, Gate: svc, Selection: WriterMedLog}
	if err := fencedMed.RequireAvailable(); err == nil {
		t.Fatal("medlog refused before activate")
	}

	token := "55555555-5555-4555-8555-555555555555"
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if err := fencedMed.RequireAvailable(); err != nil {
		t.Fatal(err)
	}

	a5 := &deploymentaudit.FencedRecorder{
		Recorder:  &deploymentaudit.Recorder{Store: deploymentaudit.NewMemoryStore(), SiteID: "site-a"},
		Gate:      svc,
		Selection: WriterA5,
	}
	if err := a5.RequireAvailable(); err == nil {
		t.Fatal("a5 must stay fenced")
	}

	_ = store
	memStore.FailHealthy = true
	writer.markFailure(ErrCodeLocalUnavailable)
	if err := fencedMed.RequireAvailable(); err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("local failure err=%v", err)
	}
}

func TestFencedWriterRestartAfterFirstEvents(t *testing.T) {
	svc, _, _ := newCutoverFixture(t)
	token := "66666666-6666-4666-8666-666666666666"
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	memStore := NewMemoryDeploymentStore()
	w1 := &FencedDeploymentWriter{
		Writer: &DeploymentWriter{Store: memStore, SiteID: "site-a", OwnerID: "owner-1"},
		Gate:   svc, Selection: WriterMedLog,
	}
	op := entity.InferenceModelDeploymentOperation{
		ID: "operation-1", TenantID: "tenant-a", ModelID: "registration-1",
		Sequence: 1, Status: entity.InferenceModelDeploymentOperationPending,
		Stage: entity.InferenceModelDeploymentStageResolveActive,
	}
	if err := w1.PrepareTransition(context.Background(), op, DeploymentAttributionInput{Origin: DeploymentOriginUnknown}); err != nil {
		t.Fatal(err)
	}
	// Simulate process restart with a new owner; active gate still allows MedLog.
	w2 := &FencedDeploymentWriter{
		Writer: &DeploymentWriter{Store: memStore, SiteID: "site-a", OwnerID: "owner-2"},
		Gate:   svc, Selection: WriterMedLog,
	}
	if err := w2.RequireAvailable(); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverNamedSQLSurvivesCompilation(t *testing.T) {
	statements := []string{
		sqlCutoverGetGate,
		sqlCutoverEnsureInactive,
		sqlCutoverBeginQuiesce,
		sqlCutoverActivate,
		sqlCutoverAbortQuiesce,
		sqlCutoverExpireQuiesce,
		sqlCutoverClearActiveEmpty,
		sqlCutoverEnterRollbackReview,
		sqlCutoverCountDeploymentOutbox,
		sqlCutoverCountA5Evidence,
		sqlCutoverCountActionableIntents,
		sqlCutoverCountIntegrityConflictIntents,
		sqlCutoverListTenants,
		sqlCutoverLockGateForShare,
		sqlCutoverLocalChainDocs,
		sqlCutoverLocalChainHead,
		sqlDeploymentHistoryByTenant,
		sqlCutoverPeekGate,
		sqlAdmissionInsert,
		sqlAdmissionConfirm,
		sqlAdmissionComplete,
		sqlAdmissionCompleteRecovered,
		sqlAdmissionYield,
		sqlAdmissionAbort,
		sqlAdmissionReject,
		sqlAdmissionResolve,
		sqlAdmissionGet,
	}
	args := map[string]interface{}{
		"site_id": "site-a", "token": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"expires_at": time.Now().UTC(), "now": time.Now().UTC(),
		"reason_code": ReasonHistorySplit, "tenant_id": "tenant-a",
		"after_seq": int64(0), "limit": 50, "after_tenant": nil,
		"genesis_hash": GenesisHash,
		"operation_id": "op-1", "writer_mode": WriterA5,
	}
	_ = sqlCutoverFenceTriggersReady
	_ = sqlCutoverAnyNonInactive
	_ = sqlCutoverAnyDurable
	_ = sqlAdmissionHasOpen
	_ = sqlAdmissionPurgeExpired
	_ = sqlAdmissionListUncertain
	_ = sqlCutoverSchemaInspect
	for _, statement := range statements {
		compiled, namedArgs, err := sqlx.Named(statement, args)
		if err != nil {
			t.Fatalf("named: %v\n%s", err, statement)
		}
		if strings.Contains(compiled, "::") {
			t.Fatalf("left :: cast: %s", compiled)
		}
		if regexp.MustCompile(`(?i):(after_tenant|site_id|token)\s+IS\s+NULL`).MatchString(compiled) ||
			regexp.MustCompile(`(?i)\$\d+\s+IS\s+NULL`).MatchString(compiled) {
			t.Fatalf("bare untyped param IS NULL: %s", compiled)
		}
		if len(namedArgs) == 0 && strings.Contains(statement, ":") {
			t.Fatalf("expected args for %s", statement)
		}
	}
}

func TestAssertWriterAllowedEmptySiteKeepsA5(t *testing.T) {
	svc, _, _ := newCutoverFixture(t)
	svc.SiteID = ""
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err != nil {
		t.Fatalf("legacy A5 without PACS_SITE_ID must stay available: %v", err)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err == nil {
		t.Fatal("MedLog must refuse without site ID")
	}
}

func TestAssertWriterAllowedOtherSiteNonInactiveFencesA5(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	token := "55555555-5555-4555-8555-555555555555"
	now := time.Now().UTC()
	if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), "site-a", token, now); err != nil {
		t.Fatal(err)
	}
	svc.SiteID = "site-b"
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("stale A5 replica with different site must refuse when any gate is non-inactive")
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err == nil {
		t.Fatal("MedLog on conflicting site must refuse")
	}
	useMedLog, err := svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || !useMedLog {
		t.Fatalf("history must leave A5 when another site is durably cut over: useMedLog=%v err=%v", useMedLog, err)
	}
	retired, err := svc.A5ForwarderRetired(context.Background())
	if err != nil || !retired {
		t.Fatalf("forwarder must retire on any durable cutover: retired=%v err=%v", retired, err)
	}
}

func TestAssertWriterAllowedFailsClosedOnSchemaError(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	store.SchemaOK = true
	store.SchemaErr = errors.New("connection refused")
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("A5 must fail closed when SchemaReady errors")
	}
}

func TestCutoverExpiredQuiesceAllowsAbortWithoutToken(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	token := "77777777-7777-4777-8777-777777777777"
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	expired := now.Add(-time.Second)
	gate := store.GateBySite["site-a"]
	gate.QuiesceExpiresAt = &expired
	store.GateBySite["site-a"] = gate

	// Bypass GetGate auto-expire by calling store abort directly with empty token.
	aborted, err := store.AbortQuiesce(context.Background(), "site-a", "", now)
	if err != nil {
		t.Fatal(err)
	}
	if aborted.State != CutoverInactive {
		t.Fatalf("gate=%+v", aborted)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverGetGateExpiresQuiesce(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	token := "99999999-9999-4999-8999-999999999999"
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().UTC().Add(-time.Minute)
	gate := store.GateBySite["site-a"]
	gate.QuiesceExpiresAt = &expired
	store.GateBySite["site-a"] = gate

	got, err := store.GetGate(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != CutoverInactive {
		t.Fatalf("expected auto-expire to inactive, got %+v", got)
	}
	_ = svc
}

func TestActivateRefusedWhileOpenAdmission(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	now := time.Now().UTC()
	svc.Now = func() time.Time { return now }
	if err := svc.AdmitDeploymentStart(context.Background(), "op-open-admit", WriterA5); err != nil {
		t.Fatal(err)
	}
	token := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	expires := now.Add(time.Minute)
	store.mu.Lock()
	store.GateBySite["site-a"] = CutoverGate{
		SiteID: "site-a", State: CutoverQuiescing,
		QuiesceToken: token, QuiesceExpiresAt: &expires, UpdatedAt: now,
	}
	store.mu.Unlock()

	_, err := svc.Activate(context.Background(), token)
	if err == nil || err.Error() != ReasonAdmissionInFlight {
		t.Fatalf("Activate with open admission: %v", err)
	}
}

func TestAnyNonInactiveGateIgnoresExpiredQuiesce(t *testing.T) {
	store := NewMemoryCutoverStore()
	now := time.Now().UTC()
	token := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	any, err := store.AnyNonInactiveGate(context.Background())
	if err != nil || !any {
		t.Fatalf("live quiesce must count: any=%v err=%v", any, err)
	}
	expired := now.Add(-time.Minute)
	gate := store.GateBySite["site-a"]
	gate.QuiesceExpiresAt = &expired
	store.GateBySite["site-a"] = gate
	any, err = store.AnyNonInactiveGate(context.Background())
	if err != nil || any {
		t.Fatalf("expired quiesce must not count: any=%v err=%v", any, err)
	}
}

func TestCutoverPreflightPeekGateExpiredQuiesceZeroWrites(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	token := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now.Add(-time.Hour), time.Minute); err != nil {
		t.Fatal(err)
	}
	writesBefore := store.Writes
	persisted := store.GateBySite["site-a"]
	if persisted.State != CutoverQuiescing {
		t.Fatalf("setup gate=%+v", persisted)
	}

	report, err := svc.Preflight(context.Background(), WriterA5)
	if err != nil {
		t.Fatal(err)
	}
	if report.GateState != CutoverInactive {
		t.Fatalf("preflight should report expired quiesce as inactive, got %s", report.GateState)
	}
	for _, code := range report.ReasonCodes {
		if code == ReasonSiteCutoverConflict {
			t.Fatalf("expired quiesce must not report SITE_CUTOVER_CONFLICT: %+v", report.ReasonCodes)
		}
	}
	if store.Writes != writesBefore {
		t.Fatalf("preflight must not write on expiry, writes %d -> %d", writesBefore, store.Writes)
	}
	still := store.GateBySite["site-a"]
	if still.State != CutoverQuiescing {
		t.Fatalf("persisted gate must stay quiescing until mutating path expires it, got %+v", still)
	}

	snap, err := svc.GateSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != CutoverInactive {
		t.Fatalf("snapshot=%+v", snap)
	}
	if store.Writes != writesBefore {
		t.Fatalf("GateSnapshot wrote: %d -> %d", writesBefore, store.Writes)
	}
}

func TestCutoverRollbackAtomicWithUnresolvedIntents(t *testing.T) {
	svc, store, _ := newCutoverFixture(t)
	token := "88888888-8888-4888-8888-888888888888"
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	store.DeploymentCount["site-a"] = 0
	store.ActionableIntents["site-a"] = 2
	gate, err := svc.Rollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverRollbackReview {
		t.Fatalf("gate=%+v", gate)
	}
}

func TestCutoverBlocksQuarantinedAndRetriesExhaustedIntents(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*MemoryCutoverStore)
	}{
		{
			name: "quarantined",
			setup: func(store *MemoryCutoverStore) {
				store.IntegrityConflicts["site-a"] = 1
			},
		},
		{
			name: "retries_exhausted",
			setup: func(store *MemoryCutoverStore) {
				store.IntegrityConflicts["site-a"] = 1
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _ := newCutoverFixture(t)
			tc.setup(store)
			report, err := svc.Preflight(context.Background(), WriterA5)
			if err != nil {
				t.Fatal(err)
			}
			if report.Ready || !containsReason(report.ReasonCodes, ReasonUnresolvedIntegrity) {
				t.Fatalf("preflight must block integrity conflicts: %+v", report)
			}
			if report.MedLog.IntegrityConflicts < 1 {
				t.Fatalf("expected integrityConflicts count, got %+v", report.MedLog)
			}

			token := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa" + tc.name[:1]
			// Quiesce itself requires readiness — expect refusal.
			if _, err := svc.BeginQuiesce(context.Background(), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); err == nil {
				t.Fatal("quiesce must refuse with unresolved integrity conflicts")
			}

			// Activate path: force active then rollback must enter review.
			store.IntegrityConflicts["site-a"] = 0
			if _, err := svc.BeginQuiesce(context.Background(), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Activate(context.Background(), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); err != nil {
				t.Fatal(err)
			}
			store.IntegrityConflicts["site-a"] = 1
			gate, err := svc.Rollback(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if gate.State != CutoverRollbackReview {
				t.Fatalf("rollback must not clear gate with %s intents: %+v", tc.name, gate)
			}
			_ = token
		})
	}
}

func containsReason(codes []string, want string) bool {
	for _, code := range codes {
		if code == want {
			return true
		}
	}
	return false
}

func TestModeHistoryIgnoresMedLogEnvWhenGateInactive(t *testing.T) {
	a5Store := deploymentaudit.NewMemoryStore()
	_, err := a5Store.Append(context.Background(), deploymentaudit.Document{
		SchemaVersion: deploymentaudit.SchemaVersion,
		EventID:       "11111111-1111-4111-8111-111111111111",
		SiteID:        "site-a",
		TenantID:      "tenant-a",
		OperationID:   "a5-op",
		OperationSeq:  1,
		Kind:          deploymentaudit.KindTransition,
		OccurredAt:    time.Unix(1700000000, 0).UTC(),
		Attribution:   deploymentaudit.Attribution{Origin: deploymentaudit.OriginUnknown},
	})
	if err != nil {
		t.Fatal(err)
	}
	mode := &deploymentaudit.ModeHistoryStore{
		Mode: WriterMedLog,
		A5:   a5Store,
		MedLog: &MemoryDeploymentHistory{Rows: []struct {
			Seq      int64
			TenantID string
			Raw      []byte
		}{
			{10, "tenant-a", sealedDeploymentRaw(t, A5KindTransition, 1)},
		}},
		GateActive: func(context.Context) (bool, error) { return false, nil },
	}
	page, err := mode.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 || page.Events[0].OperationID != "a5-op" {
		t.Fatalf("expected A5 history while gate inactive, got %+v", page)
	}
}

func TestServiceContainerWiresCutoverSymbols(t *testing.T) {
	// Compile-time / package-level contract: cutover types used by interfaces.
	var _ WriterGate = (*CutoverService)(nil)
	var _ CutoverStore = (*MemoryCutoverStore)(nil)
	_ = entity.InferenceModelDeploymentOperation{}
}
