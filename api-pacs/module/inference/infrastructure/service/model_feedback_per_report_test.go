package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// feedbackStore is an in-memory stand-in for the model_feedbacks and
// model_feedback_answers collections, keyed like the Firestore repository:
// one vote per (tenant, user, model version, execution).
type feedbackStore struct {
	domainRepository.InferenceQueryRepositoryInterface
	domainRepository.InferenceCommandRepositoryInterface
	feedbacks  map[string]entity.ModelFeedback
	answers    map[string]entity.ModelFeedbackAnswer
	selections []repositoryTypes.GetModelFeedbackByUserModelID
}

func newFeedbackStore() *feedbackStore {
	return &feedbackStore{feedbacks: map[string]entity.ModelFeedback{}, answers: map[string]entity.ModelFeedbackAnswer{}}
}

func (store *feedbackStore) SelectModelFeedbackByUserModelID(ctx context.Context, data repositoryTypes.GetModelFeedbackByUserModelID) (entity.ModelFeedback, error) {
	store.selections = append(store.selections, data)
	votes, _ := store.SelectModelFeedbacksOfReport(ctx, data)
	if len(votes) == 0 {
		return entity.ModelFeedback{}, errors.New(apiError.MissingRecord)
	}
	return votes[0], nil
}

// Mirrors the repository: the named vote comes first, then the latest.
func (store *feedbackStore) SelectModelFeedbacksOfReport(_ context.Context, data repositoryTypes.GetModelFeedbackByUserModelID) ([]entity.ModelFeedback, error) {
	votes := []entity.ModelFeedback{}
	for _, feedback := range store.feedbacks {
		if feedback.TenantID == data.TenantID && feedback.UserID == data.UserID && feedback.ModelID == data.ModelID &&
			feedback.ExecutionID == strings.TrimSpace(data.ExecutionID) &&
			(data.InferenceModelID == "" || feedback.InferenceModelID == data.InferenceModelID) {
			votes = append(votes, feedback)
		}
	}
	sort.Slice(votes, func(i, j int) bool {
		if data.PreferredID != "" && (votes[i].ID == data.PreferredID || votes[j].ID == data.PreferredID) {
			return votes[i].ID == data.PreferredID
		}
		return votes[i].Supersedes(votes[j])
	})
	return votes, nil
}

func (store *feedbackStore) SelectModelFeedbackAnswersByFeedbackID(_ context.Context, feedbackID string) ([]entity.ModelFeedbackAnswer, error) {
	answers := []entity.ModelFeedbackAnswer{}
	for _, answer := range store.answers {
		if answer.ModelFeedbackID == feedbackID {
			answers = append(answers, answer)
		}
	}
	if len(answers) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}
	return answers, nil
}

func (store *feedbackStore) UpsertModelFeedback(_ context.Context, data repositoryTypes.UpsertModelFeedback) (bool, error) {
	feedback, exists := store.feedbacks[data.ID]
	if !exists {
		feedback = entity.ModelFeedback{
			ID: data.ID, TenantID: data.TenantID, UserID: data.UserID,
			InferenceModelID: data.InferenceModelID, ModelID: data.ModelID,
		}
	}
	feedback.FeedbackType = data.FeedbackType
	feedback.RunID = data.RunID
	feedback.ExecutionID = data.ExecutionID
	feedback.StudyServiceJobID = data.StudyServiceJobID
	store.feedbacks[data.ID] = feedback
	store.replaceAnswers(data.ID, data.Answers)
	return !exists, nil
}

func (store *feedbackStore) DeleteModelFeedbacks(_ context.Context, ids []string) (bool, error) {
	deleted := false
	for _, id := range ids {
		_, exists := store.feedbacks[id]
		deleted = deleted || exists
		delete(store.feedbacks, id)
		store.replaceAnswers(id, nil)
	}
	return deleted, nil
}

func (store *feedbackStore) replaceAnswers(feedbackID string, answers []repositoryTypes.AddModelFeedbackAnswer) {
	for id, answer := range store.answers {
		if answer.ModelFeedbackID == feedbackID {
			delete(store.answers, id)
		}
	}
	for _, answer := range answers {
		store.answers[answer.ID] = entity.ModelFeedbackAnswer{
			ID: answer.ID, ModelFeedbackID: answer.ModelFeedbackID, QuestionnaireID: answer.QuestionnaireID,
			QuestionnaireAnswerIDs: answer.QuestionnaireAnswerIDs,
		}
	}
}

func (store *feedbackStore) feedbackFor(executionID string) (entity.ModelFeedback, bool) {
	for _, feedback := range store.feedbacks {
		if feedback.ExecutionID == executionID {
			return feedback, true
		}
	}
	return entity.ModelFeedback{}, false
}

func feedbackStoreServices(store *feedbackStore) (*InferenceCommandService, *InferenceQueryService) {
	return &InferenceCommandService{
			InferenceQueryRepositoryInterface:   store,
			InferenceCommandRepositoryInterface: store,
		}, &InferenceQueryService{
			InferenceQueryRepositoryInterface: store,
		}
}

func reportVote(executionID string, feedbackType entity.FeedbackType) serviceTypes.UpdateModelFeedback {
	return serviceTypes.UpdateModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", InferenceModelID: "inference-model-a",
		ModelID: "inference-model-a-1.0.0", FeedbackType: feedbackType,
		RunID: "run-" + executionID, ExecutionID: executionID,
	}
}

