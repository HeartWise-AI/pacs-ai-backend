package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxAITextLength is the longest text of an AI field: the limit of the chat backend for
// what the model writes (MAX_CHARS there), and what code adds or writes by rule after it.
const MaxAITextLength = 4000

// Why a text of the chat backend is not shown.
const (
	AITextEmpty       = "text_empty"
	AITextTooLong     = "text_too_long"
	AITextFormat      = "text_format"
	AITextIdentifier  = "text_identifier"
	AITextNumber      = "text_number_not_in_results"
	AITextUnknownFact = "text_unknown_fact"
)

// AIUnprinted reports whether the text holds a character that is not printed: a control,
// a format character (zero-width, direction, soft hyphen), a line or paragraph separator,
// a private-use character, a surrogate or a code that no character has. The chat backend refuses a request that has one.
func AIUnprinted(text string) bool {
	if !utf8.ValidString(text) {
		return true
	}
	for _, r := range text {
		if unicode.IsControl(r) || !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs) {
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
	return count
}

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

// CheckAIText is the second look at a text of the chat backend, whoever wrote it there.
// The chat backend checks what the text says; this is what can be checked again without
// its rules: a text on one line of plain prose, no identifier, no number that is not in
// a result the text says it uses (a count of vessels, 0 to 3, apart), and only results that were sent. It
// returns the code of what is wrong, "" when nothing is.
func CheckAIText(text string, used []string, sent map[string]AIFact, language string, missing []string) string {
	switch {
	case strings.TrimSpace(text) == "":
		return AITextEmpty
	case utf8.RuneCountInString(text) > MaxAITextLength:
		return AITextTooLong
	case AIUnprinted(text) || strings.ContainsAny(text, "<>{}[]*_`#|\\") && aiMarkup(text, sent, language, missing):
		return AITextFormat
	case aiHoldsIdentifier(text):
		return AITextIdentifier
	}
	seen := map[string]bool{}
	for _, id := range used {
		if _, known := sent[id]; !known || seen[id] {
			return AITextUnknownFact
		}
		seen[id] = true
	}
	if len(used) == 0 {
		return AITextUnknownFact
	}
	allowed := map[string]bool{}
	keep := func(text string) {
		for number := range aiNumbers(text) {
			allowed[number] = true
		}
	}
	for _, id := range used {
		fact := sent[id]
		keep(inLanguage(fact.Phrase.Filled(), language))
		if fact.Vessel != "" || fact.Count != nil {
			for _, number := range []string{"0", "1", "2", "3"} {
				allowed[number] = true
			}
		}
		for _, segment := range fact.Segments {
			if segment.Percent != nil {
				allowed[strconv.Itoa(*segment.Percent)] = true
			}
		}
	}
	for _, label := range missing {
		keep(label)
	}
	for number := range aiNumbers(text) {
		if !allowed[number] {
			return AITextNumber
		}
	}
	return ""
}

var aiTag = regexp.MustCompile(`<\s*[\p{L}/!?]`)

// aiMarkup reports whether the text holds a sign of markup that no line of the results and no
// name of a missing one has. "<" and ">" compare a value, unless they open a tag.
func aiMarkup(text string, sent map[string]AIFact, language string, missing []string) bool {
	if aiTag.MatchString(text) {
		return true
	}
	for _, r := range "{}[]*_`#|\\" {
		if !strings.ContainsRune(text, r) {
			continue
		}
		printed := false
		for _, fact := range sent {
			printed = printed || strings.ContainsRune(inLanguage(fact.Phrase.Filled(), language), r)
		}
		for _, label := range missing {
			printed = printed || strings.ContainsRune(label, r)
		}
		if !printed {
			return true
		}
	}
	return false
}

func inLanguage(text Text, language string) string {
	if language == "en" {
		return text.EN
	}
	return text.FR
}

// AIBasis names what an AI text is written from: the exam, the version of the template, the field
// as its author stored it, and for each element the field reads in this report the line
// it renders in both languages and the run that line comes from. A text is current only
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
		basis.Missing = append(basis.Missing, omitted.Element)
	}
	sort.Strings(basis.Missing)
	encoded, _ := json.Marshal(basis)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:16])
}
