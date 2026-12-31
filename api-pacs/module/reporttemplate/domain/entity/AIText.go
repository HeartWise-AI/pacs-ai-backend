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

// The class and the total of the SYNTAX score are two results of one run, and the line of the class gives the total too.
const (
	aiSyntaxClass = "deepcoro-syntax.band"
	aiSyntaxTotal = "deepcoro-syntax.score"
)

// The line of the total, which ends with the screening call of its run when that is positive; the sentence of the class that says
// the same call; and the sentence that gives the total after it: the words of the model, and "Score estimé de 29,3" and "Estimated
// score 29.3" as the chat backend writes them. Any other word makes it another value.
var (
	aiTotalLine = map[string]*regexp.Regexp{
		"fr": regexp.MustCompile(`^Score SYNTAX estimé : ~?(\d+(?:,\d+)?) points(?: ; dépistage : (23|33) ou plus)?$`),
		"en": regexp.MustCompile(`^Estimated SYNTAX score: ~?(\d+(?:\.\d+)?) points(?:; screening: (23|33) or more)?$`),
	}
	aiClassSentence = map[string]map[string]string{
		"fr": {"": "Score SYNTAX inférieur à 23", "23": "Score SYNTAX de 23 ou plus", "33": "Score SYNTAX de 33 ou plus"},
		"en": {"": "SYNTAX score under 23", "23": "SYNTAX score 23 or more", "33": "SYNTAX score 33 or more"},
	}
	aiTotalSentence = map[string]*regexp.Regexp{
		"fr": regexp.MustCompile(`^Score estimé(?: :| de) ~?(\d+(?:,\d+)?)(?: points)?(?: \(gauche \d+(?:,\d+)? \+ droite \d+(?:,\d+)?\))?$`),
		"en": regexp.MustCompile(`^Estimated score(?::| of|) ~?(\d+(?:\.\d+)?)(?: points)?(?: \(left \d+(?:\.\d+)? \+ right \d+(?:\.\d+)?\))?$`),
	}
)

// aiValue is the value of a number that the patterns above found: 0 is 0,0, and 29 is 29,0 but not 29,3.
func aiValue(number string) float64 {
	value, _ := strconv.ParseFloat(strings.ReplaceAll(number, ",", "."), 64)
	return value
}

func aiSentences(text string) []string {
	return strings.Split(strings.TrimSuffix(strings.Join(strings.Fields(aiPlain(text)), " "), "."), ". ")
}

// AISaid reports whether the text gives the value of a result that it is not written from. Only the total SYNTAX score can be:
// the text is written from the class of the same run, and the sentence right after the one of the class gives the same value.
// Both lines and the text say the same class.
func AISaid(text string, fact AIFact, used []AIFact, language string) bool {
	line, sentence := aiTotalLine[language], aiTotalSentence[language]
	if line == nil || fact.Source.Element != aiSyntaxTotal || fact.Source.JobID == "" {
		return false
	}
	total := line.FindStringSubmatch(strings.Join(aiSentences(inLanguage(fact.Phrase.Filled(), language)), ". "))
	if total == nil {
		return false
	}
	said, words := aiSentences(text), aiClassSentence[language][total[2]]
	return slices.ContainsFunc(used, func(class AIFact) bool {
		if class.Source.Element != aiSyntaxClass || class.Source.JobID != fact.Source.JobID || class.Source.ModelName != fact.Source.ModelName {
			return false
		}
		if aiSentences(inLanguage(class.Phrase.Filled(), language))[0] != words {
			return false
		}
		for at := 1; at < len(said); at++ {
			if given := sentence.FindStringSubmatch(said[at]); said[at-1] == words && given != nil && aiValue(given[1]) == aiValue(total[1]) {
				return true
			}
		}
		return false
	})
}
