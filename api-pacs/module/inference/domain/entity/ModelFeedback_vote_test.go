package entity

import "testing"

func TestFeedbackMovesEveryPair(t *testing.T) {
	const none, approve, reject = NoFeedbackType, ApproveFeedbackType, RejectFeedbackType
	refused := map[[2]FeedbackType]bool{{none, none}: true}
	for _, from := range []FeedbackType{none, approve, reject} {
		for _, to := range []FeedbackType{none, approve, reject, "MAYBE"} {
			want := !refused[[2]FeedbackType{from, to}] && to != "MAYBE"
			if got := from.CanMoveTo(to); got != want {
				t.Errorf("%q -> %q = %v, want %v", from, to, got, want)
			}
		}
	}
}

func TestModelFeedbackDocumentIDSeparatesReports(t *testing.T) {
	id := ModelFeedbackDocumentID("t", "u", "i", "m", "e")
	if id != ModelFeedbackDocumentID("t", "u", "i", "m", " e ") {
		t.Error("the same report must give the same id")
	}
	for _, other := range []string{
		ModelFeedbackDocumentID("t2", "u", "i", "m", "e"), ModelFeedbackDocumentID("t", "u2", "i", "m", "e"),
		ModelFeedbackDocumentID("t", "u", "i2", "m", "e"), ModelFeedbackDocumentID("t", "u", "i", "m2", "e"),
		ModelFeedbackDocumentID("t", "u", "i", "m", "e2"), ModelFeedbackDocumentID("t", "ui", "", "m", "e"),
	} {
		if other == id {
			t.Error("another vote has the same id")
		}
	}
}

func TestCurrentModelFeedbacksKeepsTheLatestDuplicate(t *testing.T) {
	votes := []ModelFeedback{
		{ID: "b", TenantID: "t", UserID: "u", ModelID: "m", ExecutionID: "e", FeedbackType: ApproveFeedbackType, UpdatedAt: 10},
		{ID: "other-user", TenantID: "t", UserID: "u2", ModelID: "m", ExecutionID: "e", UpdatedAt: 5},
		{ID: "c", TenantID: "t", UserID: "u", ModelID: "m", ExecutionID: "e", FeedbackType: RejectFeedbackType, UpdatedAt: 20},
		{ID: "a", TenantID: "t", UserID: "u", ModelID: "m", ExecutionID: "e", UpdatedAt: 10},
		{ID: "other-registration", TenantID: "t", UserID: "u", InferenceModelID: "i2", ModelID: "m", ExecutionID: "e", UpdatedAt: 1},
		{ID: "legacy", TenantID: "t", UserID: "u", ModelID: "m", UpdatedAt: 30},
	}
	got := CurrentModelFeedbacks(votes)
	if len(got) != 4 || got[0].ID != "c" || got[1].ID != "other-user" || got[3].ID != "legacy" {
		t.Fatalf("got %+v", got)
	}
}
