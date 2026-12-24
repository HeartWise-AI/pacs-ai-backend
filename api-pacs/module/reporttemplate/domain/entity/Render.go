package entity

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Fact is the answer of the element registry for one element and one study
// (study-service POST /studies/{uid}/report-elements/resolve). Its words are
// shown as given.
type Fact struct {
	ID       string `json:"id"`
	Label    *Text  `json:"label"`
	State    string `json:"state"`
	Sentence *Text  `json:"sentence"`
	Reason   *struct {
		Code string `json:"code"`
		Text
	} `json:"reason"`
	Cautions     []Text      `json:"cautions"`
	Concept      string      `json:"concept"`
	Origin       string      `json:"origin"`
	Source       *FactSource `json:"source"`
	ResolvedFrom string      `json:"resolvedFrom"`
	DerivedFrom  []string    `json:"derivedFrom"`
	Rule         *Text       `json:"rule"`
}

// FactSource is the run an element was read from.
type FactSource struct {
	ModelName    string `json:"modelName"`
	ModelVersion string `json:"modelVersion"`
	JobID        string `json:"jobId"`
	CompletedAt  string `json:"completedAt"`
}

func (fact Fact) assessed() bool { return fact.State == ElementAssessed && fact.Sentence != nil }

// predicted reports whether the element is physiology predicted from the images
// (FFR, iFR): it always has its own line and never the look of a stenosis.
func (fact Fact) predicted() bool { return strings.HasSuffix(fact.Concept, "_physiology") }

