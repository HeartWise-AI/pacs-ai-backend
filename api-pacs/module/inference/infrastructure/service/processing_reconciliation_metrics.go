package service

import "log"

type ProcessingReconciliationCycleMetrics struct {
	Checked    int
	Repaired   int
	Failed     int
	Unresolved int
	// Redispatched counts pending executions whose lost dispatch was started
	// again in this cycle.
	Redispatched int
	// Expired counts automatic runs closed because they never ran.
	Expired int
	// ClosedStuck counts executions this cycle ended because nothing would
	// ever have moved them on (see processing_run_stuck.go).
	ClosedStuck int
}

type ProcessingReconciliationMetricsRecorder interface {
	RecordProcessingReconciliationCycle(ProcessingReconciliationCycleMetrics)
}

// LoggingProcessingReconciliationMetricsRecorder emits one stable structured
// summary per cycle for the existing log-based operational pipeline.
type LoggingProcessingReconciliationMetricsRecorder struct{}

func (*LoggingProcessingReconciliationMetricsRecorder) RecordProcessingReconciliationCycle(
	metrics ProcessingReconciliationCycleMetrics,
) {
	log.Printf("[Ingestion reconciliation metrics] checked=%d repaired=%d failed=%d unresolved=%d redispatched=%d expired=%d closed_stuck=%d",
		metrics.Checked,
		metrics.Repaired,
		metrics.Failed,
		metrics.Unresolved,
		metrics.Redispatched,
		metrics.Expired,
		metrics.ClosedStuck,
	)
}
