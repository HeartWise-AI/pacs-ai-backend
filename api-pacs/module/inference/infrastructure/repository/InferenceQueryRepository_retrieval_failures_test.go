package repository

import (
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// An exam its PACS announces with no image is closed for good: it is not
// listed among the retrieval failures, where it could only be retried.
func TestRetrievalFailuresLeaveOutEmptyExams(t *testing.T) {
	handler := &processingRunTestHandler{}
	var asked bool
	handler.query = func(query string, model interface{}, target interface{}) error {
		asked = true
		require.NotContains(t, query, "::", "sqlx named queries corrupt PostgreSQL double-colon casts")
		require.Contains(t, query, "(status = :failed_status OR last_retrieval_error IS NOT NULL) AND COALESCE(last_retrieval_state, '') <> :empty_exam_state")
		arguments := model.(map[string]interface{})
		require.Equal(t, "empty_exam", arguments["empty_exam_state"])
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, arguments["failed_status"])
		_, _, err := sqlx.Named(query, arguments)
		require.NoError(t, err)
		candidates := target.(*[]entity.InferenceIngestionCandidate)
		*candidates = append(*candidates, entity.InferenceIngestionCandidate{ID: "candidate-a"})
		return nil
	}

	repository := InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}
	_, err := repository.ListInferenceIngestionCandidates(types.ListInferenceIngestionCandidates{
		TenantID: "tenant-a", RetrievalFailures: true,
	})

	require.NoError(t, err)
	require.True(t, asked)
}
