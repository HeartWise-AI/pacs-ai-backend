package entity

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// An AI field is a line of a report that summarizes facts of the exam as its author asks.
// A fact is a line a report element renders, whole, with the degrees behind it for the
// coronary vessels. The chat backend (cardio-agent backend/src/template_fields) computes
// from them what is true of the whole (number of diseased vessels, non-severe, left main)
// and gives both to its model with the author's request. The model returns a plan: which
// statements, about which facts, in which order. Code writes every word. After two plans
// that cannot be used the text is written by rule, and the answer says which it is. The
// field is filled on demand by POST /v1/report-templates/{id}/ai-fields/{fieldId}/generate, never by Render.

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

// What the request and the label of an AI field must not hold beside identifierPatterns:
// they are stored, shown to every reader of a shared template and sent to the chat model
// at each use. An address, a telephone number, a social insurance number, a postal code,
// a name after a title or after "patient:", a date with the name of its month, a number
// after the name of a record. A name that stands alone is looked for by aiPossibleName.
var aiIdentifierPatterns = []*regexp.Regexp{
	regexp.MustCompile(`[^\s@]+@[^\s@]+\.[^\s@]+`),
	regexp.MustCompile(`(?:\+?1[ .-]?)?\(?\b\d{3}\)?[ .-]\d{3}[ .-]\d{4}\b`),
	regexp.MustCompile(`\(\d{3}\) ?\d{3}[ .-]?\d{4}\b`),
	regexp.MustCompile(`\b\d{3}[ -]\d{3}[ -]\d{3}\b`),
	regexp.MustCompile(`(?i)\b[a-z]\d[a-z][ -]?\d[a-z]\d\b`),
	// A name after a title, in capitals or not, also glued to its full stop or after initials. "MR" is a
	// regurgitation or a resonance, "dr" and "m" a part of an abbreviation, "miss" a verb
	// and "mrs" a score: those only as a title is written, or after "for".
	regexp.MustCompile(`\b(?:(?i:mmes?|mlles?|monsieur|messieurs|madame|mesdames|mademoiselle|docteure?s?|prof|professeure?s?)|Miss|MISS|Mrs|MRS|[Dd]re?s?|DRE?S?|Prs?|Mr|Ms)\b(?:\. *| +)(?:\p{L}(?:\. *| +)){0,3}\p{L}[\p{L}'-]+`),
	regexp.MustCompile(`\bMM\. *\p{L}[\p{L}'-]+`),
	regexp.MustCompile(`(?i)\b(?:pour|for|de|of) (?:miss|mrs)(?:\. *| +)\p{L}[\p{L}'-]+`),
	regexp.MustCompile(`(?i)\b(?:pr[ée]noms?|surnames?|(?:nom|name)s?(?: (?:de famille|de jeune fille|du patient|de la patiente|of (?:the )?patient))?|patiente?(?:\(e\))?)\s*[:=]\s*\p{L}`),
	regexp.MustCompile(`(?i)\b\d{1,2}(?:er)? (?:janvier|février|fevrier|mars|avril|mai|juin|juillet|août|aout|septembre|octobre|novembre|décembre|decembre|january|february|march|april|may|june|july|august|september|october|november|december)\b`),
	regexp.MustCompile(`(?i)\b(?:january|february|march|april|may|june|july|august|september|october|november|december) \d{1,2}(?:st|nd|rd|th)?,? (?:19|20)\d{2}\b`),
	// A record number of any length, also in groups; a date in groups, year, month or day first.
	regexp.MustCompile(`(?i)\b(?:dossier|mrn|nam|ramq|nas|nip|icm|sin|accession|record|chart)(?:\b|_)` + aiSeparated + `\d(?:[ -]?\d){2,}`),
	regexp.MustCompile(`(?i)\b(?:patiente?\(e\)|(?:patiente?|id|identifiant)(?:\b|_))` + aiSeparated + `\d(?:[ -]?\d){3,}`),
	regexp.MustCompile(`(?i)\b(?:dob|ddn|date de naissance|date of birth|birth ?date|n[ée]e? le|born(?: on)?)(?:\b|_)[ #:.=/_-]*\d{1,4}[-/. ]+\d`),
	regexp.MustCompile(`\b(?:0?[1-9]|[12]\d|3[01])[-/. ]+(?:0?[1-9]|1[0-2])[-/. ]+(?:19|20)\d{2}\b`),
	regexp.MustCompile(`\b(?:0?[1-9]|1[0-2])[-/. ]+(?:0?[1-9]|[12]\d|3[01])[-/. ]+(?:19|20)\d{2}\b`),
	regexp.MustCompile(`\b(?:19|20)\d{2}[-/. ]+(?:0?[1-9]|1[0-2])[-/. ]+(?:0?[1-9]|[12]\d|3[01])\b`),
}

