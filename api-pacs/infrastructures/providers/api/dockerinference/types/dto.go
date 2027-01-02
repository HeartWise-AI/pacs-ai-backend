package types

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

type Gender string
type OutputMode string

const (
	// gender
	GenderMale    Gender = "MALE"
	GenderFemale  Gender = "FEMALE"
	GenderOther   Gender = "OTHER"
	GenderUnknown Gender = "UNKNOWN"

	// output mode
	OutputModeJSON            OutputMode = "JSON"
	OutputModeOHIFAnnotations OutputMode = "OHIF_ANNOTATIONS"
	OutputModeHTML            OutputMode = "HTML"
	OutputModeWebApp          OutputMode = "WEB_APP"
	OutputModePDF             OutputMode = "PDF"
)

type PredictRequest struct {
	SeriesInstanceImages   map[int]map[int]string      `json:"seriesInstanceImages,omitempty"`
	SeriesInstanceMetadata map[int]map[int]interface{} `json:"seriesInstanceMetadata,omitempty"`
	AdditionalMetadata     map[string]interface{}      `json:"additionalMetadata,omitempty"`
	OutputMode             OutputMode                  `json:"outputMode"`
	// Raw, when set, is the already-encoded JSON request object and is sent to
	// the model as is. A prepared study payload can be gigabytes of base64;
	// decoding it into the fields above and encoding it again costs tens of
	// seconds and several copies, and the gateway never reads its content.
	Raw json.RawMessage `json:"-"`
	// Stream, when set, is the encoded JSON request object read from its
	// source as it is sent to the model, StreamLength bytes exactly. It is
	// never held in memory and it can be sent only once: a caller that sets it
	// accepts that the prediction is not retried.
	Stream       io.Reader `json:"-"`
	StreamLength int64     `json:"-"`
}

type ModelResources struct {
	GPURequired             bool `json:"gpuRequired"`
	ResidentMemoryMiB       int  `json:"residentMemoryMiB"`
	PeakMemoryMiB           int  `json:"peakMemoryMiB"`
	MaxConcurrentInferences int  `json:"maxConcurrentInferences"`
	IdleTimeoutSeconds      int  `json:"idleTimeoutSeconds"`
}

type ModelProvenance struct {
	SourceRepository string  `json:"sourceRepository"`
	SourceRevision   *string `json:"sourceRevision"`
	ModelRepository  string  `json:"modelRepository"`
	ModelRevision    string  `json:"modelRevision"`
	WeightsPath      string  `json:"weightsPath"`
	WeightsSHA256    string  `json:"weightsSha256"`
	// SameOutputsAs is optional and passed on unchanged: cardio-agent decides
	// what it is worth (docs/model-provenance-contract.md).
	SameOutputsAs *SameOutputsAs `json:"sameOutputsAs,omitempty"`
}

// SameOutputsAs names an earlier release whose JSON results this one repeats
// exactly. CheckedFor is the version the release check compared.
type SameOutputsAs struct {
	Version    string `json:"version"`
	CheckedFor string `json:"checkedFor"`
}

var (
	gitRevisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repositoryPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256Pattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionPattern     = regexp.MustCompile(
		`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`,
	)
)

func (same *SameOutputsAs) UnmarshalJSON(data []byte) error {
	type sameOutputsAsAlias SameOutputsAs

	var decoded sameOutputsAsAlias
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("provenance.sameOutputsAs: %w", err)
	}
	*same = SameOutputsAs(decoded)
	return same.Validate()
}

func (same SameOutputsAs) Validate() error {
	if !versionPattern.MatchString(same.Version) || !versionPattern.MatchString(same.CheckedFor) {
		return fmt.Errorf("provenance.sameOutputsAs must contain version and checkedFor as semantic versions")
	}
	return nil
}

func (provenance *ModelProvenance) UnmarshalJSON(data []byte) error {
	type modelProvenanceAlias ModelProvenance

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}

	requiredFields := []string{
		"sourceRepository",
		"sourceRevision",
		"modelRepository",
		"modelRevision",
		"weightsPath",
		"weightsSha256",
	}
	allowedFields := map[string]struct{}{"sameOutputsAs": {}}
	// A pointer field is left nil by an explicit null without reaching its own
	// UnmarshalJSON.
	if raw, present := fields["sameOutputsAs"]; present && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fmt.Errorf("provenance.sameOutputsAs must be omitted or contain a complete object")
	}
	for _, field := range requiredFields {
		allowedFields[field] = struct{}{}
		rawValue, present := fields[field]
		if !present {
			return fmt.Errorf("provenance.%s is required", field)
		}
		if field != "sourceRevision" && bytes.Equal(bytes.TrimSpace(rawValue), []byte("null")) {
			return fmt.Errorf("provenance.%s cannot be null", field)
		}
	}
	for field := range fields {
		if _, allowed := allowedFields[field]; !allowed {
			return fmt.Errorf("provenance.%s is not supported", field)
		}
	}

	var decoded modelProvenanceAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*provenance = ModelProvenance(decoded)
	return provenance.Validate()
}

