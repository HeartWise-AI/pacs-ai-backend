package service

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"api-pacs/internal/medlog"
	"api-pacs/module/access/accessctx"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// MedLogFeedbackRecorder logs model votes in the AI usage log.
type MedLogFeedbackRecorder interface {
	RecordFeedback(ctx context.Context, tenantID string, draft medlog.FeedbackDraft) (bool, error)
}

// feedbackRating maps a vote to its coded rating.
func feedbackRating(feedbackType entity.FeedbackType) string {
	switch feedbackType {
	case entity.ApproveFeedbackType:
		return "up"
	case entity.RejectFeedbackType:
		return "down"
	}
	return "none"
}

// feedbackReasons returns the questionnaire answers as codes
// (questionnaire:answer) and whether the rater wrote free text, which is
// never logged.
func feedbackReasons(answers []types.ModelFeedbackAnswer) ([]string, bool) {
	var codes []string
	hasComment := false
	for _, answer := range answers {
		for i, answerID := range answer.QuestionnaireAnswerIDs {
			if strings.EqualFold(strings.TrimSpace(answerID), "text") {
				if i < len(answer.QuestionnaireAnswers) && strings.TrimSpace(answer.QuestionnaireAnswers[i]) != "" {
					hasComment = true
				}
				continue
			}
			codes = append(codes, strings.TrimSpace(answer.QuestionnaireID)+":"+strings.TrimSpace(answerID))
		}
	}
	return codes, hasComment
}

// recordModelFeedback logs a vote in the AI usage log. It never fails the
// vote: a vote without an execution (legacy) or on an execution without an
// output is counted in the service log and skipped.
func (service *InferenceCommandService) recordModelFeedback(ctx context.Context, draft medlog.FeedbackDraft, tenantID string) {
	recorder, ok := service.MedLog.(MedLogFeedbackRecorder)
	if service.MedLog == nil || !ok {
		return
	}
	draft.RaterRole = accessctx.Role(ctx)
	if draft.At.IsZero() {
		draft.At = time.Now()
	}
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := recorder.RecordFeedback(logCtx, tenantID, draft); err != nil {
		if errors.Is(err, medlog.ErrNoRun) || errors.Is(err, medlog.ErrNoOutput) {
			log.Printf("[medlog] model vote %s not logged: %v", draft.FeedbackID, err)
			return
		}
		log.Printf("[medlog] cannot log model vote %s: %v", draft.FeedbackID, err)
	}
}

// ModelFeedbackReader reads the stored model votes of a tenant.
type ModelFeedbackReader interface {
	SelectModelFeedbacksByTenantID(ctx context.Context, tenantID string) ([]entity.ModelFeedback, error)
	SelectModelFeedbackAnswersByFeedbackIDs(ctx context.Context, feedbackIDs []string) ([]entity.ModelFeedbackAnswer, error)
}

// FeedbackBackfillReport counts what a back-fill did. No identifiers.
type FeedbackBackfillReport struct {
	Votes        int `json:"votes"`
	Logged       int `json:"logged"`
	AlreadyThere int `json:"already_logged"`
	NoExecution  int `json:"no_execution"`
	NoOutput     int `json:"no_output"`
}

// BackfillModelFeedback logs the current state of every stored vote of a
// tenant, at the time it was last set. Changes and removals made before the
// log existed are lost; running it again adds nothing.
func BackfillModelFeedback(ctx context.Context, reader ModelFeedbackReader, recorder MedLogFeedbackRecorder, tenantID string) (FeedbackBackfillReport, error) {
	var report FeedbackBackfillReport
	votes, err := reader.SelectModelFeedbacksByTenantID(ctx, tenantID)
	if err != nil {
		return report, err
	}
	ids := make([]string, 0, len(votes))
	for _, vote := range votes {
		ids = append(ids, vote.ID)
	}
	answers, err := reader.SelectModelFeedbackAnswersByFeedbackIDs(ctx, ids)
	if err != nil {
		return report, err
	}
	byVote := map[string][]types.ModelFeedbackAnswer{}
	for _, answer := range answers {
		byVote[answer.ModelFeedbackID] = append(byVote[answer.ModelFeedbackID], types.ModelFeedbackAnswer{
			QuestionnaireID: answer.QuestionnaireID, QuestionnaireAnswerIDs: answer.QuestionnaireAnswerIDs,
			QuestionnaireAnswers: answer.QuestionnaireAnswers,
		})
	}
	for _, vote := range votes {
		report.Votes++
		if strings.TrimSpace(vote.ExecutionID) == "" {
			report.NoExecution++
			continue
		}
		reasons, hasComment := feedbackReasons(byVote[vote.ID])
		inserted, err := recorder.RecordFeedback(ctx, tenantID, medlog.FeedbackDraft{
			FeedbackID: vote.ID, ExecutionID: vote.ExecutionID, ProcessingRunID: vote.RunID, UserID: vote.UserID,
			Rating: feedbackRating(vote.FeedbackType), Action: "set", ReasonCodes: reasons, HasComment: hasComment,
			At: unixTime(vote.UpdatedAt, vote.CreatedAt), Backfilled: true,
		})
		switch {
		case errors.Is(err, medlog.ErrNoRun):
			report.NoExecution++
		case errors.Is(err, medlog.ErrNoOutput):
			report.NoOutput++
		case err != nil:
			return report, err
		case inserted:
			report.Logged++
		default:
			report.AlreadyThere++
		}
	}
	return report, nil
}

// unixTime reads a stored seconds or milliseconds timestamp.
func unixTime(values ...int) time.Time {
	for _, value := range values {
		switch {
		case value > 1_000_000_000_000:
			return time.UnixMilli(int64(value))
		case value > 0:
			return time.Unix(int64(value), 0)
		}
	}
	return time.Now()
}
