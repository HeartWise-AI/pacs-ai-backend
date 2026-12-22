package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
)

// NoFeedbackType is the state of a report the user has not voted on, or whose
// vote was withdrawn: no document exists.
const NoFeedbackType FeedbackType = ""

// feedbackMoves lists every allowed vote change. Voting the same way again
// replaces the questionnaire answers.
var feedbackMoves = map[FeedbackType][]FeedbackType{
	NoFeedbackType:      {ApproveFeedbackType, RejectFeedbackType},
	ApproveFeedbackType: {ApproveFeedbackType, RejectFeedbackType, NoFeedbackType},
	RejectFeedbackType:  {ApproveFeedbackType, RejectFeedbackType, NoFeedbackType},
}

// CanMoveTo reports whether a vote may go from feedbackType to next.
func (feedbackType FeedbackType) CanMoveTo(next FeedbackType) bool {
	return slices.Contains(feedbackMoves[feedbackType], next)
}

// ModelFeedbackDocumentID names the one vote of a user on one report, so two
// first clicks at the same time write the same document. Votes stored before
// this rule keep their random id.
func ModelFeedbackDocumentID(tenantID, userID, inferenceModelID, modelID, executionID string) string {
	return feedbackDocumentID(tenantID, userID, inferenceModelID, modelID, strings.TrimSpace(executionID))
}

// ModelFeedbackAnswerDocumentID names the answer of a vote to a question;
// position tells apart questions sent with the same id.
func ModelFeedbackAnswerDocumentID(feedbackID, questionnaireID string, position int) string {
	return feedbackDocumentID(feedbackID, questionnaireID, strconv.Itoa(position))
}

func feedbackDocumentID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Supersedes reports whether a vote is the current one of two duplicates: the
// most recently updated, then the smallest id.
func (entity ModelFeedback) Supersedes(other ModelFeedback) bool {
	if entity.UpdatedAt != other.UpdatedAt {
		return entity.UpdatedAt > other.UpdatedAt
	}
	return entity.ID < other.ID
}

// CurrentModelFeedbacks keeps one vote per (tenant, user, registration, model
// version, report), the current one, in the order given. Duplicates stored before votes
// had one document id stay in the store.
func CurrentModelFeedbacks(feedbacks []ModelFeedback) []ModelFeedback {
	type key struct{ tenant, user, inferenceModel, model, execution string }
	current := make([]ModelFeedback, 0, len(feedbacks))
	position := make(map[key]int, len(feedbacks))
	for _, feedback := range feedbacks {
		k := key{feedback.TenantID, feedback.UserID, feedback.InferenceModelID, feedback.ModelID, strings.TrimSpace(feedback.ExecutionID)}
		i, seen := position[k]
		if !seen {
			position[k] = len(current)
			current = append(current, feedback)
		} else if feedback.Supersedes(current[i]) {
			current[i] = feedback
		}
	}
	return current
}
