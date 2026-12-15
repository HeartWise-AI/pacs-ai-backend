package service

import (
	"context"
	"testing"

	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

type fakeVotes struct{}

func (fakeVotes) SelectModelFeedbacksByTenantID(context.Context, string) ([]entity.ModelFeedback, error) {
	return []entity.ModelFeedback{
		{ID: "fb-1", UserID: "u", FeedbackType: entity.RejectFeedbackType, ExecutionID: "job-1", UpdatedAt: 1796760000},
		{ID: "fb-legacy", UserID: "u", FeedbackType: entity.ApproveFeedbackType},
		{ID: "fb-pending", UserID: "u", FeedbackType: entity.ApproveFeedbackType, ExecutionID: "job-running"},
	}, nil
}

func (fakeVotes) SelectModelFeedbackAnswersByFeedbackIDs(context.Context, []string) ([]entity.ModelFeedbackAnswer, error) {
	return []entity.ModelFeedbackAnswer{{ModelFeedbackID: "fb-1", QuestionnaireID: "q1",
		QuestionnaireAnswerIDs: []string{"wrong_view", "text"}, QuestionnaireAnswers: []string{"Wrong view", "free words"}}}, nil
}

type fakeFeedbackRecorder struct{ drafts []medlog.FeedbackDraft }

func (f *fakeFeedbackRecorder) RecordFeedback(_ context.Context, _ string, draft medlog.FeedbackDraft) (bool, error) {
	if draft.ExecutionID == "job-running" {
		return false, medlog.ErrNoOutput
	}
	if draft.ExecutionID == "" && draft.ModelID == "" {
		return false, medlog.ErrNoRun
	}
	f.drafts = append(f.drafts, draft)
	return true, nil
}

func TestBackfillModelFeedbackLogsEachVoteOnceWithCodesOnly(t *testing.T) {
	recorder := &fakeFeedbackRecorder{}
	report, err := BackfillModelFeedback(context.Background(), fakeVotes{}, recorder, "t")
	if err != nil {
		t.Fatal(err)
	}
	if report.Votes != 3 || report.Logged != 1 || report.NoExecution != 1 || report.NoOutput != 1 {
		t.Fatalf("report = %+v", report)
	}
	draft := recorder.drafts[0]
	if draft.Rating != "down" || !draft.Backfilled || !draft.HasComment || len(draft.ReasonCodes) != 1 || draft.ReasonCodes[0] != "q1:wrong_view" {
		t.Fatalf("draft = %+v", draft)
	}
	if draft.At.Unix() != 1796760000 {
		t.Fatalf("vote time = %v", draft.At)
	}
}

func TestFeedbackReasonsSkipFreeText(t *testing.T) {
	codes, comment := feedbackReasons([]types.ModelFeedbackAnswer{{QuestionnaireID: "q2", QuestionnaireAnswerIDs: []string{"text"}, QuestionnaireAnswers: []string{" "}}})
	if len(codes) != 0 || comment {
		t.Fatalf("codes %v comment %v", codes, comment)
	}
}
