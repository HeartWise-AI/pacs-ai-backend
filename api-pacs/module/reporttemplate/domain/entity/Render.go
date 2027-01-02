package entity

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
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
	// ShortText is the sentence of a vessel line without the name of the vessel, to
	// print beside that name; nil for every other element.
	ShortText *Text `json:"shortText"`
	Reason    *struct {
		Code string `json:"code"`
		Text
	} `json:"reason"`
	Cautions []Text `json:"cautions"`
	// OncePerReport are the remarks at the end of the sentence that other elements repeat
	// word for word: a report says each of them once.
	OncePerReport []Text      `json:"oncePerReport"`
	Concept       string      `json:"concept"`
	Origin        string      `json:"origin"`
	Source        *FactSource `json:"source"`
	ResolvedFrom  string      `json:"resolvedFrom"`
	DerivedFrom   []string    `json:"derivedFrom"`
	Rule          *Text       `json:"rule"`
	// Value and Details are read for AI fields only (degrees of the vessels, number of
	// diseased vessels): the report prints the sentence.
	Value   json.RawMessage `json:"value"`
	Details json.RawMessage `json:"details"`
}

// FactSource is the run an element was read from.
type FactSource struct {
	ModelName    string `json:"modelName"`
	ModelVersion string `json:"modelVersion"`
	JobID        string `json:"jobId"`
	CompletedAt  string `json:"completedAt"`
	// Provenance is how the model got the value, when it says so.
	Provenance *Text     `json:"provenance"`
	NewerRun   *NewerRun `json:"newerRun"`
}

// NewerRun is a later run of the same model that gave no result: the value shown is
// that of the run before it.
type NewerRun struct {
	// Status is failed, running or not_finished.
	Status       string `json:"status"`
	StartedAt    string `json:"startedAt,omitempty"`
	CompletedAt  string `json:"completedAt,omitempty"`
	ModelVersion string `json:"modelVersion,omitempty"`
}

func (fact Fact) assessed() bool { return fact.State == ElementAssessed && fact.Sentence != nil }

// predicted reports whether the element is physiology predicted from the images
// (FFR, iFR): it always has its own line and never the look of a stenosis.
func (fact Fact) predicted() bool { return strings.HasSuffix(fact.Concept, "_physiology") }

// Answer is what the user gave to one question: an option, their own words, or a skip. To a
// question with Multiple: Options, alone or with their own words, or any of the three others.
type Answer struct {
	Option  string   `json:"option,omitempty"`
	Options []string `json:"options,omitempty"`
	Text    string   `json:"text,omitempty"`
	Skipped bool     `json:"skipped,omitempty"`
}

// chose reports whether the user chose an option.
func (answer Answer) chose(option string) bool {
	return option != "" && (answer.Option == option || slices.Contains(answer.Options, option))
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
	Kind         string    `json:"kind"`
	Element      string    `json:"element,omitempty"`
	ModelName    string    `json:"modelName,omitempty"`
	ModelVersion string    `json:"modelVersion,omitempty"`
	JobID        string    `json:"jobId,omitempty"`
	CompletedAt  string    `json:"completedAt,omitempty"`
	Provenance   *Text     `json:"provenance,omitempty"`
	NewerRun     *NewerRun `json:"newerRun,omitempty"`
	Rule         *Text     `json:"rule,omitempty"`
	DerivedFrom  []string  `json:"derivedFrom,omitempty"`
	Question     string    `json:"question,omitempty"`
}

