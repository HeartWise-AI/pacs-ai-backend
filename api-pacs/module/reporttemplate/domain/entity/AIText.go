package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxAITextLength is the longest text of an AI field: the limit of the chat backend for
// what it writes (MAX_TEXT_CHARS there), with some room.
const MaxAITextLength = 4000

// Why a text of the chat backend is not shown.
const (
	AITextEmpty       = "text_empty"
	AITextTooLong     = "text_too_long"
	AITextFormat      = "text_format"
	AITextIdentifier  = "text_identifier"
	AITextNumber      = "text_number_not_in_results"
	AITextUnknownFact = "text_unknown_fact"
	// A text about the coronary arteries that is not written from a result with a severe lesion.
	AITextLesionLeftOut = "text_lesion_left_out"
)

// AIUnprinted reports whether the text holds a character that is not printed: a control,
// a format character (zero-width, direction, soft hyphen), a line or paragraph separator,
// a private-use character, a surrogate, a code that no character has, or a joiner, a filler or a
// variation selector, that Unicode counts as a letter or a mark. The chat backend refuses a request that has one.
func AIUnprinted(text string) bool {
	if !utf8.ValidString(text) {
		return true
	}
	for _, r := range text {
		if unicode.IsControl(r) || !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs) ||
			unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			return true
		}
	}
	return false
}

// AIPhrase is a fact on one line, without its final full stop.
func AIPhrase(fact string) string {
	return strings.TrimRight(strings.Join(strings.Fields(fact), " "), ". ")
}

// AISegment is one coronary segment of a vessel line as study-service reads it, with the
// degree the report prints. It has no word of the result: names and degrees are codes.
type AISegment struct {
	Name     string `json:"name"`
	Severity string `json:"severity"`
	Percent  *int   `json:"percent"`
}

// AICount is the number of diseased vessels by the rule of the report.
type AICount struct {
	Vessels   []string `json:"vessels"`
	LeftMain  bool     `json:"leftMain"`
	Uncounted []string `json:"uncounted"`
}

func set(words string) map[string]bool {
	known := map[string]bool{}
	for _, word := range strings.Fields(words) {
		known[word] = true
	}
	return known
}

// The names the chat backend knows. A result with another one is sent as its line only.
var (
	aiSegments = set("left_main prox_lad mid_lad dist_lad D1 D2 prox_lcx mid_lcx dist_lcx om1 om2 bx prox_rca mid_rca dist_rca pda posterolateral")
	aiDegrees  = set("not_flagged mild mild_to_moderate moderate possible severe critical occluded")
	aiVessels  = map[string]string{"coronary_left_main": "left_main", "coronary_lad": "lad", "coronary_lcx": "lcx", "coronary_rca": "rca"}
)

const aiCountConcept = "diseased_vessel_count"

// AIVessel is the coronary vessel an element says the degree of, "" for another element.
func AIVessel(concept string) string { return aiVessels[concept] }

// aiSegmentsOf are the segments of a vessel line; none when any of them cannot be read:
// the vessel then has no known degree, and nothing is said of the whole tree.
func aiSegmentsOf(fact Fact) []AISegment {
	var value struct {
		Segments []struct {
			Segment  string   `json:"segment"`
			Severity string   `json:"severity"`
			Percent  *float64 `json:"percent"`
		} `json:"segments"`
	}
	if AIVessel(fact.Concept) == "" || json.Unmarshal(fact.Value, &value) != nil || len(value.Segments) > 20 {
		return nil
	}
	segments := []AISegment{}
	for _, one := range value.Segments {
		segment := AISegment{Name: one.Segment, Severity: one.Severity}
		if !aiSegments[one.Segment] || !aiDegrees[one.Severity] {
			return nil
		}
		if one.Percent != nil {
			percent := int(*one.Percent)
			if *one.Percent != math.Trunc(*one.Percent) || percent < 0 || percent > 100 {
				return nil
			}
			segment.Percent = &percent
		}
		segments = append(segments, segment)
	}
	return segments
}

// aiCountOf is the number of diseased vessels; nil when it cannot be read.
func aiCountOf(fact Fact) *AICount {
	if fact.Concept != aiCountConcept && fact.ID != aiCountConcept {
		return nil
	}
	var number *int
	var details struct {
		Vessels            []string `json:"vessels"`
		LeftMain           bool     `json:"leftMain"`
		PossibleNotCounted []string `json:"possibleNotCounted"`
	}
	if json.Unmarshal(fact.Value, &number) != nil || json.Unmarshal(fact.Details, &details) != nil || number == nil || *number != len(details.Vessels) {
		return nil
	}
	count := &AICount{Vessels: []string{}, LeftMain: details.LeftMain, Uncounted: []string{}}
	known, seen := set("lad lcx rca"), map[string]bool{}
	for _, vessel := range details.Vessels {
		if !known[vessel] || seen[vessel] {
			return nil
		}
		seen[vessel] = true
		count.Vessels = append(count.Vessels, vessel)
	}
	for _, vessel := range details.PossibleNotCounted {
		if (!known[vessel] && vessel != "left_main") || seen[vessel] {
			return nil
		}
		seen[vessel] = true
		count.Uncounted = append(count.Uncounted, vessel)
	}
	if count.LeftMain && !(slices.Contains(count.Vessels, "lad") && slices.Contains(count.Vessels, "lcx")) || count.LeftMain && slices.Contains(count.Uncounted, "left_main") {
		return nil // a diseased left main counts as LAD and LCx
	}
	return count
}

