// Package entity holds report templates: their content, its validation, the
// built-in ones, and the rendering of a report from a template, the report
// elements of one study and the user's answers. Rendering is plain code: no
// language model takes part in it.
package entity

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Content item types.
const (
	ItemText     = "text"
	ItemElement  = "element"
	ItemQuestion = "question"
	// ItemBreak starts a new line of the report.
	ItemBreak = "break"
	// ItemAI is a field written by the chat model from results of the exam, on its own
	// line (AIField.go). Refused unless REPORT_TEMPLATE_AI_FIELDS_ENABLED is on.
	ItemAI = "ai"
)

// What a section does with a value that no model or measurement gave.
const (
	NoResultNotAssessed = "not_assessed" // write "non évalué" (default)
	NoResultOmit        = "omit"         // leave the line out, and say so beside the report
	NoResultAsk         = "ask"          // ask the user
)

// Condition states on an element.
const (
	ElementAssessed    = "assessed"
	ElementNotAssessed = "not_assessed"
)

// Origins of a template for the user who reads it.
const (
	OriginMine      = "mine"
	OriginWorkspace = "workspace"
	OriginBuiltIn   = "builtin"
)

// Limits of a template.
const (
	MaxSections    = 30
	MaxItems       = 80
	MaxQuestions   = 30
	MaxOptions     = 12
	MaxNameLength  = 120
	MaxTitleLength = 80
	MaxTextLength  = 600
	MaxLabelLength = 200
	MaxElements    = 200 // the limit of the study-service resolve route
	// MaxTemplatesPerUser bounds what one user keeps in one workspace.
	MaxTemplatesPerUser = 200
	MaxStoredVersions   = 20
)

// Enabled reports whether REPORT_TEMPLATES_ENABLED turns the feature on. Off by
// default: the routes do not exist and the permissions are not listed.
func Enabled() bool {
	on, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("REPORT_TEMPLATES_ENABLED")))
	return err == nil && on
}

// Text is a text in French and English. One language may be missing; the other
// is then shown, never a blank.
type Text struct {
	FR string `json:"fr"`
	EN string `json:"en"`
}

// Filled returns the text with a missing language replaced by the other.
func (text Text) Filled() Text {
	if text.FR == "" {
		text.FR = text.EN
	}
	if text.EN == "" {
		text.EN = text.FR
	}
	return text
}

func (text Text) empty() bool {
	return strings.TrimSpace(text.FR) == "" && strings.TrimSpace(text.EN) == ""
}

// Item is one piece of a section: text, a report element, a question, or a break.
type Item struct {
	Type     string   `json:"type"`
	Text     *Text    `json:"text,omitempty"`
	Element  string   `json:"element,omitempty"`
	Question string   `json:"question,omitempty"`
	AI       *AIField `json:"ai,omitempty"`
}

// Condition is met by an answer (Question, In: option ids, one of them chosen) or by the state of an
// element (Element, Is). Exactly one of the two.
type Condition struct {
	Question string   `json:"question,omitempty"`
	In       []string `json:"in,omitempty"`
	Element  string   `json:"element,omitempty"`
	Is       string   `json:"is,omitempty"`
}

// Section is one block of the report.
type Section struct {
	ID         string     `json:"id"`
	Title      Text       `json:"title"`
	Hidden     bool       `json:"hidden"`
	Content    []Item     `json:"content"`
	ShowIf     *Condition `json:"showIf,omitempty"`
	IfNoResult string     `json:"ifNoResult"`
}

// Option is a quick pick of a question. Its label is what the report says.
type Option struct {
	ID    string `json:"id"`
	Label Text   `json:"label"`
	// Exclusive is for a question with Multiple: this option ("no stent") is chosen alone,
	// without another option or words of the user.
	Exclusive bool `json:"exclusive,omitempty"`
	// Sentence is what the report says for an exclusive option, in place of the words of the
	// question and of the label.
	Sentence *Text `json:"sentence,omitempty"`
}

// Question is asked to the user when the report is written.
type Question struct {
	ID      string   `json:"id"`
	Label   Text     `json:"label"`
	Options []Option `json:"options"`
	// Multiple lets the user choose several options; the report lists them in the order of
	// the template. A viewer that does not know it offers one option, which is a valid answer.
	Multiple bool       `json:"multiple,omitempty"`
	OnlyIf   *Condition `json:"onlyIf,omitempty"`
	// Before are the words written before the answer ("Stent implantation: "). They are of the
	// question, not a text of the section, because some answers go without them.
	Before *Text `json:"before,omitempty"`
	// IfSkipped is what the report says when the user skips the question.
	IfSkipped *Text `json:"ifSkipped,omitempty"`
	// Agreement is the French gender and number of the label (f, m, fp, mp), for "voie
	// d'abord non précisée"; without it a skipped answer reads "(Voie d'abord : non précisé)".
	Agreement string `json:"agreement,omitempty"`
}