// Sentence states.
const (
	SentenceWritten     = "written"
	SentenceNotAssessed = "not_assessed"
	// SentenceToComplete holds a question nobody answered or skipped: the report cannot be confirmed.
	SentenceToComplete = "to_complete"
	// SentenceNotSpecified holds only questions the user chose to skip.
	SentenceNotSpecified = "not_specified"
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
	Untranslated bool `json:"untranslated,omitempty"`
	// AIField is the id of the AI field whose text goes here (State ai_field): the
	// viewer asks for it; Render never writes it.
	AIField string `json:"aiField,omitempty"`
	// AIBasis names what a text of that field is written from in this report (AIBasis):
	// a text written from another basis is out of date.
	AIBasis  string   `json:"aiBasis,omitempty"`
	Source   Source   `json:"source"`
	Sources  []Source `json:"sources"`
	Cautions []Text   `json:"cautions,omitempty"`
}

// ReportSection is one section of a filled report.
type ReportSection struct {
	ID        string     `json:"id"`
	Title     Text       `json:"title"`
	Sentences []Sentence `json:"sentences"`
}

// Omitted is what the report left out for lack of a value or of a decision. Element
// is the id of an element, of a question or of a section.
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
	notSpecified    = Text{FR: "non précisé", EN: "not specified"}
	noAnswer        = Text{FR: "sans réponse", EN: "no answer"}
	ownWords        = Text{FR: "réponse libre, condition non vérifiable", EN: "free-text answer, the condition cannot be checked"}
	noResultReason  = Text{FR: "aucune réponse du registre des éléments", EN: "no answer from the element registry"}
)

// notSpecifiedFR agrees with the label of a question, by Question.Agreement.
var notSpecifiedFR = map[string]string{"": "non précisé", "m": "non précisé", "f": "non précisée", "mp": "non précisés", "fp": "non précisées"}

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
		own := strings.TrimSpace(answer.Text) != ""
		for _, set := range []bool{answer.Option != "", len(answer.Options) > 0, own && len(answer.Options) == 0, answer.Skipped} {
			if set {
				given++
			}
		}
		if given != 1 || !utf8.ValidString(answer.Text) || utf8.RuneCountInString(answer.Text) > MaxTextLength {
			return invalid("answers", ReasonFormat)
		}
		if element, ok := strings.CutPrefix(id, ElementQuestionPrefix); ok {
			if !elements[element] || answer.Option != "" || len(answer.Options) > 0 {
				return invalid("answers", ReasonUnknown)
			}
			continue
		}
		question, ok := questions[id]
		if !ok || (answer.Option != "" && question.option(answer.Option) == nil) {
			return invalid("answers", ReasonUnknown)
		}
		if len(answer.Options) > 0 && !question.Multiple {
			return invalid("answers", ReasonFormat)
		}
		for index, option := range answer.Options {
			chosen := question.option(option)
			if chosen == nil {
				return invalid("answers", ReasonUnknown)
			}
			if chosen.Exclusive && (len(answer.Options) > 1 || strings.TrimSpace(answer.Text) != "") {
				return invalid("answers", ReasonFormat)
			}
			if slices.Contains(answer.Options[:index], option) {
				return invalid("answers", ReasonDuplicate)
			}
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
	remarked  map[Text]bool
	report    *Report
}

// Render fills the template. Every sentence carries its source. A value nobody
// gave is written "non évalué", left out and listed in Omitted, or asked for: it
// is never blank and never reads as normal.
func (content Content) Render(facts []Fact, answers map[string]Answer) Report {
	report := Report{Sections: []ReportSection{}, Pending: []PendingQuestion{}, Omitted: []Omitted{}}
	r := &renderer{facts: map[string]Fact{}, answers: answers, questions: map[string]Question{}, asked: map[string]bool{}, remarked: map[Text]bool{}, report: &report}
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
			if why := r.undecided(section.ShowIf); why != nil {
				r.omit(section.ID, section.Title.Filled(), *why)
			}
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
	return slices.ContainsFunc(condition.In, r.answers[condition.Question].chose)
}

