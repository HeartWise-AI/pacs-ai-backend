package repository

import (
	"context"
	"os"
	"sync"
	"testing"

	firebase "firebase.google.com/go/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// Runs against the Firestore emulator:
// FIRESTORE_EMULATOR_HOST=127.0.0.1:8080 go test ./module/inference/infrastructure/repository/
func TestVoteIsCreatedOnceThenUpdatedInFirestore(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST not set")
	}
	ctx := context.Background()
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: "demo-votes"})
	require.NoError(t, err)
	sdk := &firebaseadmin.FirebaseAdminSDK{App: app}
	command := &InferenceCommandRepository{FirebaseAdminSDK: sdk}
	query := &InferenceQueryRepository{FirebaseAdminSDK: sdk}
	vote := types.UpsertModelFeedback{
		ID: entity.ModelFeedbackDocumentID("t", "u", "i", "m", "e"), TenantID: "t", UserID: "u",
		InferenceModelID: "i", ModelID: "m", ExecutionID: "e", FeedbackType: entity.ApproveFeedbackType,
	}
	t.Cleanup(func() { _, _ = command.DeleteModelFeedbacks(ctx, []string{vote.ID}) })
	created, err := command.UpsertModelFeedback(ctx, vote)
	require.NoError(t, err)
	require.True(t, created)
	vote.FeedbackType = entity.RejectFeedbackType
	created, err = command.UpsertModelFeedback(ctx, vote)
	require.NoError(t, err)
	require.False(t, created)
	votes, err := query.SelectModelFeedbacksByTenantID(ctx, "t")
	require.NoError(t, err)
	require.Len(t, votes, 1)
	require.Equal(t, entity.RejectFeedbackType, votes[0].FeedbackType)

	// The answers are always those of the vote that was written last.
	reject, approve := vote, vote
	approve.FeedbackType = entity.ApproveFeedbackType
	reject.Answers = []types.AddModelFeedbackAnswer{
		{ID: entity.ModelFeedbackAnswerDocumentID(vote.ID, "q1", 0), ModelFeedbackID: vote.ID, QuestionnaireID: "q1"},
		{ID: entity.ModelFeedbackAnswerDocumentID(vote.ID, "q2", 1), ModelFeedbackID: vote.ID, QuestionnaireID: "q2"},
	}
	for range 2 {
		var clicks sync.WaitGroup
		for _, click := range []types.UpsertModelFeedback{reject, approve} {
			clicks.Add(1)
			go func() {
				defer clicks.Done()
				_, err := command.UpsertModelFeedback(ctx, click)
				assert.NoError(t, err)
			}()
		}
		clicks.Wait()
		stored, err := query.SelectModelFeedbackByUserModelID(ctx, types.GetModelFeedbackByUserModelID{TenantID: "t", UserID: "u", ModelID: "m", ExecutionID: "e"})
		require.NoError(t, err)
		answers, err := query.SelectModelFeedbackAnswersByFeedbackIDs(ctx, []string{vote.ID})
		require.NoError(t, err)
		require.Len(t, answers, map[entity.FeedbackType]int{entity.RejectFeedbackType: 2, entity.ApproveFeedbackType: 0}[stored.FeedbackType])
	}

	// The harm: a vote whose answers could not be stored was kept without them.
	_, err = command.UpsertModelFeedback(ctx, approve)
	require.NoError(t, err)
	broken := reject
	broken.Answers = []types.AddModelFeedbackAnswer{reject.Answers[0], {ID: "not/a-document", ModelFeedbackID: vote.ID}}
	_, err = command.UpsertModelFeedback(ctx, broken)
	require.Error(t, err)
	stored, err := query.SelectModelFeedbackByUserModelID(ctx, types.GetModelFeedbackByUserModelID{TenantID: "t", UserID: "u", ModelID: "m", ExecutionID: "e"})
	require.NoError(t, err)
	require.Equal(t, entity.ApproveFeedbackType, stored.FeedbackType)

	// Two withdrawals: one finds the vote, and no answer is left behind.
	_, err = command.UpsertModelFeedback(ctx, reject)
	require.NoError(t, err)
	found := make([]bool, 2)
	var clicks sync.WaitGroup
	for i := range found {
		clicks.Add(1)
		go func() {
			defer clicks.Done()
			var err error
			found[i], err = command.DeleteModelFeedbacks(ctx, []string{vote.ID})
			assert.NoError(t, err)
		}()
	}
	clicks.Wait()
	require.ElementsMatch(t, []bool{true, false}, found)
	answers, err := query.SelectModelFeedbackAnswersByFeedbackIDs(ctx, []string{vote.ID})
	require.NoError(t, err)
	require.Empty(t, answers)
}
