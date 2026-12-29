package entity

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// An AI field is a line of a report assembled from facts of the exam. A fact is a line
// a report element renders, whole. The chat model reads the author's request and the
// facts as numbered phrases, and answers which facts to use, in which order, with
// which linking words between them; the chat backend writes the sentence by putting
// the phrases in verbatim (cardio-agent backend/src/template_fields). The model
// writes no clinical word, and the request is data: it changes which facts are used,
// nothing else. The field is filled on demand by
// POST /v1/report-templates/{id}/ai-fields/{fieldId}/generate, never by Render.

// Limits of AI fields.
const (
	MaxAIFields       = 5
	MaxAIPromptLength = 500 // the limit of the chat route
	MaxAIInputs       = 40
	// MaxAIPhraseLength is the longest fact the chat route accepts.
	MaxAIPhraseLength = 600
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
	// Also what is not seen: a line separator, a zero-width or direction mark would
	// split a record number in two for the patterns below.
	for _, r := range field.Prompt + field.Label.FR + field.Label.EN {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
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
// or every element the visible sections write, in order. A hidden section is not part
// of the report: its field does not exist, and its elements are not read by a field
// that names no input.
func (content Content) AIField(id string) (AIField, []string, bool) {
	written, seen := []string{}, map[string]bool{}
	var found *AIField
	for _, section := range content.Sections {
		if section.Hidden {
			continue
		}
		for _, item := range section.Content {
			if item.Type == ItemElement && item.Element != "" && !seen[item.Element] {
				seen[item.Element] = true
				written = append(written, item.Element)
			}
			if item.Type == ItemAI && item.AI != nil && item.AI.ID == id && found == nil {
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

// AIFact is one fact an AI field may use: the line a report element renders for this
// exam, with what travels with that line in a report.
type AIFact struct {
	Element string
	// Phrase is the line as the report prints it: its label, then its words. The
	// lines of an element that renders several are joined by " ; ".
	Phrase    Text
	Source    Source
	Cautions  []Text
	Predicted bool
}

// AIFacts renders each element the way a section does when it stands alone on its
// line, and lists the elements this exam has no result for. No word is written here:
// the renderer of the report is the only writer.
func AIFacts(ids []string, facts []Fact) (written []AIFact, missing []Omitted) {
	known := map[string]Fact{}
	for _, fact := range facts {
		known[fact.ID] = fact
	}
	written, missing = []AIFact{}, []Omitted{}
	for _, id := range ids {
		fact, answered := known[id]
		if !answered || !fact.assessed() {
			label, reason := missingValue(id, fact)
			if fact.Label == nil {
				// Never "removed element" for a result that only lacks a label.
				label = Text{FR: id, EN: id}
			}
			missing = append(missing, Omitted{Element: id, Label: label, Reason: reason})
			continue
		}
		one := Content{Sections: []Section{{ID: "fact", IfNoResult: NoResultOmit, Content: []Item{{Type: ItemElement, Element: id}}}}}
		report := one.Render([]Fact{fact}, nil)
		if len(report.Sections) != 1 || len(report.Sections[0].Sentences) != 1 {
			missing = append(missing, Omitted{Element: id, Label: Text{FR: id, EN: id}, Reason: noResultReason})
			continue
		}
		sentence := report.Sections[0].Sentences[0]
		phrase := Text{FR: onOneLine(sentence.Text.FR), EN: onOneLine(sentence.Text.EN)}
		if sentence.Label != nil {
			phrase = Text{FR: sentence.Label.FR + " : " + phrase.FR, EN: sentence.Label.EN + ": " + phrase.EN}
		}
		written = append(written, AIFact{Element: id, Phrase: phrase, Source: factSource(id, fact),
			Cautions: sentence.Cautions, Predicted: sentence.Predicted})
	}
	return written, missing
}

func onOneLine(text string) string {
	lines := []string{}
	for _, line := range strings.Split(text, "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, strings.TrimRight(line, " ;"))
		}
	}
	return strings.Join(lines, " ; ")
}
