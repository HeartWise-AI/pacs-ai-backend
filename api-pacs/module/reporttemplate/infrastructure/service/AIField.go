package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/jmoiron/sqlx"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/reporttemplate/domain/entity"
)

// States of an AI field after a request to write it.
const (
	AIFieldWritten = "written"
	// AIFieldRefused: the model wrote something the results do not hold, or could not
	// answer from them. The field stays empty.
	AIFieldRefused = "refused"
	// AIFieldMissingInputs: no result of the exam for any element the field reads.
	AIFieldMissingInputs = "missing_inputs"
	// AIFieldUnavailable: the chat model gave no answer, or the use could not be logged.
	AIFieldUnavailable = "unavailable"
)

// FieldResult is one result of the exam as the chat model reads it: the label and the
// words of a report element in one language, and its value when it is a number. No
// identifier of the exam, of a run or of a person is in it.
type FieldResult struct {
	Label string   `json:"label"`
	Text  string   `json:"text"`
	Value *float64 `json:"value,omitempty"`
	Unit  string   `json:"unit,omitempty"`
}

// FieldGap is a result the exam does not have, and why.
type FieldGap struct {
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// FieldRequest is everything the chat model receives for one AI field.
type FieldRequest struct {
	Language    string        `json:"language"`
	Request     string        `json:"request"`
	Results     []FieldResult `json:"results"`
	NotAssessed []FieldGap    `json:"not_assessed"`
}

// FieldAnswer is what the chat backend answers: a text that passed its check, or why
// the text is refused.
type FieldAnswer struct {
	Status        string `json:"status"` // written, refused
	Text          string `json:"text"`
	Reason        string `json:"reason"`
	PromptVersion string `json:"promptVersion"`
}

// FieldWriter asks the chat model to write one field.
type FieldWriter interface {
	Write(ctx context.Context, request FieldRequest) (FieldAnswer, error)
}

// ChatFieldWriter calls the chat backend (cardio-agent medical-agent, TEMPLATE_AI_FIELDS
// there) with the client of the chat: the shared service token, no user token.
type ChatFieldWriter struct {
	BaseURL string
	Client  *http.Client
}

const fieldAnswerMaxBytes = 64 << 10

// Write posts the request. Any failure is one error: the caller shows the field as unavailable.
func (writer *ChatFieldWriter) Write(ctx context.Context, request FieldRequest) (FieldAnswer, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(writer.BaseURL), "/")
	if baseURL == "" || writer.Client == nil {
		return FieldAnswer{}, errors.New("no chat backend")
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return FieldAnswer{}, err
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/template-ai-fields/generate", bytes.NewReader(encoded))
	if err != nil {
		return FieldAnswer{}, errors.New("invalid request")
	}
	call.Header.Set("Content-Type", "application/json")
	response, err := writer.Client.Do(call)
	if err != nil {
		return FieldAnswer{}, errors.New("chat backend unreachable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return FieldAnswer{}, fmt.Errorf("status %d", response.StatusCode)
	}
	var answer FieldAnswer
	raw, err := io.ReadAll(io.LimitReader(response.Body, fieldAnswerMaxBytes+1))
	if err != nil || len(raw) > fieldAnswerMaxBytes || json.Unmarshal(raw, &answer) != nil {
		return FieldAnswer{}, errors.New("unreadable answer")
	}
	if answer.Status != AIFieldWritten && answer.Status != AIFieldRefused {
		return FieldAnswer{}, errors.New("unknown status")
	}
	return answer, nil
}

// AIFieldResult is the answer of the generate route. Text is empty unless State is written.
type AIFieldResult struct {
	Field    string `json:"field"`
	Language string `json:"language"`
	State    string `json:"state"`
	Text     string `json:"text"`
	// Reason says, in a few words, why the field is empty.
	Reason *entity.Text `json:"reason,omitempty"`
	// Missing are the results the field reads that this exam does not have.
	Missing []entity.Omitted `json:"missing"`
	// Sources are the runs and rules whose results the text was written from.
	Sources []entity.Source `json:"sources"`
}

var aiFieldReasons = map[string]entity.Text{
	"number_not_in_results":   {FR: "Texte refusé : il contenait une valeur absente des résultats.", EN: "Text refused: it held a value that is not in the results."},
	"severity_not_in_results": {FR: "Texte refusé : il contenait un degré de sévérité absent des résultats.", EN: "Text refused: it held a severity that is not in the results."},
	"no_answer":               {FR: "Les résultats de cet examen ne contiennent pas ce que ce champ demande.", EN: "The results of this exam do not hold what this field asks for."},
	"":                        {FR: "Texte refusé : formulation non conforme.", EN: "Text refused: wording not allowed."},
	AIFieldMissingInputs:      {FR: "Aucun résultat de cet examen pour ce champ.", EN: "No result of this exam for this field."},
	AIFieldUnavailable:        {FR: "Rédaction par IA indisponible. Réessayez, ou écrivez le champ.", EN: "AI writing is unavailable. Try again, or write the field."},
}

func aiFieldReason(code string) *entity.Text {
	reason, known := aiFieldReasons[code]
	if !known {
		reason = aiFieldReasons[""]
	}
	return &reason
}

// aiFact is a resolved element with what an AI field reads of it.
type aiFact struct {
	entity.Fact
	Value json.RawMessage `json:"value"`
	Unit  *string         `json:"unit"`
}

func inOneLanguage(text entity.Text, language string) string {
	text = text.Filled()
	if language == "en" {
		return text.EN
	}
	return text.FR
}

// GenerateAIField asks the chat model for the text of one AI field of a template, for
// one exam the user may read. The model receives the request stored in the template and
// the results of that exam for the elements the field reads, from the models the user
// may see, in one language; nothing else. The text comes back only if the chat backend's
// check accepted it. Every use is logged in MedLog without any text; a use that cannot
// be logged returns no text.
func (service *ReportTemplateService) GenerateAIField(ctx context.Context, actor Actor, id, fieldID, studyInstanceUID, language string) (AIFieldResult, error) {
	if !entity.AIFieldsEnabled() {
		return AIFieldResult{}, errors.New(apiError.MissingRecord)
	}
	if language != "fr" && language != "en" {
		return AIFieldResult{}, errors.New(apiError.InvalidPayload)
	}
	template, err := service.Get(ctx, actor, id)
	if err != nil {
		return AIFieldResult{}, err
	}
	field, ids, found := template.Content.AIField(fieldID)
	if !found {
		return AIFieldResult{}, errors.New(apiError.MissingRecord)
	}
	result := AIFieldResult{Field: field.ID, Language: language, Missing: []entity.Omitted{}, Sources: []entity.Source{}}
	studyInstanceUID = strings.TrimSpace(studyInstanceUID)
	request := FieldRequest{Language: language, Request: field.Prompt, Results: []FieldResult{}, NotAssessed: []FieldGap{}}
	if len(ids) == 0 {
		// Still only for an exam the user may read.
		if len(studyInstanceUID) > 64 || !dicomUIDPattern.MatchString(studyInstanceUID) {
			return AIFieldResult{}, errors.New(apiError.InvalidPayload)
		}
		if service.Results == nil {
			return AIFieldResult{}, errors.New(apiError.AccessUnavailable)
		}
		if err := service.Results.RequireStudyVisible(ctx, actor.TenantID, studyInstanceUID); err != nil {
			return AIFieldResult{}, err
		}
	} else {
		raw, err := service.Resolve(ctx, actor, studyInstanceUID, ids)
		if err != nil {
			return AIFieldResult{}, err
		}
		var resolved struct {
			StudyInstanceUID string   `json:"studyInstanceUID"`
			Elements         []aiFact `json:"elements"`
		}
		if err := json.Unmarshal(raw, &resolved); err != nil || resolved.StudyInstanceUID != studyInstanceUID {
			// Another study's values must never reach the model.
			return AIFieldResult{}, errors.New(apiError.ReportElementsUnavailable)
		}
		answered := map[string]aiFact{}
		for _, fact := range resolved.Elements {
			answered[fact.ID] = fact
		}
		// In the order of the field; an element that was not asked for is never sent.
		for _, element := range ids {
			fact, known := answered[element]
			label, reason := entity.MissingValue(element, fact.Fact)
			if !known || fact.State != entity.ElementAssessed || fact.Sentence == nil {
				result.Missing = append(result.Missing, entity.Omitted{Element: element, Label: label, Reason: reason})
				request.NotAssessed = append(request.NotAssessed, FieldGap{Label: inOneLanguage(label, language), Reason: inOneLanguage(reason, language)})
				continue
			}
			read := FieldResult{Label: inOneLanguage(label, language), Text: inOneLanguage(*fact.Sentence, language)}
			var number float64
			if len(fact.Value) > 0 && string(fact.Value) != "null" && json.Unmarshal(fact.Value, &number) == nil {
				read.Value = &number
				if fact.Unit != nil {
					read.Unit = *fact.Unit
				}
			}
			request.Results = append(request.Results, read)
			result.Sources = append(result.Sources, entity.FactSourceOf(element, fact.Fact))
		}
	}
	rules := ""
	switch {
	case len(request.Results) == 0:
		result.State, result.Reason = AIFieldMissingInputs, aiFieldReason(AIFieldMissingInputs)
	case service.Fields == nil:
		result.State, result.Reason = AIFieldUnavailable, aiFieldReason(AIFieldUnavailable)
	default:
		answer, err := service.Fields.Write(ctx, request)
		rules = answer.PromptVersion
		switch {
		case err != nil:
			log.Printf("[report templates] AI field: chat backend: %v", err)
			result.State, result.Reason = AIFieldUnavailable, aiFieldReason(AIFieldUnavailable)
		case answer.Status == AIFieldWritten && strings.TrimSpace(answer.Text) != "":
			result.State, result.Text = AIFieldWritten, strings.TrimSpace(answer.Text)
		default:
			result.State, result.Reason = AIFieldRefused, aiFieldReason(answer.Reason)
		}
	}
	if result.State != AIFieldWritten {
		result.Sources = []entity.Source{}
	}
	if err := service.logAIField(ctx, actor, template, result, len(request.Results), rules); err != nil {
		// Not logged: not shown.
		result.State, result.Text, result.Reason = AIFieldUnavailable, "", aiFieldReason(AIFieldUnavailable)
		result.Sources = []entity.Source{}
	}
	return result, nil
}

func (service *ReportTemplateService) logAIField(ctx context.Context, actor Actor, template entity.Template, result AIFieldResult, inputs int, rules string) error {
	if service.Audit == nil {
		return errors.New(apiError.ReportTemplateAuditUnavailable)
	}
	err := service.Repository.LogUse(ctx, template.ID, template.Version,
		func(ctx context.Context, exec sqlx.ExecerContext, id string, version int) error {
			return service.Audit.LogReportTemplateIn(ctx, exec, actor.TenantID, medlog.ReportTemplateEvent{
				UserID: actor.UserID, TemplateID: id, Action: medlog.TemplateAIField, Version: version,
				AIFieldOutcome: result.State, AIFieldInputs: inputs, AIFieldLanguage: result.Language, AIFieldRules: rules,
			}, service.now())
		})
	if err != nil {
		log.Printf("[report templates] AI field of %s not shown: cannot log it in MedLog: %v", template.ID, err)
	}
	return err
}
