package entity

import (
	"crypto/rand"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// ExamCoverage says what of its exam a run was sent. It is written on the
// execution before the run is sent, by api-pacs, which alone knows whether
// the exam was wholly stored then (migration 000035), and is never changed
// afterwards. A result is final only if its execution says "whole".
//
// The viewer reads it as is; in the database and to study-service the keys
// are in snake_case (ExamCoverageWire).
type ExamCoverage struct {
	// Kind: ExamCoverageWhole or ExamCoveragePartial.
	Kind string `json:"kind"`
	// SeriesRead: the series the run was sent. Nil when they were not
	// counted (a run on the whole exam).
	SeriesRead *int `json:"seriesRead,omitempty"`
	// SeriesAnnounced: the series of the model's modality the PACS
	// announced then. Nil when no PACS announced a number.
	SeriesAnnounced *int `json:"seriesAnnounced,omitempty"`
	// Reason: why the run was of this kind (the constants below).
	Reason string `json:"reason"`
}

const (
	ExamCoverageWhole   = "whole"
	ExamCoveragePartial = "partial"

	// Whole: the exam was complete; the user picked the series; an upload.
	ExamCoverageReasonCompleteExam = "complete_exam"
	ExamCoverageReasonPickedSeries = "picked_series"
	ExamCoverageReasonUpload       = "upload"
	// Partial: the model's minimum was met; nothing arrived for the time
	// the model's facts give; the retrieval was being closed as failed; a
	// user asked from the viewer.
	ExamCoverageReasonEarly   = "early"
	ExamCoverageReasonTimeout = "timeout"
	ExamCoverageReasonClosing = "closing"
	ExamCoverageReasonViewer  = "viewer"
	// Partial, not known yet: what an execution is born with while runs on
	// a partial exam are enabled. It is replaced once, when the execution
	// is sent; one that kept it is provisional.
	ExamCoverageReasonUnknown = "unknown"
)

// ExamCoverageWire is ExamCoverage as study-service and the database hold it.
type ExamCoverageWire struct {
	Kind            string `json:"kind"`
	SeriesRead      *int   `json:"series_read"`
	SeriesAnnounced *int   `json:"series_announced"`
	Reason          string `json:"reason"`
}

// Wire is the coverage with the keys study-service and the database use.
func (coverage ExamCoverage) Wire() ExamCoverageWire {
	return ExamCoverageWire{Kind: coverage.Kind, SeriesRead: coverage.SeriesRead, SeriesAnnounced: coverage.SeriesAnnounced, Reason: coverage.Reason}
}

// Coverage is the wire form read back.
func (wire ExamCoverageWire) Coverage() ExamCoverage {
	return ExamCoverage{Kind: wire.Kind, SeriesRead: wire.SeriesRead, SeriesAnnounced: wire.SeriesAnnounced, Reason: wire.Reason}
}

// UnmarshalJSON reads the coverage as study-service writes it: on a job in
// snake_case, in its camelCase lists in camelCase.
func (wire *ExamCoverageWire) UnmarshalJSON(data []byte) error {
	var read struct {
		Kind             string `json:"kind"`
		Reason           string `json:"reason"`
		SeriesRead       *int   `json:"series_read"`
		SeriesAnnounced  *int   `json:"series_announced"`
		SeriesReadCamel  *int   `json:"seriesRead"`
		AnnouncedInCamel *int   `json:"seriesAnnounced"`
	}
	if err := json.Unmarshal(data, &read); err != nil {
		return err
	}
	*wire = ExamCoverageWire{Kind: read.Kind, Reason: read.Reason, SeriesRead: read.SeriesRead, SeriesAnnounced: read.SeriesAnnounced}
	if wire.SeriesRead == nil {
		wire.SeriesRead = read.SeriesReadCamel
	}
	if wire.SeriesAnnounced == nil {
		wire.SeriesAnnounced = read.AnnouncedInCamel
	}
	return nil
}

// ShownExamCoverage is the coverage a result is shown with, from what its
// execution here says and what study-service says of its job: the stricter
// of the two (StrictestExamCoverage). The execution is the record; a job
// that says it was run on a part of the exam is provisional even when no
// execution, or one without coverage, stands for it. Nil: neither says
// anything, and the result is final as it always was.
func ShownExamCoverage(execution *ExamCoverage, job *ExamCoverageWire) *ExamCoverage {
	if job == nil {
		return execution
	}
	said := job.Coverage()
	if said.Kind != ExamCoverageWhole && said.Kind != ExamCoveragePartial {
		said = *UnknownExamCoverage() // said, and not readable: not taken for the whole exam
	}
	return StrictestExamCoverage(execution, &said)
}

// StrictestExamCoverage is, of two statements about one result, the one
// that stands: a provisional one before one on the whole exam, and one that
// says what was read before the unknown one; the first when they are alike;
// nil when neither says anything.
func StrictestExamCoverage(a, b *ExamCoverage) *ExamCoverage {
	rank := func(coverage *ExamCoverage) int {
		switch {
		case coverage == nil:
			return 0
		case !coverage.IsProvisional():
			return 1
		case coverage.IsUnknown():
			return 2
		}
		return 3
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// RecordedExamCoverage is the coverage the record of an execution stands
// for: the stored one, and for an execution of a run on a part of an exam
// (by the run's ID) never less than provisional, whatever is stored.
func RecordedExamCoverage(processingRunID string, stored *ExamCoverage) *ExamCoverage {
	if IsPartialExamRunID(processingRunID) && !stored.IsProvisional() {
		return UnknownExamCoverage()
	}
	return stored
}

// UnknownExamCoverage is what an execution is born with (see the reason).
func UnknownExamCoverage() *ExamCoverage {
	return &ExamCoverage{Kind: ExamCoveragePartial, Reason: ExamCoverageReasonUnknown}
}

// IsUnknown reports whether the coverage is the one an execution is born
// with: the only one that may be replaced.
func (coverage *ExamCoverage) IsUnknown() bool {
	return coverage != nil && coverage.Reason == ExamCoverageReasonUnknown
}

// IsProvisional is the one rule of finality: a stored coverage that does not
// say exactly "whole" is provisional. No coverage: the execution was made
// with the feature off, and is final as it always was.
func (coverage *ExamCoverage) IsProvisional() bool {
	return coverage != nil && coverage.Kind != ExamCoverageWhole
}

// Value stores the coverage as JSON.
func (coverage ExamCoverage) Value() (driver.Value, error) {
	encoded, err := json.Marshal(coverage.Wire())
	if err != nil {
		return nil, err
	}
	return string(encoded), nil
}

// Scan reads the stored JSON. One that cannot be read is not taken for a
// whole exam: it reads as the unknown, provisional, coverage.
func (coverage *ExamCoverage) Scan(source interface{}) error {
	var raw []byte
	switch value := source.(type) {
	case []byte:
		raw = value
	case string:
		raw = []byte(value)
	default:
		return errors.New("exam coverage is not stored as JSON")
	}
	var wire ExamCoverageWire
	if err := json.Unmarshal(raw, &wire); err != nil || (wire.Kind != ExamCoverageWhole && wire.Kind != ExamCoveragePartial) {
		*coverage = *UnknownExamCoverage()
		return nil
	}
	*coverage = wire.Coverage()
	return nil
}

// partialExamRunIDPrefix marks the run of one model on an exam that is not
// wholly stored yet. Migration 000035 leaves such runs out of the
// one-open-run-per-study index by this prefix, as it does the retries of
// skipped studies: the exam's study-wide run never shares a run with one,
// and never waits for one.
const partialExamRunIDPrefix = "partial-exam-"

// NewPartialExamRunID is the ID of a new run on a partial exam.
func NewPartialExamRunID() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return partialExamRunIDPrefix + hex.EncodeToString(random), nil
}

// IsPartialExamRunID reports whether the ID is that of a run on a partial exam.
func IsPartialExamRunID(runID string) bool {
	return strings.HasPrefix(strings.TrimSpace(runID), partialExamRunIDPrefix)
}

// IsPartialExam reports whether the run is that of one model on an exam
// that was not wholly stored.
func (entity *InferenceIngestionProcessingRun) IsPartialExam() bool {
	return IsPartialExamRunID(entity.ID)
}