// undecided says why a condition that does not hold was never decided: its question was
// skipped, not answered or answered in the user's own words, or its value is missing.
// nil when it was decided.
func (r *renderer) undecided(condition *Condition) *Text {
	if condition == nil {
		return nil
	}
	about := func(label, why Text) *Text {
		return &Text{FR: label.FR + " : " + why.FR, EN: label.EN + ": " + why.EN}
	}
	if condition.Element != "" {
		fact := r.facts[condition.Element]
		if condition.Is != ElementAssessed || fact.assessed() {
			return nil
		}
		label, _ := missingValue(condition.Element, fact)
		return about(label, notAssessedText)
	}
	question := r.questions[condition.Question]
	if !r.holds(question.OnlyIf) {
		return r.undecided(question.OnlyIf)
	}
	answer, given := r.answers[question.ID]
	switch label := question.Label.Filled(); {
	case !given:
		return about(label, noAnswer)
	case answer.Skipped:
		return about(label, notSpecified)
	case strings.TrimSpace(answer.Text) != "":
		return about(label, ownWords)
	}
	return nil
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
	// about names the question of an answer nobody gave, for a line that says nothing else.
	about *Text
	// agreement of that question's label, for an answer the user skipped.
	agreement string
	// missing is set for a value nobody gave in a section that leaves them out.
	missing *Omitted
}

func (piece part) isText() bool { return piece.source.Kind == SourceText }

func (piece part) hasWords() bool {
	return strings.Trim(piece.text.FR+piece.text.EN, " ,;.:()-") != ""
}

func (r *renderer) section(section Section) ReportSection {
	filled := ReportSection{ID: section.ID, Title: section.Title.Filled(), Sentences: []Sentence{}}
	line := []part{}
	flush := func() {
		if sentence, ok := join(r.leaveOut(line)); ok {
			sentence.ID = section.ID + "." + strconv.Itoa(len(filled.Sentences)+1)
			filled.Sentences = append(filled.Sentences, sentence)
		}
		line = []part{}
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
				if why := r.undecided(question.OnlyIf); why != nil {
					r.omit(question.ID, question.Label.Filled(), *why)
				}
				continue
			}
			answered := r.answer(question.ID, Source{Kind: SourceQuestion, Question: question.ID})
			if answered.state == SentenceNotSpecified && section.IfNoResult == NoResultOmit {
				answered.missing = &Omitted{Element: question.ID, Label: question.Label.Filled(), Reason: notSpecified}
			}
			line = append(line, answered)
		case ItemAI:
			// Alone on its line. Off: not rendered at all.
			flush()
			if item.AI == nil || !AIFieldsEnabled() {
				continue
			}
			label := item.AI.Label.Filled()
			source := Source{Kind: SourceAI}
			filled.Sentences = append(filled.Sentences, Sentence{
				ID: section.ID + "." + strconv.Itoa(len(filled.Sentences)+1), Label: &label, State: SentenceAIField,
				AIField: item.AI.ID, Source: source, Sources: []Source{source}})
		case ItemElement:
			value := r.element(section, item.Element)
			if !value.predicted || value.missing != nil {
				line = append(line, value)
				continue
			}
			// Alone on its line, with the words that introduce it.
			from := len(line)
			for from > 0 && line[from-1].isText() {
				from--
			}
			introduced := append(append([]part{}, line[from:]...), value)
			line = line[:from]
			flush()
			line = introduced
			flush()
		}
	}
	flush()
	return filled
}

// leaveOut drops the values nobody gave from a line of a section that leaves them
// out, and lists them. What was found on the same line always stays: the line goes
// only when nothing on it has a value. Between the user's own words a gap would read
// as a blank, so there the missing value is said in its place.
func (r *renderer) leaveOut(line []part) []part {
	missing, found, words := false, false, false
	for _, piece := range line {
		missing = missing || piece.missing != nil
		found = found || (piece.missing == nil && !piece.isText())
		words = words || (piece.isText() && piece.hasWords())
	}
	if !missing || (found && words) {
		return line
	}
	kept, dropNext := []part{}, false
	for _, piece := range line {
		if piece.missing != nil {
			r.report.Omitted = append(r.report.Omitted, *piece.missing)
			// Its separator goes with it: the one before, else the one after.
			if len(kept) > 0 && kept[len(kept)-1].isText() {
				kept = kept[:len(kept)-1]
			} else {
				dropNext = true
			}
			continue
		}
		if dropNext && piece.isText() {
			dropNext = false
			continue
		}
		dropNext = false
		kept = append(kept, piece)
	}
	if !found {
		return nil
	}
	return kept
}

