package entity

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// An AI field is a line of a report that the chat model writes from results of the
// exam, by the request its author stored in the template. The request is data: it is
// sent to the model as one value beside the results, under rules that do not change
// with it, and what the model writes is checked in code against the results
// (cardio-agent backend/src/template_fields). The field is filled on demand by
// POST /v1/report-templates/{id}/ai-fields/{fieldId}/generate, never by Render.

// Limits of AI fields.
const (
	MaxAIFields       = 5
	MaxAIPromptLength = 500 // the limit of the chat route
	MaxAIInputs       = 40
)

// Sentence state and source of an AI field in a rendered report: a place to fill.
const (
	SentenceAIField = "ai_field"
	SourceAI        = "ai"
)

// AIFieldsEnabled reports whether REPORT_TEMPLATE_AI_FIELDS_ENABLED turns AI fields
// on. Off by default: a template with one is refused, a stored one is not rendered
// and the generate route does not exist.
func AIFieldsEnabled() bool {
	on, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("REPORT_TEMPLATE_AI_FIELDS_ENABLED")))
	return err == nil && on
}

// AIField is what the author of a template stores for one AI field.
type AIField struct {
	ID    string `json:"id"`
	Label Text   `json:"label"`
	// Prompt says what the field must state, in the author's words.
	Prompt string `json:"prompt"`
	// Inputs are the report elements the model reads. Empty: every element the
	// template writes. Nothing else of the exam reaches the model.
	Inputs []string `json:"inputs,omitempty"`
}

func (field *AIField) check(name string) error {
	if !localIDPattern.MatchString(field.ID) {
		return invalid(name+".id", ReasonFormat)
	}
	if err := checkText(name+".label", field.Label, MaxLabelLength, true); err != nil {
		return err
	}
	field.Prompt = strings.TrimSpace(field.Prompt)
	if field.Prompt == "" {
		return invalid(name+".prompt", ReasonRequired)
	}
	if !utf8.ValidString(field.Prompt) {
		return invalid(name+".prompt", ReasonFormat)
	}
	if utf8.RuneCountInString(field.Prompt) > MaxAIPromptLength {
		return invalid(name+".prompt", ReasonTooLong)
	}
	for _, r := range field.Prompt {
		if unicode.IsControl(r) {
			return invalid(name+".prompt", ReasonFormat)
		}
	}
	for _, pattern := range identifierPatterns {
		if pattern.MatchString(field.Prompt) {
			return invalid(name+".prompt", ReasonIdentifier)
		}
	}
	if err := checkCount(name+".inputs", len(field.Inputs), MaxAIInputs); err != nil {
		return err
	}
	seen := map[string]bool{}
	for index, input := range field.Inputs {
		if !elementIDPattern.MatchString(input) {
			return invalid(fmt.Sprintf("%s.inputs[%d]", name, index), ReasonFormat)
		}
		if seen[input] {
			return invalid(fmt.Sprintf("%s.inputs[%d]", name, index), ReasonDuplicate)
		}
		seen[input] = true
	}
	return nil
}

// AIField returns the AI field with this id, and the elements it reads: its inputs,
// or every element the sections write, in order.
func (content Content) AIField(id string) (AIField, []string, bool) {
	written, seen := []string{}, map[string]bool{}
	var found *AIField
	for _, section := range content.Sections {
		for _, item := range section.Content {
			if item.Element != "" && !seen[item.Element] {
				seen[item.Element] = true
				written = append(written, item.Element)
			}
			if item.AI != nil && item.AI.ID == id && found == nil {
				field := *item.AI
				found = &field
			}
		}
	}
	if found == nil {
		return AIField{}, nil, false
	}
	if len(found.Inputs) > 0 {
		return *found, append([]string{}, found.Inputs...), true
	}
	return *found, written, true
}