// Content is what a template writes.
type Content struct {
	Sections  []Section  `json:"sections"`
	Questions []Question `json:"questions"`
}

// Template is a report template as a user sees it.
type Template struct {
	ID         string    `json:"id"`
	Origin     string    `json:"origin"`
	Name       Text      `json:"name"`
	DotPhrase  string    `json:"dotPhrase"`
	ExamType   string    `json:"examType"`
	Shared     bool      `json:"shared"`
	Version    int       `json:"version"`
	Languages  []string  `json:"languages"`
	Content    *Content  `json:"content,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	CanEdit    bool      `json:"canEdit"`
	CanUnshare bool      `json:"canUnshare"`
}

// InvalidError says which part of a template is refused and why. Reason is a
// fixed code the viewer translates.
type InvalidError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
	// Word is the word that is refused, when there is one (ReasonName).
	Word string `json:"word,omitempty"`
}

func (err *InvalidError) Error() string { return "report template: " + err.Field + ": " + err.Reason }

func invalid(field, reason string) error { return &InvalidError{Field: field, Reason: reason} }

// Reasons of an InvalidError.
const (
	ReasonRequired   = "required"
	ReasonTooLong    = "too_long"
	ReasonTooMany    = "too_many"
	ReasonFormat     = "format"
	ReasonDuplicate  = "duplicate"
	ReasonUnknown    = "unknown_reference"
	ReasonIdentifier = "identifier"
	// ReasonName: a word of the request of an AI field could be the name of a person.
	ReasonName = "name"
)

var (
	dotPhrasePattern = regexp.MustCompile(`^\.[a-z][a-z0-9-]{1,31}$`)
	examTypePattern  = regexp.MustCompile(`^[a-z0-9-]{0,32}$`)
	localIDPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	elementIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,119}$`)
	// identifierPatterns catch what a template must not hold: full dates, health
	// insurance numbers and long record numbers. They miss names.
	identifierPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\b(19|20)\d{2}[-/. ](0?[1-9]|1[0-2])[-/. ](0?[1-9]|[12]\d|3[01])\b`),
		regexp.MustCompile(`\b(0?[1-9]|[12]\d|3[01])[-/.](0?[1-9]|1[0-2])[-/.](19|20)\d{2}\b`),
		regexp.MustCompile(`(?i)\b[a-z]{4}[ -]?\d{4}[ -]?\d{4}\b`),
		regexp.MustCompile(`\d{6,}`),
	}
)

// NormalizeDotPhrase lower-cases a dot phrase and adds its dot when missing.
func NormalizeDotPhrase(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "." {
		return "", invalid("dotPhrase", ReasonRequired)
	}
	if !strings.HasPrefix(value, ".") {
		value = "." + value
	}
	if !dotPhrasePattern.MatchString(value) {
		return "", invalid("dotPhrase", ReasonFormat)
	}
	return value, nil
}

// NormalizeExamType checks the exam type, a short code or nothing.
func NormalizeExamType(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !examTypePattern.MatchString(value) {
		return "", invalid("examType", ReasonFormat)
	}
	return value, nil
}

func checkText(field string, text Text, maximum int, required bool) error {
	if required && text.empty() {
		return invalid(field, ReasonRequired)
	}
	for _, value := range []string{text.FR, text.EN} {
		if !utf8.ValidString(value) {
			return invalid(field, ReasonFormat)
		}
		if utf8.RuneCountInString(value) > maximum {
			return invalid(field, ReasonTooLong)
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return invalid(field, ReasonFormat)
			}
		}
		for _, pattern := range identifierPatterns {
			if pattern.MatchString(value) {
				return invalid(field, ReasonIdentifier)
			}
		}
	}
	return nil
}

// NormalizeName trims and checks the name of a template.
func NormalizeName(name Text) (Text, error) {
	name = Text{FR: strings.TrimSpace(name.FR), EN: strings.TrimSpace(name.EN)}
	return name, checkText("name", name, MaxNameLength, true)
}

func checkCount(field string, count, maximum int) error {
	if count > maximum {
		return invalid(field, ReasonTooMany)
	}
	return nil
}

// Validate checks the structure of a template and fills its defaults. That the
// element ids exist is checked by the service, against the registry.
func (content *Content) Validate() error {
	if err := checkCount("sections", len(content.Sections), MaxSections); err != nil {
		return err
	}
	if err := checkCount("questions", len(content.Questions), MaxQuestions); err != nil {
		return err
	}
	if content.Sections == nil {
		content.Sections = []Section{}
	}
	if content.Questions == nil {
		content.Questions = []Question{}
	}
	options := map[string]map[string]bool{}
	for index := range content.Questions {
		question := &content.Questions[index]
		field := fmt.Sprintf("questions[%d]", index)
		if !localIDPattern.MatchString(question.ID) {
			return invalid(field+".id", ReasonFormat)
		}
		if options[question.ID] != nil {
			return invalid(field+".id", ReasonDuplicate)
		}
		if err := checkText(field+".label", question.Label, MaxLabelLength, true); err != nil {
			return err
		}
		if _, known := notSpecifiedFR[question.Agreement]; !known {
			return invalid(field+".agreement", ReasonFormat)
		}
		for name, words := range map[string]*Text{"before": question.Before, "ifSkipped": question.IfSkipped} {
			if words == nil {
				continue
			}
			if err := checkText(field+"."+name, *words, MaxLabelLength, true); err != nil {
				return err
			}
		}
		if err := checkCount(field+".options", len(question.Options), MaxOptions); err != nil {
			return err
		}
		if question.Options == nil {
			question.Options = []Option{}
		}
		if question.Multiple && len(question.Options) == 0 {
			return invalid(field+".options", ReasonRequired)
		}
		known := map[string]bool{}
		for place, option := range question.Options {
			optionField := fmt.Sprintf("%s.options[%d]", field, place)
			if !localIDPattern.MatchString(option.ID) {
				return invalid(optionField+".id", ReasonFormat)
			}
			if known[option.ID] {
				return invalid(optionField+".id", ReasonDuplicate)
			}
			if err := checkText(optionField+".label", option.Label, MaxLabelLength, true); err != nil {
				return err
			}
			if option.Exclusive && !question.Multiple {
				return invalid(optionField+".exclusive", ReasonFormat)
			}
			if option.Sentence != nil {
				if !option.Exclusive {
					return invalid(optionField+".sentence", ReasonFormat)
				}
				if err := checkText(optionField+".sentence", *option.Sentence, MaxLabelLength, true); err != nil {
					return err
				}
			}
			known[option.ID] = true
		}
		// A question may depend on an earlier one only, so no two wait for each other.
		if err := checkCondition(field+".onlyIf", question.OnlyIf, options); err != nil {
			return err
		}
		options[question.ID] = known
	}
	sections, aiFields := map[string]bool{}, map[string]bool{}
	for index := range content.Sections {
		section := &content.Sections[index]
		field := fmt.Sprintf("sections[%d]", index)
		if !localIDPattern.MatchString(section.ID) {
			return invalid(field+".id", ReasonFormat)
		}
		if sections[section.ID] {
			return invalid(field+".id", ReasonDuplicate)
		}
		sections[section.ID] = true
		if err := checkText(field+".title", section.Title, MaxTitleLength, true); err != nil {
			return err
		}
		if err := checkCount(field+".content", len(section.Content), MaxItems); err != nil {
			return err
		}
		switch section.IfNoResult {
		case "":
			section.IfNoResult = NoResultNotAssessed
		case NoResultNotAssessed, NoResultOmit, NoResultAsk:
		default:
			return invalid(field+".ifNoResult", ReasonFormat)
		}
		if section.Content == nil {
			section.Content = []Item{}
		}
		for place, item := range section.Content {
			if err := checkItem(fmt.Sprintf("%s.content[%d]", field, place), item, options); err != nil {
				return err
			}
			if item.AI != nil {
				if aiFields[item.AI.ID] {
					return invalid(fmt.Sprintf("%s.content[%d].ai.id", field, place), ReasonDuplicate)
				}
				aiFields[item.AI.ID] = true
			}
		}
		if err := checkCondition(field+".showIf", section.ShowIf, options); err != nil {
			return err
		}
	}
	if err := checkCount("aiFields", len(aiFields), MaxAIFields); err != nil {
		return err
	}
	// A field without inputs reads every element the visible sections write: the same
	// limit as a field that names its inputs. Nothing is cut silently.
	written := map[string]bool{}
	for _, section := range content.Sections {
		for _, item := range section.Content {
			if item.Type == ItemElement && item.Element != "" && !section.Hidden {
				written[item.Element] = true
			}
		}
	}
	for index, section := range content.Sections {
		for place, item := range section.Content {
			if item.AI == nil || len(item.AI.Inputs) > 0 || section.Hidden {
				continue
			}
			if len(written) > MaxAIInputs {
				return invalid(fmt.Sprintf("sections[%d].content[%d].ai.inputs", index, place), ReasonTooMany)
			}
		}
	}
	return checkCount("elements", len(content.ElementIDs()), MaxElements)
}

func checkItem(field string, item Item, options map[string]map[string]bool) error {
	set := 0
	for _, present := range []bool{item.Text != nil, item.Element != "", item.Question != "", item.AI != nil} {
		if present {
			set++
		}
	}
	switch item.Type {
	case ItemBreak:
		if set != 0 {
			return invalid(field, ReasonFormat)
		}
		return nil
	case ItemText:
		if item.Text == nil || set != 1 {
			return invalid(field, ReasonFormat)
		}
		return checkText(field+".text", *item.Text, MaxTextLength, false)
	case ItemElement:
		if set != 1 || !elementIDPattern.MatchString(item.Element) {
			return invalid(field+".element", ReasonFormat)
		}
		return nil
	case ItemQuestion:
		if set != 1 || item.Question == "" {
			return invalid(field+".question", ReasonFormat)
		}
		if options[item.Question] == nil {
			return invalid(field+".question", ReasonUnknown)
		}
		return nil
	case ItemAI:
		if !AIFieldsEnabled() {
			return invalid(field+".type", ReasonFormat)
		}
		if item.AI == nil || set != 1 {
			return invalid(field+".ai", ReasonFormat)
		}
		return item.AI.check(field + ".ai")
	}
	return invalid(field+".type", ReasonFormat)
}

func checkCondition(field string, condition *Condition, options map[string]map[string]bool) error {
	if condition == nil {
		return nil
	}
	if (condition.Question == "") == (condition.Element == "") {
		return invalid(field, ReasonFormat)
	}
	if condition.Element != "" {
		if !elementIDPattern.MatchString(condition.Element) || len(condition.In) != 0 ||
			(condition.Is != ElementAssessed && condition.Is != ElementNotAssessed) {
			return invalid(field, ReasonFormat)
		}
		return nil
	}
	known := options[condition.Question]
	if known == nil {
		return invalid(field, ReasonUnknown)
	}
	if condition.Is != "" || len(condition.In) == 0 || len(condition.In) > MaxOptions {
		return invalid(field, ReasonFormat)
	}
	for _, option := range condition.In {
		if !known[option] {
			return invalid(field, ReasonUnknown)
		}
	}
	return nil
}

// ElementIDs returns the report elements the template reads, each once, in order.
func (content Content) ElementIDs() []string {
	ids, seen := []string{}, map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, section := range content.Sections {
		for _, item := range section.Content {
			add(item.Element)
			// The field of a hidden section does not exist: its inputs are not read.
			if item.AI != nil && AIFieldsEnabled() && !section.Hidden {
				for _, input := range item.AI.Inputs {
					add(input)
				}
			}
		}
		if section.ShowIf != nil {
			add(section.ShowIf.Element)
		}
	}
	for _, question := range content.Questions {
		if question.OnlyIf != nil {
			add(question.OnlyIf.Element)
		}
	}
	return ids
}

// Languages returns the languages in which the template's own words are all written.
func Languages(content Content) []string {
	fr, en := true, true
	see := func(text Text) {
		if text.empty() {
			return
		}
		fr, en = fr && strings.TrimSpace(text.FR) != "", en && strings.TrimSpace(text.EN) != ""
	}
	for _, section := range content.Sections {
		see(section.Title)
		for _, item := range section.Content {
			if item.Text != nil {
				see(*item.Text)
			}
			if item.AI != nil {
				see(item.AI.Label)
			}
		}
	}
	for _, question := range content.Questions {
		see(question.Label)
		for _, words := range []*Text{question.Before, question.IfSkipped} {
			if words != nil {
				see(*words)
			}
		}
		for _, option := range question.Options {
			see(option.Label)
			if option.Sentence != nil {
				see(*option.Sentence)
			}
		}
	}
	languages := []string{}
	if fr {
		languages = append(languages, "fr")
	}
	if en {
		languages = append(languages, "en")
	}
	return languages
}

// DecodeContent reads stored content.
func DecodeContent(raw []byte) (Content, error) {
	var content Content
	err := json.Unmarshal(raw, &content)
	return content, err
}