func TestTwoReportsOfTheSameModelGiveTwoVotes(t *testing.T) {
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)

	require.NoError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-1", entity.ApproveFeedbackType)))
	require.NoError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-2", entity.RejectFeedbackType)))

	require.Len(t, store.feedbacks, 2)
	first, ok := store.feedbackFor("execution-1")
	require.True(t, ok)
	require.Equal(t, entity.ApproveFeedbackType, first.FeedbackType)
	second, ok := store.feedbackFor("execution-2")
	require.True(t, ok)
	require.Equal(t, entity.RejectFeedbackType, second.FeedbackType)
	require.NotEqual(t, first.ID, second.ID)
	require.Equal(t, "execution-1", store.selections[0].ExecutionID)
	require.Equal(t, "execution-2", store.selections[1].ExecutionID)
}

func TestSecondCreateWithoutIDUpdatesTheReportVote(t *testing.T) {
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)

	require.NoError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-1", entity.ApproveFeedbackType)))
	created, _ := store.feedbackFor("execution-1")

	again := reportVote("execution-1", entity.RejectFeedbackType)
	again.ModelFeedbackAnswers = []serviceTypes.ModelFeedbackAnswer{{
		QuestionnaireID: "default-reject-reason", QuestionnaireAnswerIDs: []string{"missed-finding"},
	}}
	require.NoError(t, command.UpdateModelFeedback(context.Background(), again))
	require.NoError(t, command.UpdateModelFeedback(context.Background(), again))

	require.Len(t, store.feedbacks, 1, "no duplicate vote for the same report")
	updated, _ := store.feedbackFor("execution-1")
	require.Equal(t, created.ID, updated.ID)
	require.Equal(t, entity.RejectFeedbackType, updated.FeedbackType)
	require.Len(t, store.answers, 1, "answers are replaced, not accumulated")
	for _, answer := range store.answers {
		require.Equal(t, created.ID, answer.ModelFeedbackID)
		require.Equal(t, "default-reject-reason", answer.QuestionnaireID)
	}
}

func TestUpdateWithIDOfAnotherReportIsForbidden(t *testing.T) {
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)
	require.NoError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-1", entity.ApproveFeedbackType)))
	first, _ := store.feedbackFor("execution-1")

	other := reportVote("execution-2", entity.RejectFeedbackType)
	other.ID = &first.ID
	require.EqualError(t, command.UpdateModelFeedback(context.Background(), other), apiError.ForbiddenAccess)

	same := reportVote("execution-1", entity.RejectFeedbackType)
	same.ID = &first.ID
	require.NoError(t, command.UpdateModelFeedback(context.Background(), same))
	require.Len(t, store.feedbacks, 1)
}

func TestGetAndRemoveAreScopedByExecution(t *testing.T) {
	store := newFeedbackStore()
	command, query := feedbackStoreServices(store)
	require.NoError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-1", entity.ApproveFeedbackType)))
	require.NoError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-2", entity.RejectFeedbackType)))

	got, err := query.GetModelFeedBackByUser(context.Background(), serviceTypes.GetModelFeedbackByUser{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0", ExecutionID: "execution-2",
	})
	require.NoError(t, err)
	require.Equal(t, entity.RejectFeedbackType, got.FeedbackType)

	_, err = query.GetModelFeedBackByUser(context.Background(), serviceTypes.GetModelFeedbackByUser{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0",
	})
	require.EqualError(t, err, apiError.MissingRecord, "without executionId only report-less votes match")

	require.NoError(t, command.RemoveModelFeedback(context.Background(), serviceTypes.RemoveModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0", ExecutionID: "execution-1",
	}))
	require.Len(t, store.feedbacks, 1)
	_, ok := store.feedbackFor("execution-1")
	require.False(t, ok)
	_, ok = store.feedbackFor("execution-2")
	require.True(t, ok, "removing one report's vote leaves the other")
}

func TestVotesWithoutExecutionBehaveAsBefore(t *testing.T) {
	store := newFeedbackStore()
	command, query := feedbackStoreServices(store)
	legacy := reportVote("", entity.ApproveFeedbackType)
	legacy.RunID = ""

	require.NoError(t, command.UpdateModelFeedback(context.Background(), legacy))
	legacy.FeedbackType = entity.RejectFeedbackType
	require.NoError(t, command.UpdateModelFeedback(context.Background(), legacy))
	require.Len(t, store.feedbacks, 1)

	got, err := query.GetModelFeedBackByUser(context.Background(), serviceTypes.GetModelFeedbackByUser{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0",
	})
	require.NoError(t, err)
	require.Equal(t, entity.RejectFeedbackType, got.FeedbackType)
	require.Equal(t, "", store.selections[0].ExecutionID)

	require.NoError(t, command.RemoveModelFeedback(context.Background(), serviceTypes.RemoveModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0",
	}))
	require.Empty(t, store.feedbacks)
}

// Older duplicate votes for one report (created before updates reused the
// existing vote) must stay updatable by their own id (Codex review on #370).
func TestUpdateNamingAnOlderDuplicateVoteSucceeds(t *testing.T) {
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)
	for _, id := range []string{"vote-a", "vote-b"} {
		store.feedbacks[id] = entity.ModelFeedback{
			ID: id, TenantID: "tenant-a", UserID: "user-a", InferenceModelID: "inference-model-a",
			ModelID: "inference-model-a-1.0.0", FeedbackType: entity.ApproveFeedbackType, ExecutionID: "execution-1",
		}
	}

	update := reportVote("execution-1", entity.RejectFeedbackType)
	older := "vote-a"
	update.ID = &older
	require.NoError(t, command.UpdateModelFeedback(context.Background(), update))

	require.Equal(t, "vote-a", store.selections[0].PreferredID)
	require.Equal(t, entity.RejectFeedbackType, store.feedbacks["vote-a"].FeedbackType)
	require.Equal(t, entity.ApproveFeedbackType, store.feedbacks["vote-b"].FeedbackType)
	require.Len(t, store.feedbacks, 2)
}
