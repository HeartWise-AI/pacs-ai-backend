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

func (store *doubleClickStore) SelectModelFeedbackAnswersByFeedbackID(ctx context.Context, id string) ([]entity.ModelFeedbackAnswer, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.feedbackStore.SelectModelFeedbackAnswersByFeedbackID(ctx, id)
}

func (store *doubleClickStore) UpsertModelFeedback(ctx context.Context, data repositoryTypes.UpsertModelFeedback) (bool, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.feedbackStore.UpsertModelFeedback(ctx, data)
}

func (store *doubleClickStore) InsertModelFeedbackAnswer(ctx context.Context, data repositoryTypes.AddModelFeedbackAnswer) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.feedbackStore.InsertModelFeedbackAnswer(ctx, data)
}

func (store *doubleClickStore) DeleteModelFeedbackAnswer(ctx context.Context, id string) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.feedbackStore.DeleteModelFeedbackAnswer(ctx, id)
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