// aiSeparated is what stands between the name of a record and its number: "MRN=", "ICM-", "patient ID: ".
const aiSeparated = `[ #:n°o.=/_-]*(?:(?:id|identifiant|identifier|num(?:[ée]ro|ber)?|no)\b[ #:n°o.=/_-]*)?`

// An initial and a name, "J. Tremblay", also "J. tremblay", after a space or an opening mark: "E/A. LVEF" and
// "34 ng/L. Lire" have none. The letter of a grade, a lead or a mode that ends a sentence is none
// either: "Mobitz I. Sinus rhythm", "mode M. Sténose aortique". The
// chat backend has the same rules (outbound.py) and the same examples in its tests.
var (
	aiInitialName = regexp.MustCompile(`(?:([\p{L}\d]+)[ .,:]+|^|[\s(\[«"',;:])(\p{Lu}|m)\. *(\p{L}[\p{L}'-]+)`)
	aiLettered    = foldedWords(`grade grades classe class type mode stade stage killip nyha onde wave groupe group vitamine vitamin niveau level catégorie category
		mobitz troponin troponins troponine troponines apo lead leads derivation derivations bav avb bloc block ccs forrester rentrop stanford
		debakey hepatite hepatitis regurgitation insuffisance fuite mitrale aortique tricuspide avl avr avf ii iii v1 v2 v3 v4 v5 v6`)
	aiNoName = foldedWords("le la un il en du au et ou on si in is it of or no we")
	// Words in lower case that may follow a letter and its full stop.
	aiNoSmallName = foldedWords(`le la un il en du au et ou on si in is it of or no we
		les une des elle de sans avec puis non pas est sont the and with without then not are was for to coli aureus epidermidis`)
)

func aiInitialAndName(text string) bool {
	for _, found := range aiInitialName.FindAllStringSubmatch(text, -1) {
		before, initial, name := found[1], found[2], aiFoldedWord(found[3])
		small := unicode.IsLower([]rune(found[3])[0])
		switch {
		case small && (initial == "M" || initial == "m"):
			return true
		case initial == "m" || aiLettered[aiFoldedWord(before)]:
		case small && !aiNoSmallName[name], !small && (initial == "M" || !aiNoName[name]):
			return true
		}
	}
	return false
}