func (provenance ModelProvenance) Validate() error {
	if !repositoryPattern.MatchString(provenance.SourceRepository) {
		return fmt.Errorf("provenance.sourceRepository must use the owner/repository format")
	}
	if provenance.SourceRevision != nil && !gitRevisionPattern.MatchString(*provenance.SourceRevision) {
		return fmt.Errorf("provenance.sourceRevision must be a 40-character lowercase Git SHA")
	}
	if !repositoryPattern.MatchString(provenance.ModelRepository) {
		return fmt.Errorf("provenance.modelRepository must use the owner/repository format")
	}
	if !gitRevisionPattern.MatchString(provenance.ModelRevision) {
		return fmt.Errorf("provenance.modelRevision must be a 40-character lowercase Git SHA")
	}
	if !validWeightsPath(provenance.WeightsPath) {
		return fmt.Errorf("provenance.weightsPath must be a normalized repository-relative POSIX path")
	}
	if !sha256Pattern.MatchString(provenance.WeightsSHA256) {
		return fmt.Errorf("provenance.weightsSha256 must be a 64-character lowercase SHA-256")
	}
	if provenance.SameOutputsAs != nil {
		return provenance.SameOutputsAs.Validate()
	}
	return nil
}

func validWeightsPath(value string) bool {
	if value == "" || strings.Contains(value, `\`) || path.IsAbs(value) || path.Clean(value) != value {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (resources *ModelResources) UnmarshalJSON(data []byte) error {
	type modelResourcesAlias ModelResources

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}

	for _, field := range []string{
		"gpuRequired",
		"residentMemoryMiB",
		"peakMemoryMiB",
		"maxConcurrentInferences",
		"idleTimeoutSeconds",
	} {
		rawValue, present := fields[field]
		if !present {
			return fmt.Errorf("resources.%s is required", field)
		}
		if bytes.Equal(bytes.TrimSpace(rawValue), []byte("null")) {
			return fmt.Errorf("resources.%s cannot be null", field)
		}
	}

	var decoded modelResourcesAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*resources = ModelResources(decoded)
	return resources.Validate()
}

func (resources ModelResources) Validate() error {
	if resources.MaxConcurrentInferences != 1 {
		return fmt.Errorf("resources.maxConcurrentInferences must equal 1 in V1")
	}
	if resources.IdleTimeoutSeconds <= 0 {
		return fmt.Errorf("resources.idleTimeoutSeconds must be greater than 0")
	}

	if resources.GPURequired {
		if resources.ResidentMemoryMiB <= 0 {
			return fmt.Errorf("resources.residentMemoryMiB must be greater than 0 when GPU is required")
		}
		if resources.PeakMemoryMiB <= 0 {
			return fmt.Errorf("resources.peakMemoryMiB must be greater than 0 when GPU is required")
		}
		if resources.PeakMemoryMiB < resources.ResidentMemoryMiB {
			return fmt.Errorf("resources.peakMemoryMiB must be at least resources.residentMemoryMiB")
		}
		return nil
	}

	if resources.ResidentMemoryMiB != 0 || resources.PeakMemoryMiB != 0 {
		return fmt.Errorf("GPU memory fields must equal 0 when resources.gpuRequired is false")
	}
	return nil
}

type ModelInfo struct {
	ModelID                       string           `json:"modelId"`
	ModelName                     string           `json:"modelName"`
	Version                       string           `json:"version"`
	DicomTargetLevel              string           `json:"dicomTargetLevel"`
	DicomUploadMin                int              `json:"dicomUploadMin"`
	DicomUploadMax                int              `json:"dicomUploadMax"`
	SupportedDicomModalities      []string         `json:"supportedDicomModalities"`
	SupportedDicomTags            []string         `json:"supportedDicomTags"`
	SupportedAdditionalMetadata   []interface{}    `json:"supportedAdditionalMetadata"`
	SupportedOutputModes          []string         `json:"supportedOutputModes"`
	ApproveFeedbackQuestionnaires []interface{}    `json:"approveFeedbackQuestionnaires"`
	RejectFeedbackQuestionnaires  []interface{}    `json:"rejectFeedbackQuestionnaires"`
	OnboardingModelQuestionnaires []interface{}    `json:"onboardingModelQuestionnaires"`
	Resources                     ModelResources   `json:"resources"`
	Provenance                    *ModelProvenance `json:"provenance,omitempty"`
	// Capabilities advertises optional model endpoints. Absent means none.
	Capabilities *ModelCapabilities `json:"capabilities,omitempty"`
	// UpstreamInputs names the stored results of other models this model reads
	// (docs/upstream-model-inputs.md). Absent means none.
	UpstreamInputs *UpstreamInputs `json:"upstreamInputs,omitempty"`
}

// UpstreamInputs lists, per role, the models whose stored results of the same
// study this model may read, and the form fields their values fill.
type UpstreamInputs struct {
	Modality string         `json:"modality"`
	Roles    []UpstreamRole `json:"roles"`
}

// UpstreamRole is one input: accepted model-info modelIds (the whitelist).
type UpstreamRole struct {
	Role     string   `json:"role"`
	ModelIDs []string `json:"modelIds"`
	Label    string   `json:"label"`
	Fields   []string `json:"fields"`
}

// Role returns the declared role, or nil.
func (inputs *UpstreamInputs) Role(role string) *UpstreamRole {
	if inputs == nil {
		return nil
	}
	for index := range inputs.Roles {
		if inputs.Roles[index].Role == role {
			return &inputs.Roles[index]
		}
	}
	return nil
}

// Accepts reports whether modelID is on the role's whitelist.
func (role UpstreamRole) Accepts(modelID string) bool {
	for _, accepted := range role.ModelIDs {
		if accepted != "" && accepted == modelID {
			return true
		}
	}
	return false
}

// UpstreamResult is one resolved input handed to the model container.
type UpstreamResult struct {
	ModelID      string          `json:"modelId,omitempty"`
	ModelVersion string          `json:"modelVersion,omitempty"`
	JobID        string          `json:"jobId"`
	CompletedAt  string          `json:"completedAt,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	// Error is set instead of the result for a run the user picked that
	// api-pacs could not use: not_found, not_completed, not_allowed or
	// unavailable. The model reports it and leaves the role's fields missing.
	Error string `json:"error,omitempty"`
}

// DeriveInputsRequest is the body of POST /api/inference/derive-inputs.
type DeriveInputsRequest struct {
	UpstreamResults map[string]UpstreamResult `json:"upstreamResults"`
}

// DeriveInputsResponse is the container answer; Data is passed through.
type DeriveInputsResponse struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// ModelCapabilities lists optional endpoints a model container implements.
type ModelCapabilities struct {
	// RenderReport means POST /inference/render-report re-renders the HTML
	// report from a stored JSON-mode result without a model forward pass.
	RenderReport bool `json:"renderReport"`
}

// SupportsReportRendering reports whether the container advertises render-report.
func (modelInfo ModelInfo) SupportsReportRendering() bool {
	return modelInfo.Capabilities != nil && modelInfo.Capabilities.RenderReport
}

// RenderReportRequest carries the stored JSON-mode result data object.
type RenderReportRequest struct {
	Result json.RawMessage `json:"result"`
	// Language is the language asked for ("fr", "en-CA"). It goes in the query
	// string, not in the body: models refuse a body with any other key than
	// "result", and a model without a language option ignores the query.
	Language string `json:"-"`
}

// RenderReportResponse is the model container render-report envelope.
type RenderReportResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    struct {
		HTMLBase64   string `json:"htmlBase64"`
		ModelVersion string `json:"modelVersion"`
	} `json:"data"`
}

