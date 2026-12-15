package rest

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/internal/medlog"
	iamEntity "api-pacs/module/iam/domain/entity"
)

type acceptanceRecorder struct {
	mu     sync.Mutex
	drafts []medlog.AcceptanceDraft
	tenant string
}

func (recorder *acceptanceRecorder) RecordAcceptance(_ context.Context, tenantID string, draft medlog.AcceptanceDraft) (bool, error) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.tenant = tenantID
	recorder.drafts = append(recorder.drafts, draft)
	return true, nil
}

func TestWriteToStudyIsLoggedAsAcceptance(t *testing.T) {
	report := newRegisteredReport(t)
	catalog := &storeBackModalities{report: report}
	catalog.script(storeBackTenantID, storeBackModalityID, modalityReply{record: enabledModality(storeBackTenantID, storeBackModalityID)})
	harness := newStoreBackHarness(t, iamEntity.OwnerRole, nil, catalog)
	log := &acceptanceRecorder{}
	harness.service.MedLog = log

	response := postStoreBack(t, harness.handler, storeBackModalityID, forgedStudyUID, "application/pdf", report.ExecutionID, forgedPDF())
	requireRegisteredStore(t, response, harness.recorder, report)

	require.Len(t, log.drafts, 1)
	draft := log.drafts[0]
	require.Equal(t, storeBackTenantID, log.tenant)
	require.Equal(t, report.ExecutionID, draft.ExecutionID)
	require.Empty(t, draft.ProcessingRunID)
	require.Equal(t, storeBackUserID, draft.UserID)
	require.Equal(t, report.ModelName, draft.ModelName)
	require.Equal(t, report.StudyInstanceUID, draft.StudyInstanceUID, "the registered study, never the caller's")
	require.Equal(t, storeBackModalityID, draft.Destination)
	require.False(t, draft.At.IsZero())
}

func TestRefusedWriteToStudyIsNotLogged(t *testing.T) {
	catalog := &storeBackModalities{}
	catalog.script(storeBackTenantID, storeBackModalityID, modalityReply{record: enabledModality(storeBackTenantID, storeBackModalityID)})
	harness := newStoreBackHarness(t, iamEntity.OwnerRole, nil, catalog)
	log := &acceptanceRecorder{}
	harness.service.MedLog = log

	response := postStoreBack(t, harness.handler, storeBackModalityID, forgedStudyUID, "application/pdf", "exec-unknown", forgedPDF())
	requireNoOrthancWrite(t, response, harness.recorder)
	require.Empty(t, log.drafts)
}
