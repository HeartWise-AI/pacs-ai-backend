package repository

import (
	"context"
	"database/sql/driver"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

var allExecutionStatuses = []entity.InferenceIngestionProcessingJobStatus{
	entity.InferenceIngestionProcessingJobStatusPending,
	entity.InferenceIngestionProcessingJobStatusQueued,
	entity.InferenceIngestionProcessingJobStatusRunning,
	entity.InferenceIngestionProcessingJobStatusCompleted,
	entity.InferenceIngestionProcessingJobStatusFailed,
	entity.InferenceIngestionProcessingJobStatusSkipped,
	entity.InferenceIngestionProcessingJobStatusCancelled,
}

// Every (from, to) pair through the one transition function: an illegal one
// writes nothing, a legal one writes, and an execution that ends without a
// completion time gets one.
func TestApplyProcessingRunExecutionTransitionOverEveryPair(t *testing.T) {
	for _, from := range allExecutionStatuses {
		for _, to := range allExecutionStatuses {
			t.Run(fmt.Sprintf("%s to %s", from, to), func(t *testing.T) {
				database, mock, err := sqlmock.New()
				require.NoError(t, err)
				t.Cleanup(func() { database.Close() })
				now := time.Now().UTC()
				legal := from.CanTransitionTo(to)
				written := legal && from != to // the same status without an event says nothing new

				mock.ExpectBegin()
				mock.ExpectQuery("SELECT \\* FROM ingestion_processing_runs").
					WillReturnRows(processingRunStateRows(now, entity.InferenceIngestionProcessingRunPhaseQueued, 1, nil, nil))
				mock.ExpectQuery("SELECT \\* FROM ingestion_processing_jobs").
					WillReturnRows(processingExecutionStateRows(now, from, nil, nil, nil))
				if written {
					completedAt := sqlmock.Argument(nilArgument{})
					if to.IsTerminal() {
						completedAt = recentTimeArgument{}
					}
					mock.ExpectQuery("UPDATE ingestion_processing_jobs").
						WithArgs(to, nil, nil, nil, nil, nil, nil, nil, nil, nil, completedAt, "execution-1").
						WillReturnRows(processingExecutionStateRows(now, to, nil, nil, nil))
					mock.ExpectQuery("SELECT \\* FROM ingestion_processing_jobs").
						WillReturnRows(processingExecutionStateRows(now, to, nil, nil, nil))
					mock.ExpectQuery("UPDATE ingestion_processing_runs").
						WillReturnRows(processingRunStateRows(now, entity.InferenceIngestionProcessingRunPhaseQueued, 2, nil, nil))
					mock.ExpectCommit()
				} else {
					mock.ExpectRollback()
				}

				repository := InferenceProcessingRunRepository{
					PostgresSQLDBHandlerInterface: &processingRunTestHandler{db: sqlx.NewDb(database, "sqlmock")},
				}
				result, err := repository.ApplyProcessingRunExecutionTransition(
					context.Background(),
					types.ApplyInferenceIngestionProcessingTransition{
						TenantID: "tenant-a", ProcessingRunID: "run-2", ExecutionID: "execution-1",
						CandidateID: "candidate-1", ModelName: "EchoModel", Status: to,
					},
				)

				require.NoError(t, err)
				require.NoError(t, mock.ExpectationsWereMet())
				require.Equal(t, written, result.Changed)
				switch {
				case !legal:
					require.Equal(t, types.ProcessingTransitionOutcomeIgnored, result.Outcome)
					require.Equal(t, from, result.Execution.Status, "the caller sees the state that stands")
				case written:
					require.Equal(t, types.ProcessingTransitionOutcomeApplied, result.Outcome)
				default:
					require.Equal(t, types.ProcessingTransitionOutcomeReplayed, result.Outcome)
				}
			})
		}
	}
}

func TestExecutionTransitionIsIgnoredWhenTheExpectedStatusIsGone(t *testing.T) {
	pending := entity.InferenceIngestionProcessingJobStatusPending
	event := types.ApplyInferenceIngestionProcessingTransition{
		Status: entity.InferenceIngestionProcessingJobStatusFailed, ExpectedStatus: &pending,
	}
	for _, current := range allExecutionStatuses {
		outcome := unappliedTransitionOutcome(entity.InferenceIngestionProcessingRun{}, entity.InferenceIngestionProcessingJob{Status: current}, event)
		if current == pending {
			require.Empty(t, outcome)
		} else {
			require.Equal(t, types.ProcessingTransitionOutcomeIgnored, outcome, current)
		}
	}
}

// A finished execution keeps its reason and message whatever event repeats its
// status, and a repeated status only counts when it brings something new.
func TestRepeatedStatusIsWrittenOnlyWhenItSaysSomethingNew(t *testing.T) {
	jobID, eventID, sequence := "job-1", "event-9", int64(9)
	for _, status := range allExecutionStatuses {
		ordered := types.ApplyInferenceIngestionProcessingTransition{Status: status, EventID: &eventID, EventSequence: &sequence}
		withJob := types.ApplyInferenceIngestionProcessingTransition{Status: status, StudyServiceJobID: &jobID}
		bound := entity.InferenceIngestionProcessingJob{Status: status, StudyServiceJobID: &jobID}
		unbound := entity.InferenceIngestionProcessingJob{Status: status}

		require.Equal(t, types.ProcessingTransitionOutcomeReplayed, unappliedTransitionOutcome(entity.InferenceIngestionProcessingRun{}, bound, withJob), status)
		if status.IsTerminal() {
			require.Equal(t, types.ProcessingTransitionOutcomeReplayed, unappliedTransitionOutcome(entity.InferenceIngestionProcessingRun{}, bound, ordered), status)
			require.Equal(t, types.ProcessingTransitionOutcomeReplayed, unappliedTransitionOutcome(entity.InferenceIngestionProcessingRun{}, unbound, withJob), status)
		} else {
			require.Empty(t, unappliedTransitionOutcome(entity.InferenceIngestionProcessingRun{}, bound, ordered), "%s: a new attempt", status)
			require.Empty(t, unappliedTransitionOutcome(entity.InferenceIngestionProcessingRun{}, unbound, withJob), "%s: the missing job ID", status)
		}
	}
}

type nilArgument struct{}

func (nilArgument) Match(value driver.Value) bool { return value == nil }

type recentTimeArgument struct{}

func (recentTimeArgument) Match(value driver.Value) bool {
	at, isTime := value.(time.Time)
	return isTime && time.Since(at) < time.Minute
}
