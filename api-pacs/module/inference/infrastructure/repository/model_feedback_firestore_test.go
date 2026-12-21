package repository

import (
	"context"
	"os"
	"testing"

	firebase "firebase.google.com/go/v4"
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
	t.Cleanup(func() { _ = command.DeleteModelFeedback(ctx, vote.ID) })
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

	answer := types.AddModelFeedbackAnswer{ID: entity.ModelFeedbackAnswerDocumentID(vote.ID, "q", 0), ModelFeedbackID: vote.ID, QuestionnaireID: "q"}
	require.NoError(t, command.InsertModelFeedbackAnswer(ctx, answer))
	require.NoError(t, command.InsertModelFeedbackAnswer(ctx, answer), "the same answer twice")
	t.Cleanup(func() { _ = command.DeleteModelFeedbackAnswer(ctx, answer.ID) })
}