func (r *renderer) omit(id string, label, reason Text) {
	r.report.Omitted = append(r.report.Omitted, Omitted{Element: id, Label: label, Reason: reason})
}

func (r *renderer) answer(id string, source Source) part {
	answer, question := r.answers[id], r.questions[id]
	before := Text{}
	if question.Before != nil {
		before = question.Before.Filled()
	}
	after := func(text Text) Text {
		return Text{FR: appendWords(before.FR, text.FR), EN: appendWords(before.EN, text.EN)}
	}
	given := []Text{}
	for _, option := range question.Options {
		if answer.chose(option.ID) {
			if option.Exclusive && option.Sentence != nil {
				return part{text: option.Sentence.Filled(), state: SentenceWritten, source: source}
			}
			given = append(given, option.Label.Filled())
		}
	}
	own := strings.Join(strings.Fields(answer.Text), " ")
	if own != "" {
		given = append(given, Text{FR: own, EN: own})
	}
	if len(given) > 0 {
		return part{text: after(listed(given)), state: SentenceWritten, source: source, ownWords: own != ""}
	}
	about := question.Label.Filled()
	if answer.Skipped && question.IfSkipped != nil {
		return part{text: question.IfSkipped.Filled(), state: SentenceNotSpecified, source: source}
	}
	if answer.Skipped {
		words := Text{FR: notSpecifiedFR[question.Agreement], EN: notSpecified.EN}
		return part{text: words, state: SentenceNotSpecified, source: source, about: &about, agreement: question.Agreement}
	}
	if question.Before != nil { // it says what is to be specified
		return part{text: after(toCompleteText), state: SentenceToComplete, source: source}
	}
	return part{text: toCompleteText, state: SentenceToComplete, source: source, about: &about}
}

// listed writes several answers as one: "IVA, Cx et CD".
func listed(answers []Text) Text {
	last := len(answers) - 1
	text := answers[last]
	if last == 0 {
		return text
	}
	fr, en := []string{}, []string{}
	for _, answer := range answers[:last] {
		fr, en = append(fr, answer.FR), append(en, answer.EN)
	}
	return Text{FR: strings.Join(fr, ", ") + " et " + text.FR, EN: strings.Join(en, ", ") + " and " + text.EN}
}

// skippedWords says which answer is missing from a sentence that says other things too:
// "voie d'abord non précisée" after "par voie" repeats no word. When the gender of the
// label is not known, it stands in brackets.
func (piece part) skippedWords(before Text) Text {
	if piece.agreement == "" {
		return Text{FR: "(" + piece.about.FR + " : " + piece.text.FR + ")", EN: "(" + piece.about.EN + ": " + piece.text.EN + ")"}
	}
	name := func(before, label string) string {
		if strings.TrimSpace(before) == "" {
			return label
		}
		said, first := strings.Fields(before), strings.Fields(label)
		if len(first) > 1 && strings.EqualFold(said[len(said)-1], first[0]) {
			return strings.Join(first[1:], " ")
		}
		letters := []rune(label)
		if len(letters) > 1 && !unicode.IsUpper(letters[1]) { // not an abbreviation
			letters[0] = unicode.ToLower(letters[0])
		}
		return string(letters)
	}
	return Text{FR: name(before.FR, piece.about.FR) + " " + piece.text.FR, EN: name(before.EN, piece.about.EN) + " " + piece.text.EN}
}