// severe reports whether the fact finds a severe, critical or occluded segment, counts a diseased vessel, or is the line of
// a vessel of which no degree could be read: it may find one, and the chat backend writes it as it is.
func (fact AIFact) severe() bool {
	if fact.Count != nil {
		return len(fact.Count.Vessels) > 0 || fact.Count.LeftMain
	}
	return fact.Vessel != "" && len(fact.Segments) == 0 || slices.ContainsFunc(fact.Segments, func(segment AISegment) bool {
		return segment.Severity == "severe" || segment.Severity == "critical" || segment.Severity == "occluded"
	})
}

// aiOnlyMissing is a text that says only what the exam does not have: it is written from no result.
var aiOnlyMissing = regexp.MustCompile(`^(?:(?:Sans résultat|Résultat provisoire, non repris|No result|Provisional result, not used) ?: [^.]+\.(?: |$))+$`)

var aiNumber = regexp.MustCompile(`\d+(?:[.,]\d+)?`)

// aiNumbers are the numbers of a text, written as the chat backend compares them: 0,80 is 0.8.
// The digits of a name (D1, OM1, 1.2.3) count too.
func aiNumbers(text string) map[string]bool {
	numbers := map[string]bool{}
	for _, number := range aiNumber.FindAllString(aiPlain(text), -1) {
		number = strings.ReplaceAll(number, ",", ".")
		if strings.Contains(number, ".") {
			number = strings.TrimRight(strings.TrimRight(number, "0"), ".")
		}
		if number = strings.TrimLeft(number, "0"); number == "" || number[0] == '.' {
			number = "0" + number
		}
		numbers[number] = true
	}
	return numbers
}

// CheckAIText looks again at a text of the chat backend, which writes every word of it by code: one line
// without markup or identifier, written from results that were sent, and no number that is
// not in one of those it uses (2 or 3 diseased vessels apart). A number in the name of a missing result
// counts where the text names that result. A text about the coronary arteries is written from
// every result that finds a severe lesion or counts a diseased vessel: one that leaves any out could reassure
// falsely. It returns the code of what is wrong, "" when nothing is.
func CheckAIText(text string, used []string, sent map[string]AIFact, language string, missing []string) string {
	given, places, allowed := "", "", map[string]bool{}
	for _, label := range missing {
		if strings.Contains(strings.ToLower(aiPlain(text)), strings.ToLower(aiPlain(label))) {
			given += "\n" + label
		}
	}
	seen, coronary := map[string]bool{}, false
	for _, id := range used {
		fact, known := sent[id]
		if !known || seen[id] {
			return AITextUnknownFact
		}
		seen[id] = true
		given += "\n" + inLanguage(fact.Phrase.Filled(), language)
		if fact.Vessel != "" || fact.Count != nil {
			coronary = true
			given += "\n2 3"
		}
		for _, segment := range fact.Segments {
			places += "\n" + segment.Name // the 1 of "D1"
			if segment.Percent != nil {
				given += "\n" + strconv.Itoa(*segment.Percent)
			}
		}
	}
	markup := func(r rune) bool { return strings.ContainsRune("{}[]*_`#|\\", r) && !strings.ContainsRune(given, r) }
	switch {
	case strings.TrimSpace(text) == "":
		return AITextEmpty
	case utf8.RuneCountInString(text) > MaxAITextLength:
		return AITextTooLong
	case AIUnprinted(text) || aiTag.MatchString(text) || strings.IndexFunc(text, markup) >= 0:
		return AITextFormat
	case aiHoldsIdentifier(text, false):
		return AITextIdentifier
	case len(used) == 0 && (len(missing) == 0 || !aiOnlyMissing.MatchString(text)):
		return AITextUnknownFact
	}
	for id, fact := range sent {
		if coronary && !seen[id] && fact.severe() {
			return AITextLesionLeftOut
		}
	}
	for number := range aiNumbers(given + places) {
		allowed[number] = true
	}
	for number := range aiNumbers(text) {
		if !allowed[number] {
			return AITextNumber
		}
	}
	return ""
}

