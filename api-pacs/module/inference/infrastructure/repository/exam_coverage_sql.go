package repository

// The rule of finality in SQL (entity.ExamCoverage.IsProvisional), in one
// place. It never depends on whether runs on a partial exam are enabled
// now: what an execution was sent of its exam is stored, and a stored
// coverage that does not say "whole" stays provisional whatever the switch
// says later. An execution without coverage was made with the feature off
// and is final, as it always was.

// provisionalExecutionSQL is TRUE for an execution (alias job, of the run
// alias run) that was made on a part of its exam, FALSE otherwise, never
// NULL: an ORDER BY on it puts the executions on the whole exam first,
// those without coverage among them.
//
// An execution that still waits to be sent with the coverage it was born
// with is not known to be on a part of the exam: it takes its coverage when
// it is sent. Nor is one that ended without having been sent (cancelled, or
// its model could not be started): it read nothing, and its failure is that
// of the run it belongs to. Once sent, an unknown coverage is provisional.
func provisionalExecutionSQL(run, job string) string {
	return `(` + run + `.id LIKE 'partial-exam-%' OR (` + job + `.exam_coverage IS NOT NULL
		AND ` + job + `.exam_coverage->>'kind' IS DISTINCT FROM 'whole'
		AND NOT (COALESCE(` + job + `.exam_coverage->>'reason', '') = 'unknown'
			AND (CAST(` + job + `.status AS text) = 'pending'
				OR (` + job + `.study_service_job_id IS NULL
					AND CAST(` + job + `.status AS text) IN ('failed', 'cancelled', 'skipped'))))))`
}

// shownExecutionOrderSQL orders the executions of one model on one exam so
// that the first is the one to show (service.resultToShow): one on the
// whole exam before any on a part of it; among those on a part, one that
// gave a result before one that did not (a run study-service did not start
// replaces no result); then the newest.
func shownExecutionOrderSQL(run, job string) string {
	provisional := provisionalExecutionSQL(run, job)
	return provisional + ` ASC,
		(` + provisional + ` AND CAST(` + job + `.status AS text) = 'completed') DESC,
		` + run + `.run_number DESC, ` + job + `.created_at DESC, ` + job + `.id DESC`
}