// once drops from the sentence of an element the remarks the report has already said.
func (r *renderer) once(fact Fact) Fact {
	sentence := fact.Sentence.Filled()
	for _, remark := range fact.OncePerReport {
		shorter := Text{FR: strings.TrimSuffix(sentence.FR, " "+remark.FR), EN: strings.TrimSuffix(sentence.EN, " "+remark.EN)}
		if r.remarked[remark] && shorter.FR != sentence.FR && shorter.EN != sentence.EN {
			sentence = shorter
		}
		r.remarked[remark] = true
	}
	fact.Sentence = &sentence
	return fact
}

// missingValue names an element nobody gave a value for, and why.
func missingValue(id string, fact Fact) (label, reason Text) {
	label, reason = Text{FR: "Élément retiré (" + id + ")", EN: "Removed element (" + id + ")"}, noResultReason
	if fact.Label != nil {
		label = fact.Label.Filled()
	}
	if fact.Reason != nil {
		reason = fact.Reason.Text.Filled()
	}
	return label, reason
}

func (r *renderer) element(section Section, id string) part {
	fact := r.facts[id]
	source := factSource(id, fact)
	if fact.assessed() {
		label, text := r.once(fact).words()
		return part{label: label, text: text, state: SentenceWritten, source: source,
			cautions: fact.Cautions, predicted: fact.predicted()}
	}
	label, reason := missingValue(id, fact)
	var missing *Omitted
	switch section.IfNoResult {
	case NoResultOmit:
		missing = &Omitted{Element: id, Label: label, Reason: reason}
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
			return value
		}
	}
	text := notAssessedText
	if fact.Sentence != nil { // the registry's sentence already says it, with the reason
		if itsLabel, itsText := fact.words(); itsLabel != nil {
			label, text = *itsLabel, itsText
		}
	}
	return part{label: &label, text: text, state: SentenceNotAssessed, source: source, predicted: fact.predicted(), missing: missing}
}

// MissingValue names an element nobody gave a value for, and why.
func MissingValue(id string, fact Fact) (label, reason Text) { return missingValue(id, fact) }

// FactSourceOf is the source of an element's value.
func FactSourceOf(id string, fact Fact) Source { return factSource(id, fact) }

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
		source.Provenance, source.NewerRun = fact.Source.Provenance, fact.Source.NewerRun
	}
	return source
}

// words are the label and the text of the element's sentence. The registry's short text
// is the text when there is one; without a label beside it, it would not say of which vessel.
func (fact Fact) words() (*Text, Text) {
	label, text := splitLabel(fact.Sentence.Filled())
	if short := fact.ShortText; label != nil && short != nil && short.FR != "" && short.EN != "" {
		text = *short
	}
	return label, text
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
	sentence := Sentence{State: SentenceWritten, Source: line[0].source, Sources: []Source{}}
	written := false
	if len(line) == 1 {
		if sentence.Label = line[0].label; sentence.Label == nil {
			sentence.Label = line[0].about
		}
	}
	for _, piece := range line {
		text := piece.text
		if piece.about != nil && piece.state == SentenceNotSpecified && len(line) > 1 {
			text = piece.skippedWords(sentence.Text)
		}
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
		written = written || (piece.state == SentenceWritten && !piece.isText())
		sentence.Predicted = sentence.Predicted || piece.predicted
		sentence.Cautions = append(sentence.Cautions, piece.cautions...)
		sentence.Untranslated = sentence.Untranslated || piece.ownWords
	}
	if written && sentence.State != SentenceToComplete {
		sentence.State = SentenceWritten // the finding of a line is not drawn as a missing value
	}
	// A comma before a question that was not asked is left hanging: drop it.
	sentence.Text = Text{FR: strings.Trim(sentence.Text.FR, " ,;"), EN: strings.Trim(sentence.Text.EN, " ,;")}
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
		words = words || piece.hasWords()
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