func (modelInfo *ModelInfo) UnmarshalJSON(data []byte) error {
	type modelInfoAlias ModelInfo

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, present := fields["resources"]; !present {
		return fmt.Errorf("resources is required")
	}
	if rawProvenance, present := fields["provenance"]; present && bytes.Equal(bytes.TrimSpace(rawProvenance), []byte("null")) {
		return fmt.Errorf("provenance must be omitted or contain a complete object")
	}

	var decoded modelInfoAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*modelInfo = ModelInfo(decoded)
	return nil
}

type GetModelInfoResponse struct {
	Success bool      `json:"success"`
	Message string    `json:"message"`
	Data    ModelInfo `json:"data"`
}

type GetModelFactsResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    struct {
		En map[string]interface{} `json:"en"`
	} `json:"data"`
	// InputRequirements is data.input_requirements, which a model's facts
	// carry beside the languages, as written (nil: none). It is for api-pacs
	// alone: the model-facts answers of api-pacs do not repeat it.
	InputRequirements interface{} `json:"-"`
}

// UnmarshalJSON also reads input_requirements. One that is not what it should
// be is kept as it is, for its reader to refuse: the texts are still read.
func (response *GetModelFactsResponse) UnmarshalJSON(data []byte) error {
	type plain GetModelFactsResponse
	if err := json.Unmarshal(data, (*plain)(response)); err != nil {
		return err
	}
	var beside struct {
		Data struct {
			InputRequirements interface{} `json:"input_requirements"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &beside); err != nil {
		return err
	}
	response.InputRequirements = beside.Data.InputRequirements
	return nil
}

type PredictResponse struct {
	Success bool                   `json:"success"`
	Message string                 `json:"message"`
	Data    map[string]interface{} `json:"data"`
	// MedLogRunID is the run_id api-pacs logged the execution under in the
	// AI usage log; never read from or sent to a model.
	MedLogRunID string `json:"-"`
}
