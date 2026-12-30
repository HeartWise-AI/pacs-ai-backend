package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Limits of the structure of an AI field: those of the chat backend. A field can hold
// every fact it may be sent.
const (
	MaxAISentences       = 12
	MaxAIFactsInSentence = 12
)

// Why a structure is not written: the codes of the chat backend.
const (
	AIMalformed          = "malformed_output"
	AIEmpty              = "empty"
	AITooLong            = "too_long"
	AIUnknownFact        = "unknown_fact"
	AIFactRepeated       = "fact_repeated"
	AIFactsNotSeparated  = "facts_not_separated"
	AISentenceWithout    = "sentence_without_fact"
	AITextAfterLastFact  = "text_after_last_fact"
	AIFreeText           = "free_text_not_allowed"
	AITextNotAllowedHere = "text_not_allowed_here"
	AINegativeNotAlone   = "negative_fact_not_alone"
	AIRequiredMissing    = "required_fact_missing"
)

// AIPart is one part of a sentence as the model answers it: {"fact": "F3"} or
// {"text": " et "}. Exactly one of the two.
type AIPart map[string]string

const aiWords = `\p{L}+(?:'\p{L}+)*(?: \p{L}+(?:'\p{L}+)*)*`

var (
	aiFactID   = regexp.MustCompile(`^F[1-9][0-9]?$`)
	aiLeftover = regexp.MustCompile(`\p{L}+(?:'\p{L}+)*|[,;:]`)
	aiOpener   = regexp.MustCompile(`^(` + aiWords + `) ?([,:])?$`)
	aiLink     = regexp.MustCompile(`^([,;])? ?(` + aiWords + `)?$`)
	aiLetters  = regexp.MustCompile(`\p{L}+`)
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

// aiFolded is a text part in lower case on one line, or false when it holds anything but
// letters, apostrophes between letters, spaces and , ; :
func aiFolded(text string) (string, bool) {
	folded := strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(norm.NFC.String(text), "\u2019", "'"))), " ")
	if strings.TrimSpace(aiLeftover.ReplaceAllString(folded, " ")) != "" {
		return "", false
	}
	return folded, true
}

// aiOpenerText is the start of the field as written: "Conclusion : " in French,
// "Conclusion: " in English.
func aiOpenerText(text, language string) (string, string) {
	folded, ok := aiFolded(text)
	if !ok {
		return "", AIFreeText
	}
	found := aiOpener.FindStringSubmatch(folded)
	if found == nil || !aiListed(aiOpeners[language], found[1]) {
		return "", AITextNotAllowedHere
	}
	after := " "
	switch found[2] {
	case ",":
		after = ", "
	case ":":
		if after = ": "; language == "fr" {
			after = " : "
		}
	}
	first, size := utf8.DecodeRuneInString(found[1])
	return string(unicode.ToUpper(first)) + found[1][size:] + after, ""
}

// aiLinkText is what stands between two facts as written: ", ", " ; ", " et ", ", et ".
func aiLinkText(text, language string) (string, string) {
	folded, ok := aiFolded(text)
	if !ok {
		return "", AIFreeText
	}
	found := aiLink.FindStringSubmatch(folded)
	if found == nil || folded == "" || (found[2] != "" && !aiListed(aiLinks[language], found[2])) {
		return "", AITextNotAllowedHere
	}
	before := " "
	switch found[1] {
	case ",":
		before = ", "
	case ";":
		if before = "; "; language == "fr" {
			before = " ; "
		}
	}
	if found[2] != "" {
		return before + found[2] + " ", ""
	}
	return before, ""
}

// AINegative reports whether a fact denies something: it then stands alone in its sentence.
func AINegative(phrase, language string) bool {
	for _, word := range aiLetters.FindAllString(strings.ToLower(norm.NFC.String(phrase)), -1) {
		if aiListed(aiNegations[language], word) {
			return true
		}
	}
	return false
}

// AIPhrase is a fact as it stands in a sentence: on one line, without its final full stop.
func AIPhrase(fact string) string {
	return strings.TrimRight(strings.Join(strings.Fields(fact), " "), ". ")
}

// ComposeAIField writes the text of an AI field from the structure the model answered and
// the facts that were sent (number -> line). It is the check of the chat backend, made
// again here, and the only writer of the text: a fact is put in whole, as it was sent; a
// text part is one opener before the first fact of the field, or one link between two
// facts; a fact that denies something is alone in its sentence; no required fact is
// left out. It returns the text and the facts in it, in order, or the code of the rule
// that was broken.
func ComposeAIField(sentences [][]AIPart, facts map[string]string, language string, required []string) (text string, used []string, reason string) {
	if language != "fr" && language != "en" {
		return "", nil, AIMalformed
	}
	if len(sentences) == 0 {
		return "", nil, AIEmpty
	}
	if len(sentences) > MaxAISentences {
		return "", nil, AITooLong
	}
	seen := map[string]bool{}
	written := []string{}
	for number, sentence := range sentences {
		if len(sentence) == 0 {
			return "", nil, AIMalformed
		}
		if len(sentence) > 2*MaxAIFactsInSentence {
			return "", nil, AITooLong
		}
		line, here, before, waiting := "", []string{}, "", false
		for place, part := range sentence {
			if len(part) != 1 {
				return "", nil, AIMalformed
			}
			if id, isFact := part["fact"]; isFact {
				phrase, known := facts[id]
				if !aiFactID.MatchString(id) || !known || AIPhrase(phrase) == "" {
					return "", nil, AIUnknownFact
				}
				if seen[id] {
					return "", nil, AIFactRepeated
				}
				if len(here) > 0 && !waiting {
					return "", nil, AIFactsNotSeparated
				}
				seen[id] = true
				used, here = append(used, id), append(here, id)
				line += before + AIPhrase(phrase)
				before, waiting = "", false
				continue
			}
			words, isText := part["text"]
			if !isText {
				return "", nil, AIMalformed
			}
			if waiting {
				return "", nil, AITextNotAllowedHere
			}
			var why string
			if place == 0 {
				before, why = aiOpenerText(words, language)
			} else {
				before, why = aiLinkText(words, language)
			}
			if why != "" {
				return "", nil, why
			}
			if place == 0 && number > 0 {
				// Only the field as a whole is framed.
				return "", nil, AITextNotAllowedHere
			}
			waiting = true
		}
		if len(here) == 0 {
			return "", nil, AISentenceWithout
		}
		if waiting {
			return "", nil, AITextAfterLastFact
		}
		if len(here) > 1 {
			for _, id := range here {
				if AINegative(facts[id], language) {
					return "", nil, AINegativeNotAlone
				}
			}
		}
		written = append(written, line+".")
	}
	for _, id := range required {
		if !seen[id] {
			return "", nil, AIRequiredMissing
		}
	}
	return strings.Join(written, " "), used, ""
}

// AIBasis names what an AI text is written from: the exam, the version of the template, the field
// as its author stored it, and for each element the field reads in this report the line
// it renders in both languages and the run that line comes from. A text is current only
// for the basis it was written from: another run, another result, another version of the
// template or another shown section is another basis.
func AIBasis(templateID, studyInstanceUID string, version int, field AIField, facts []AIFact, missing []Omitted) string {
	type line struct {
		Element, FR, EN, Model, ModelVersion, Job, CompletedAt string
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
			fact.Source.JobID, fact.Source.CompletedAt})
	}
	for _, omitted := range missing {
		basis.Missing = append(basis.Missing, omitted.Element)
	}
	sort.Strings(basis.Missing)
	encoded, _ := json.Marshal(basis)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:16])
}
