package repository

import (
	"github.com/lib/pq"

	"api-pacs/module/inference/domain/entity"
)

// The results and the runs of the models the site hides (":hidden" in
// RETIRED_MODELS) stay stored and are left out of what is listed. Without
// such a model every fragment is empty, and the statements are as they were.

// hiddenModelsArgument adds the hidden models to the arguments of a statement;
// false when there are none.
func hiddenModelsArgument(args map[string]interface{}) bool {
	names := entity.HiddenModelNames()
	if len(names) == 0 {
		return false
	}
	args["hidden_models"] = pq.Array(names)
	return true
}

func modelHiddenSQL(alias string) string {
	return `LOWER(BTRIM(` + alias + `.model_name)) = ANY(:hidden_models)`
}

// hiddenModelsFilter keeps the rows of alias whose model is not hidden.
func hiddenModelsFilter(alias string, args map[string]interface{}) string {
	if !hiddenModelsArgument(args) {
		return ""
	}
	return ` AND NOT ` + modelHiddenSQL(alias)
}

// hiddenRunsFilter keeps the runs of alias, except those made of hidden
// models only.
func hiddenRunsFilter(alias string, args map[string]interface{}) string {
	if !hiddenModelsArgument(args) {
		return ""
	}
	executions := `EXISTS (
			SELECT 1 FROM ingestion_processing_jobs hidden_jobs
			WHERE hidden_jobs.processing_run_id = ` + alias + `.id AND `
	return ` AND (NOT ` + executions + modelHiddenSQL("hidden_jobs") + `)
			OR ` + executions + `NOT ` + modelHiddenSQL("hidden_jobs") + `))`
}

// hiddenCandidatesFilter keeps the ingestion candidates of alias, except those
// of a hidden model's ingestion job that no other model used: nothing will
// come of them.
func hiddenCandidatesFilter(alias string, args map[string]interface{}) string {
	if !hiddenModelsArgument(args) {
		return ""
	}
	return ` AND (NOT EXISTS (
			SELECT 1 FROM ingestion_jobs hidden_ingestion
			WHERE hidden_ingestion.id = ` + alias + `.ingestion_job_id AND ` + modelHiddenSQL("hidden_ingestion") + `)
		OR EXISTS (
			SELECT 1 FROM ingestion_processing_jobs shown_jobs
			WHERE shown_jobs.candidate_id = ` + alias + `.id AND NOT ` + modelHiddenSQL("shown_jobs") + `))`
}
