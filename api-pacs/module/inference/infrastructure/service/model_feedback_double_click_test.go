package service

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// doubleClickStore lets two requests both look for the vote before either
// writes it.
type doubleClickStore struct {
	*feedbackStore
	mutex  sync.Mutex
	looked sync.WaitGroup
}

func (store *doubleClickStore) SelectModelFeedbackByUserModelID(ctx context.Context, data repositoryTypes.GetModelFeedbackByUserModelID) (entity.ModelFeedback, error) {
	store.mutex.Lock()
	feedback, err := store.feedbackStore.SelectModelFeedbackByUserModelID(ctx, data)
	store.mutex.Unlock()
	store.looked.Done()
	store.looked.Wait()
	return feedback, err
}

func (store *doubleClickStore) UpsertModelFeedback(ctx context.Context, data repositoryTypes.UpsertModelFeedback) (bool, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.feedbackStore.UpsertModelFeedback(ctx, data)
}

type lockedRecorder struct {
	MedLogRecorder
	recorder *fakeFeedbackRecorder
	mutex    *sync.Mutex
}

func (locked lockedRecorder) RecordFeedback(ctx context.Context, tenantID string, draft medlog.FeedbackDraft) (bool, error) {
	locked.mutex.Lock()
	defer locked.mutex.Unlock()
	return locked.recorder.RecordFeedback(ctx, tenantID, draft)
}

// The harm: both clicks missed the lookup and each stored a vote.
func TestTwoQuickClicksStoreOneVote(t *testing.T) {
	store := &doubleClickStore{feedbackStore: newFeedbackStore()}
	store.looked.Add(2)
	recorder := &fakeFeedbackRecorder{}
	var logged sync.Mutex
	command := &InferenceCommandService{
		InferenceQueryRepositoryInterface: store, InferenceCommandRepositoryInterface: store,
		MedLog: lockedRecorder{recorder: recorder, mutex: &logged},
	}
	vote := reportVote("execution-1", entity.RejectFeedbackType)
	vote.ModelFeedbackAnswers = []serviceTypes.ModelFeedbackAnswer{{QuestionnaireID: "q1", QuestionnaireAnswerIDs: []string{"wrong_view"}}}
	var clicks sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		clicks.Add(1)
		go func() { defer clicks.Done(); errs[i] = command.UpdateModelFeedback(context.Background(), vote) }()
	}
	clicks.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Len(t, store.feedbacks, 1)
	require.Len(t, store.answers, 1)
	require.Len(t, recorder.drafts, 2)
	require.ElementsMatch(t, []string{"set", "changed"}, []string{recorder.drafts[0].Action, recorder.drafts[1].Action})
}

func TestWithdrawRemovesOldDuplicatesAndIsRepeatable(t *testing.T) {
	store := newFeedbackStore()
	for _, id := range []string{"old-1", "old-2"} {
		store.feedbacks[id] = entity.ModelFeedback{ID: id, TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0",
			InferenceModelID: "inference-model-a", ExecutionID: "execution-1", FeedbackType: entity.ApproveFeedbackType}
		store.answers["answer-"+id] = entity.ModelFeedbackAnswer{ID: "answer-" + id, ModelFeedbackID: id}
	}
	recorder := &fakeFeedbackRecorder{}
	command, _ := feedbackStoreServices(store)
	command.MedLog = lockedRecorder{recorder: recorder, mutex: &sync.Mutex{}}
	remove := serviceTypes.RemoveModelFeedback{TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0", ExecutionID: "execution-1"}
	for range 2 {
		require.NoError(t, command.RemoveModelFeedback(context.Background(), remove))
		require.Empty(t, store.feedbacks)
		require.Empty(t, store.answers)
	}
	require.Len(t, recorder.drafts, 1, "one withdrawal is logged")
}

func TestUnknownVoteIsRefused(t *testing.T) {
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)
	for _, vote := range []entity.FeedbackType{"", "MAYBE"} {
		require.EqualError(t, command.UpdateModelFeedback(context.Background(), reportVote("execution-1", vote)), apiError.InvalidPayload)
	}
	require.Empty(t, store.feedbacks)
}

// Votes A1 and A2 on one registration, B1 on another, in the order A1, B1, A2.
func threeVotes(store *feedbackStore) {
	for id, vote := range map[string]entity.ModelFeedback{
		"A1": {InferenceModelID: "registration-a", UpdatedAt: 30}, "B1": {InferenceModelID: "registration-b", UpdatedAt: 20},
		"A2": {InferenceModelID: "registration-a", UpdatedAt: 10},
	} {
		vote.ID, vote.TenantID, vote.UserID, vote.ModelID = id, "tenant-a", "user-a", "inference-model-a-1.0.0"
		vote.ExecutionID, vote.FeedbackType = "execution-1", entity.ApproveFeedbackType
		store.feedbacks[id] = vote
	}
}

// The harm: the vote on the other registration stopped the removal, and the
// older duplicate came back.
func TestWithdrawReachesDuplicatesOlderThanAnotherRegistrationsVote(t *testing.T) {
	store := newFeedbackStore()
	threeVotes(store)
	command, _ := feedbackStoreServices(store)
	require.NoError(t, command.RemoveModelFeedback(context.Background(), serviceTypes.RemoveModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0", ExecutionID: "execution-1"}))
	require.Len(t, store.feedbacks, 1)
	require.Contains(t, store.feedbacks, "B1")
}

// The harm: a newer vote on another registration hid the stored vote, and the
// update stored a second one.
func TestUpdateFindsTheVoteOfItsOwnRegistration(t *testing.T) {
	store := newFeedbackStore()
	threeVotes(store)
	command, _ := feedbackStoreServices(store)
	vote := reportVote("execution-1", entity.RejectFeedbackType)
	vote.InferenceModelID = "registration-b"
	require.NoError(t, command.UpdateModelFeedback(context.Background(), vote))
	require.Len(t, store.feedbacks, 3)
	require.Equal(t, entity.RejectFeedbackType, store.feedbacks["B1"].FeedbackType)
}
