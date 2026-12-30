package types

import (
	"os"
	"strconv"
	"strings"
)

// MaximumWorklistHeadlineStudies is the most studies one request may name.
const MaximumWorklistHeadlineStudies = 50

// WorklistHeadlinesEnabled reports whether WORKLIST_HEADLINES_ENABLED turns the
// main results of the study list on. Off by default: the route answers 404.
func WorklistHeadlinesEnabled() bool {
	on, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("WORKLIST_HEADLINES_ENABLED")))
	return err == nil && on
}

// GetWorklistHeadlines asks for the main result of the studies of one page.
type GetWorklistHeadlines struct {
	TenantID          string
	StudyInstanceUIDs []string
	// Allowed keeps the results of the models the signed-in user may see: the
	// filter of the latest-results route. Nil keeps them all.
	Allowed func(StudyLatestModelResults) StudyLatestModelResults
}

// HeadlineText is a text in French and in English.
type HeadlineText struct {
	FR string `json:"fr"`
	EN string `json:"en"`
}

// WorklistHeadlineLine is what one model says on one topic. Level is
// "abnormal", "normal" or "none".
type WorklistHeadlineLine struct {
	Topic        HeadlineText `json:"topic"`
	Text         HeadlineText `json:"text"`
	Level        string       `json:"level"`
	ModelName    string       `json:"modelName"`
	ModelVersion string       `json:"modelVersion"`
	// RunID and ExecutionID are empty for a run api-pacs did not start.
	RunID       string `json:"runId"`
	ExecutionID string `json:"executionId"`
}

// WorklistHeadline is the main result of one study. Headline is null when
// nothing certain can be said: never a normal result.
type WorklistHeadline struct {
	Headline *HeadlineText `json:"headline"`
	Level    string        `json:"level"`
	// Provisional: a result of the study was made on a part of the exam.
	Provisional bool                   `json:"provisional"`
	ModelName   string                 `json:"modelName"`
	Lines       []WorklistHeadlineLine `json:"lines"`
}

// WorklistHeadlines holds the studies with a result the user may see. A study
// without one, or that the user may not see, is absent from both fields.
type WorklistHeadlines struct {
	Studies map[string]WorklistHeadline `json:"studies"`
	// NotRead are the studies the user may see that could not be read this
	// time (time limit, no free slot, a failed read); empty, never null.
	NotRead []string `json:"notRead"`
}