func aiHoldsIdentifier(text string) bool {
	text = aiPlain(text)
	if aiInitialAndName(text) {
		return true
	}
	for _, pattern := range append(append([]*regexp.Regexp{}, identifierPatterns...), aiIdentifierPatterns...) {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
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
	for _, label := range []string{field.Label.FR, field.Label.EN} {
		if AIUnprinted(label) {
			return invalid(name+".label", ReasonFormat)
		}
		if aiHoldsIdentifier(label) {
			return invalid(name+".label", ReasonIdentifier)
		}
	}
	field.Label = Text{FR: norm.NFC.String(field.Label.FR), EN: norm.NFC.String(field.Label.EN)}
	field.Prompt = norm.NFC.String(strings.TrimSpace(field.Prompt))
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
	if AIUnprinted(field.Prompt) {
		return invalid(name+".prompt", ReasonFormat)
	}
	if aiHoldsIdentifier(field.Prompt) {
		return invalid(name+".prompt", ReasonIdentifier)
	}
	if word, named := aiPossibleName(field.Prompt); named {
		return &InvalidError{Field: name + ".prompt", Reason: ReasonName, Word: word}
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

// AIField returns the AI field with this id as this report holds it, and the elements
// it reads: its inputs, or every element the sections of this report write, in order.
// A section that is hidden, or that its condition leaves out of this report (facts and
// answers decide, exactly as Render does), is not part of the report: its field does not
// exist, its elements are not read by a field that names no input, and an input the
// template writes only there is not read either (skipped).
func (content Content) AIField(id string, facts []Fact, answers map[string]Answer) (field AIField, reads, skipped []string, found bool) {
	r := &renderer{facts: map[string]Fact{}, answers: answers, questions: map[string]Question{}}
	for _, fact := range facts {
		r.facts[fact.ID] = fact
	}
	for _, question := range content.Questions {
		r.questions[question.ID] = question
	}
	written, shown, anywhere := []string{}, map[string]bool{}, map[string]bool{}
	var stored *AIField
	for _, section := range content.Sections {
		inReport := !section.Hidden && r.holds(section.ShowIf)
		for _, item := range section.Content {
			if item.Type == ItemElement && item.Element != "" {
				anywhere[item.Element] = true
				if inReport && !shown[item.Element] {
					shown[item.Element] = true
					written = append(written, item.Element)
				}
			}
			if inReport && item.Type == ItemAI && item.AI != nil && item.AI.ID == id && stored == nil {
				copied := *item.AI
				stored = &copied
			}
		}
	}
	if stored == nil {
		return AIField{}, nil, nil, false
	}
	if len(stored.Inputs) == 0 {
		return *stored, written, []string{}, true
	}
	reads, skipped = []string{}, []string{}
	for _, input := range stored.Inputs {
		if anywhere[input] && !shown[input] {
			skipped = append(skipped, input)
			continue
		}
		reads = append(reads, input)
	}
	return *stored, reads, skipped, true
}

// AIFact is one fact an AI field may use: the line a report element renders for this
// exam, with what travels with that line in a report.
type AIFact struct {
	Element string
	// Label names the element to the user.
	Label Text
	// Phrase is the line as the report prints it: its label, then its words. The
	// lines of an element that renders several are joined by " ; " in French and
	// "; " in English.
	Phrase    Text
	Source    Source
	Cautions  []Text
	Predicted bool
	// Vessel, Segments and Count are the coronary degrees behind the line, for the facts
	// of the whole tree that code computes; empty for every other element.
	Vessel   string
	Segments []AISegment
	Count    *AICount
	// Provisional: the run read only a part of the exam.
	Provisional bool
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
		phrase := Text{FR: onOneLine(sentence.Text.FR, " ; "), EN: onOneLine(sentence.Text.EN, "; ")}
		if sentence.Label != nil {
			phrase = Text{FR: sentence.Label.FR + " : " + phrase.FR, EN: sentence.Label.EN + ": " + phrase.EN}
		}
		label := Text{FR: id, EN: id}
		if fact.Label != nil {
			label = fact.Label.Filled()
		}
		written = append(written, AIFact{Element: id, Label: label, Phrase: phrase, Source: factSource(id, fact),
			Cautions: sentence.Cautions, Predicted: sentence.Predicted,
			Vessel: AIVessel(fact.Concept), Segments: aiSegmentsOf(fact), Count: aiCountOf(fact)})
	}
	return written, missing
}

func onOneLine(text, between string) string {
	lines := []string{}
	for _, line := range strings.Split(text, "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, strings.TrimRight(line, " ;"))
		}
	}
	return strings.Join(lines, between)
}