// Answer is what the user gave to one question: an option, their own words, or a skip.
type Answer struct {
	Option  string `json:"option,omitempty"`
	Text    string `json:"text,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
}

// ElementQuestionPrefix starts the id of the question asked in place of a value
// nobody gave (section option "ask").
const ElementQuestionPrefix = "element:"

// Where a sentence comes from.
const (
	SourceModel    = "model"
	SourceMeasured = "measured"
	SourceRule     = "rule"
	SourceQuestion = "question"
	SourceText     = "text"
)

var sourceRank = map[string]int{SourceModel: 0, SourceMeasured: 1, SourceRule: 2, SourceQuestion: 3, SourceText: 4}

// Source is where a sentence, or a part of it, comes from.
type Source struct {
	Kind         string   `json:"kind"`
	Element      string   `json:"element,omitempty"`
	ModelName    string   `json:"modelName,omitempty"`
	ModelVersion string   `json:"modelVersion,omitempty"`
	JobID        string   `json:"jobId,omitempty"`
	CompletedAt  string   `json:"completedAt,omitempty"`
	Rule         *Text    `json:"rule,omitempty"`
	DerivedFrom  []string `json:"derivedFrom,omitempty"`
	Question     string   `json:"question,omitempty"`
}

// Sentence states.
const (
	SentenceWritten     = "written"
	SentenceNotAssessed = "not_assessed"
	SentenceToComplete  = "to_complete"
)

// Sentence is one line of the report.
type Sentence struct {
	ID    string `json:"id"`
	Label *Text  `json:"label,omitempty"`
	Text  Text   `json:"text"`
	State string `json:"state"`
	// Predicted marks predicted physiology, drawn apart from the findings.
	Predicted bool `json:"predicted,omitempty"`
	// Untranslated is true when the user's own words are in the sentence: they
	// are the same in both languages.
	Untranslated bool     `json:"untranslated,omitempty"`
	Source       Source   `json:"source"`
	Sources      []Source `json:"sources"`
	Cautions     []Text   `json:"cautions,omitempty"`
}

// ReportSection is one section of a filled report.
type ReportSection struct {
	ID        string     `json:"id"`
	Title     Text       `json:"title"`
	Sentences []Sentence `json:"sentences"`
}

// Omitted is a line the template left out because nobody gave its value.
type Omitted struct {
	Element string `json:"element"`
	Label   Text   `json:"label"`
	Reason  Text   `json:"reason"`
}

// PendingQuestion is a question to ask before the report is complete.
type PendingQuestion struct {
	Question
	// Reason says why a missing value is asked for; nil for a template question.
	Reason *Text `json:"reason,omitempty"`
}

// ReportTemplateRef names the template version a report was made from.
type ReportTemplateRef struct {
	ID        string `json:"id"`
	Name      Text   `json:"name"`
	DotPhrase string `json:"dotPhrase"`
	Version   int    `json:"version"`
}

// Report is a filled template. It is returned, never stored.
type Report struct {
	Template         ReportTemplateRef `json:"template"`
	StudyInstanceUID string            `json:"studyInstanceUID"`
	RenderedAt       time.Time         `json:"renderedAt"`
	Sections         []ReportSection   `json:"sections"`
	Pending          []PendingQuestion `json:"pending"`
	Omitted          []Omitted         `json:"omitted"`
}

var (
	notAssessedText = Text{FR: "non évalué", EN: "not assessed"}
	toCompleteText  = Text{FR: "à préciser", EN: "to be specified"}
	noResultReason  = Text{FR: "aucune réponse du registre des éléments", EN: "no answer from the element registry"}
)

// CheckAnswers refuses an answer that is not to a question of the template.
func (content Content) CheckAnswers(answers map[string]Answer) error {
	questions, elements := map[string]Question{}, map[string]bool{}
	for _, question := range content.Questions {
		questions[question.ID] = question
	}
	for _, id := range content.ElementIDs() {
		elements[id] = true
	}
	for id, answer := range answers {
		given := 0
		for _, set := range []bool{answer.Option != "", strings.TrimSpace(answer.Text) != "", answer.Skipped} {
			if set {
				given++
			}
		}
		if given != 1 || !utf8.ValidString(answer.Text) || utf8.RuneCountInString(answer.Text) > MaxTextLength {
			return invalid("answers", ReasonFormat)
		}
		if element, ok := strings.CutPrefix(id, ElementQuestionPrefix); ok {
			if !elements[element] || answer.Option != "" {
				return invalid("answers", ReasonUnknown)
			}
			continue
		}
		question, ok := questions[id]
		if !ok || (answer.Option != "" && question.option(answer.Option) == nil) {
			return invalid("answers", ReasonUnknown)
		}
	}
	return nil
}

func (question Question) option(id string) *Option {
	for index := range question.Options {
		if question.Options[index].ID == id {
			return &question.Options[index]
		}
	}
	return nil
}

type renderer struct {
	facts     map[string]Fact
	answers   map[string]Answer
	questions map[string]Question
	asked     map[string]bool
	report    *Report
}

// Render fills the template. Every sentence carries its source. A value nobody
// gave is written "non évalué", left out and listed in Omitted, or asked for: it
// is never blank and never reads as normal.
func (content Content) Render(facts []Fact, answers map[string]Answer) Report {
	report := Report{Sections: []ReportSection{}, Pending: []PendingQuestion{}, Omitted: []Omitted{}}
	r := &renderer{facts: map[string]Fact{}, answers: answers, questions: map[string]Question{}, asked: map[string]bool{}, report: &report}
	for _, fact := range facts {
		r.facts[fact.ID] = fact
	}
	for _, question := range content.Questions {
		r.questions[question.ID] = question
	}
	visible := make([]Section, 0, len(content.Sections))
	used := map[string]bool{}
	for _, section := range content.Sections {
		if section.Hidden {
			continue
		}
		if section.ShowIf != nil {
			used[section.ShowIf.Question] = true
		}
		if !r.holds(section.ShowIf) {
			continue
		}
		visible = append(visible, section)
		for _, item := range section.Content {
			used[item.Question] = true
		}
	}
	// A question used only to decide whether another is asked is needed too.
	for index := len(content.Questions) - 1; index >= 0; index-- {
		if question := content.Questions[index]; used[question.ID] && question.OnlyIf != nil {
			used[question.OnlyIf.Question] = true
		}
	}
	for _, question := range content.Questions {
		if _, answered := answers[question.ID]; used[question.ID] && !answered && r.holds(question.OnlyIf) {
			report.Pending = append(report.Pending, PendingQuestion{Question: question})
		}
	}
	for _, section := range visible {
		if filled := r.section(section); len(filled.Sentences) > 0 {
			report.Sections = append(report.Sections, filled)
		}
	}
	return report
}

func (r *renderer) holds(condition *Condition) bool {
	if condition == nil {
		return true
	}
	if condition.Element != "" {
		return r.facts[condition.Element].assessed() == (condition.Is == ElementAssessed)
	}
	// A question that is not asked has no answer that counts.
	if !r.holds(r.questions[condition.Question].OnlyIf) {
		return false
	}
	answer := r.answers[condition.Question].Option
	for _, option := range condition.In {
		if answer != "" && option == answer {
			return true
		}
	}
	return false
}

// part is one item of a line, in words.
type part struct {
	label     *Text
	text      Text
	state     string
	source    Source
	cautions  []Text
	predicted bool
	ownWords  bool
}

func (r *renderer) section(section Section) ReportSection {
	filled := ReportSection{ID: section.ID, Title: section.Title.Filled(), Sentences: []Sentence{}}
	line, leftOut := []part{}, false
	flush := func() {
		if sentence, ok := join(line); ok && !leftOut {
			sentence.ID = section.ID + "." + strconv.Itoa(len(filled.Sentences)+1)
			filled.Sentences = append(filled.Sentences, sentence)
		}
		line, leftOut = []part{}, false
	}
	for _, item := range section.Content {
		switch item.Type {
		case ItemBreak:
			flush()
		case ItemText:
			line = append(line, part{text: item.Text.Filled(), state: SentenceWritten, source: Source{Kind: SourceText}})
		case ItemQuestion:
			question := r.questions[item.Question]
			if !r.holds(question.OnlyIf) {
				continue
			}
			answered := r.answer(question.ID, Source{Kind: SourceQuestion, Question: question.ID})
			if answered.state == SentenceToComplete && section.IfNoResult == NoResultOmit && r.answers[question.ID].Skipped {
				leftOut = true
				r.omit(question.ID, question.Label.Filled(), toCompleteText)
			}
			line = append(line, answered)
		case ItemElement:
			value, shown := r.element(section, item.Element)
			switch {
			case !shown:
				leftOut = true
			case value.predicted:
				flush()
				line = append(line, value)
				flush()
			default:
				line = append(line, value)
			}
		}
	}
	flush()
	return filled
}

func (r *renderer) omit(id string, label, reason Text) {
	r.report.Omitted = append(r.report.Omitted, Omitted{Element: id, Label: label, Reason: reason})
}

func (r *renderer) answer(id string, source Source) part {
	answer := r.answers[id]
	if option := r.questions[id].option(answer.Option); option != nil {
		return part{text: option.Label.Filled(), state: SentenceWritten, source: source}
	}
	if own := strings.Join(strings.Fields(answer.Text), " "); own != "" {
		return part{text: Text{FR: own, EN: own}, state: SentenceWritten, source: source, ownWords: true}
	}
	return part{text: toCompleteText, state: SentenceToComplete, source: source}
}

func (r *renderer) element(section Section, id string) (part, bool) {
	fact, known := r.facts[id]
	source := factSource(id, fact)
	if fact.assessed() {
		label, text := splitLabel(fact.Sentence.Filled())
		return part{label: label, text: text, state: SentenceWritten, source: source,
			cautions: fact.Cautions, predicted: fact.predicted()}, true
	}
	label := Text{FR: "Élément retiré (" + id + ")", EN: "Removed element (" + id + ")"}
	if fact.Label != nil {
		label = fact.Label.Filled()
	}
	reason := noResultReason
	if known && fact.Reason != nil {
		reason = fact.Reason.Text.Filled()
	}
	switch section.IfNoResult {
	case NoResultOmit:
		r.omit(id, label, reason)
		return part{}, false
	case NoResultAsk:
		questionID := ElementQuestionPrefix + id
		answer, answered := r.answers[questionID]
		if !answered && !r.asked[id] {
			r.asked[id] = true
			r.report.Pending = append(r.report.Pending, PendingQuestion{
				Question: Question{ID: questionID, Label: label, Options: []Option{}}, Reason: &reason})
		}
		if answered && !answer.Skipped {
			value := r.answer(questionID, Source{Kind: SourceQuestion, Question: questionID, Element: id})
			value.label = &label
			return value, true
		}
	}
	text := notAssessedText
	if fact.Sentence != nil { // the registry's sentence already says it, with the reason
		if itsLabel, itsText := splitLabel(fact.Sentence.Filled()); itsLabel != nil {
			label, text = *itsLabel, itsText
		}
	}
	return part{label: &label, text: text, state: SentenceNotAssessed, source: source, predicted: fact.predicted()}, true
}

func factSource(id string, fact Fact) Source {
	source := Source{Kind: SourceModel, Element: id, DerivedFrom: fact.DerivedFrom}
	if fact.ResolvedFrom != "" {
		source.Element = fact.ResolvedFrom
	}
	switch fact.Origin {
	case "measured":
		source.Kind = SourceMeasured
	case "rule":
		source.Kind, source.Rule = SourceRule, fact.Rule
	}
	if fact.Source != nil {
		source.ModelName, source.ModelVersion = fact.Source.ModelName, fact.Source.ModelVersion
		source.JobID, source.CompletedAt = fact.Source.JobID, fact.Source.CompletedAt
	}
	return source
}

// splitLabel separates "IVA : ..." into its label and the rest, for the layout.
// No word changes. Both languages split, or neither does.
func splitLabel(sentence Text) (*Text, Text) {
	sentence = Text{FR: withoutFinalStop(sentence.FR), EN: withoutFinalStop(sentence.EN)}
	labelFR, restFR, okFR := strings.Cut(sentence.FR, " : ")
	labelEN, restEN, okEN := strings.Cut(sentence.EN, ": ")
	if !okFR || !okEN || strings.ContainsAny(labelFR+labelEN, ".;") {
		return nil, sentence
	}
	return &Text{FR: labelFR, EN: labelEN}, Text{FR: restFR, EN: restEN}
}

func withoutFinalStop(value string) string {
	return strings.TrimSuffix(strings.TrimSpace(value), ".")
}

// join makes one sentence of the parts of a line. The source shown is that of
// the part furthest from the user: a model before a rule, an answer, a text.
func join(line []part) (Sentence, bool) {
	line = trimmed(line)
	if len(line) == 0 {
		return Sentence{}, false
	}
	sentence := Sentence{State: SentenceWritten, Source: line[0].source, Sources: []Source{}, Predicted: line[0].predicted}
	if len(line) == 1 {
		sentence.Label = line[0].label
	}
	for _, piece := range line {
		text := piece.text
		if piece.label != nil && len(line) > 1 {
			text = Text{FR: piece.label.FR + " : " + text.FR, EN: piece.label.EN + ": " + text.EN}
		}
		sentence.Text = Text{FR: appendWords(sentence.Text.FR, text.FR), EN: appendWords(sentence.Text.EN, text.EN)}
		if sourceRank[piece.source.Kind] < sourceRank[sentence.Source.Kind] {
			sentence.Source = piece.source
		}
		if piece.source.Kind != SourceText || len(line) == 1 {
			sentence.Sources = append(sentence.Sources, piece.source)
		}
		if piece.state != SentenceWritten && sentence.State != SentenceToComplete {
			sentence.State = piece.state
		}
		sentence.Cautions = append(sentence.Cautions, piece.cautions...)
		sentence.Untranslated = sentence.Untranslated || piece.ownWords
	}
	// A comma before a question that was not asked is left hanging: drop it.
	sentence.Text = Text{FR: strings.Trim(sentence.Text.FR, " ,"), EN: strings.Trim(sentence.Text.EN, " ,")}
	return sentence, true
}

// trimmed drops the empty texts, and the whole line when all that is left of it
// is the punctuation between answers that were not asked for.
func trimmed(line []part) []part {
	kept := []part{}
	words := false
	for _, piece := range line {
		if piece.text.empty() {
			continue
		}
		kept = append(kept, piece)
		words = words || strings.Trim(piece.text.FR+piece.text.EN, " ,;.:()-") != ""
	}
	if !words {
		return nil
	}
	return kept
}

// appendWords puts a space between two pieces unless one is there or the next is punctuation.
func appendWords(before, after string) string {
	if before == "" || after == "" || strings.HasSuffix(before, " ") || strings.HasPrefix(after, " ") ||
		strings.HasSuffix(before, "(") || strings.HasSuffix(before, "'") || strings.HasSuffix(before, "’") ||
		strings.ContainsRune(",.;)", rune(after[0])) {
		return before + after
	}
	return before + " " + after
}