// "<" and ">" compare a value, unless they open a tag.
var aiTag = regexp.MustCompile(`<\s*[\p{L}/!?]`)

func inLanguage(text Text, language string) string {
	if language == "en" {
		return text.EN
	}
	return text.FR
}

// AIBasis names what an AI text is written from: the exam, the version of the template, the field
// as its author stored it, and for each element the field reads in this report the line
// it renders in both languages and the run that line comes from, or why it has none. A text is current only
// for the basis it was written from: another run, another result, a result that is no longer provisional, another version of the
// template or another shown section is another basis.
func AIBasis(templateID, studyInstanceUID string, version int, field AIField, facts []AIFact, missing []Omitted) string {
	type line struct {
		Element, FR, EN, Model, ModelVersion, Job, CompletedAt string
		Provisional                                            bool `json:",omitempty"`
	}
	basis := struct {
		Template string
		Study    string
		Version  int
		Field    AIField
		Facts    []line
		Missing  []string
	}{Template: templateID, Study: strings.TrimSpace(studyInstanceUID), Version: version, Field: field, Facts: []line{}, Missing: []string{}}
	for _, fact := range facts {
		basis.Facts = append(basis.Facts, line{fact.Element, fact.Phrase.FR, fact.Phrase.EN, fact.Source.ModelName, fact.Source.ModelVersion,
			fact.Source.JobID, fact.Source.CompletedAt, fact.Provisional})
	}
	for _, omitted := range missing {
		basis.Missing = append(basis.Missing, omitted.Element+"\n"+omitted.Reason.FR+"\n"+omitted.Reason.EN)
	}
	sort.Strings(basis.Missing)
	encoded, _ := json.Marshal(basis)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:16])
}

// aiReading is the first number of a clause, with the words before it and what stands after it.
type aiReading struct {
	words []string
	// number is written as aiNumbers writes it.
	number, rest string
}

var (
	aiClauseEnd = regexp.MustCompile(`[.;](?:\s+|$)`)
	aiUnit      = regexp.MustCompile(`^points?\b\s*`)
)

func aiClauses(text string) []string {
	return aiClauseEnd.Split(strings.ToLower(strings.Join(strings.Fields(aiPlain(text)), " ")), -1)
}

func aiSaidWords(text string) []string {
	words := []string{}
	for _, word := range strings.Fields(text) {
		if word = strings.Trim(word, ":,()~"); word != "" {
			words = append(words, word)
		}
	}
	return words
}

func aiRead(clause string) (aiReading, bool) {
	at := aiNumber.FindStringIndex(clause)
	if at == nil {
		return aiReading{}, false
	}
	read := aiReading{words: aiSaidWords(clause[:at[0]]), rest: aiUnit.ReplaceAllString(strings.TrimSpace(clause[at[1]:]), "")}
	// "Score : 12" is written "Score de 12" by the chat backend, and "FEVG : 30 %" "FEVG à 30 %".
	if last := len(read.words) - 1; last > 0 && (read.words[last] == "de" || read.words[last] == "à") {
		read.words = read.words[:last]
	}
	for number := range aiNumbers(clause[at[0]:at[1]]) {
		read.number = number
	}
	return read, len(read.words) > 0
}

// says reports whether a clause of the text gives this value under this name: the same number with nothing after it that
// changes it ("23 or more"), and no word that the name does not have. A word of the name that the clause leaves out is in the
// clause before: "SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6)."
func (value aiReading) says(text string) bool {
	before := []string{}
	for _, clause := range aiClauses(text) {
		read, some := aiRead(clause)
		after, same := strings.CutPrefix(read.rest, value.rest)
		if some && same && read.number == value.number && (after == "" || strings.HasPrefix(strings.TrimSpace(after), "(")) &&
			!slices.ContainsFunc(read.words, func(word string) bool { return !slices.Contains(value.words, word) }) &&
			!slices.ContainsFunc(value.words, func(word string) bool {
				return !slices.Contains(read.words, word) && !slices.Contains(before, word)
			}) {
			return true
		}
		before = aiSaidWords(clause)
	}
	return false
}

// AISaid reports whether the text gives the value of a result that it is not written from: the line of another result of
// the same run gives it too, as the class of a SYNTAX score gives the score. In doubt it does not.
func AISaid(text string, fact AIFact, used []AIFact, language string) bool {
	clauses := aiClauses(AIPhrase(inLanguage(fact.Phrase.Filled(), language)))
	value, some := aiRead(clauses[0])
	if len(clauses) != 1 || !some || fact.Source.JobID == "" || !value.says(text) {
		return false
	}
	return slices.ContainsFunc(used, func(other AIFact) bool {
		return other.Source.JobID == fact.Source.JobID && other.Source.ModelName == fact.Source.ModelName &&
			value.says(inLanguage(other.Phrase.Filled(), language))
	})
}
