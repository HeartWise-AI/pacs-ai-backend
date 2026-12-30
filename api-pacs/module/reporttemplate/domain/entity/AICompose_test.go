package entity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

// The value cardio-agent pins too (backend/tests/unit/test_template_ai_fields.py,
// CONTRACT_DIGEST): the three lists of both languages are the same in both repositories.
const aiContractDigest = "3b597b1739ad607580df33febfd4db58d2cd733faceb27e146cf3dc4d8cedaf0"

func TestTheListsAreTheOnesTheChatBackendChecksWith(t *testing.T) {
	require.Equal(t, aiContractDigest, AIContractDigest())
}

func fact(id string) AIPart    { return AIPart{"fact": id} }
func words(text string) AIPart { return AIPart{"text": text} }

var (
	echoEN = map[string]string{"F1": "RV systolic function: abnormal.", "F2": "LAD FFR: 0.76.", "F3": "No occlusion flagged.", "F4": "aVR ST elevation: present."}
	coroFR = map[string]string{"F1": "Maladie coronarienne de 3 vaisseaux.", "F2": "IVA : proximale sévère ~80 %.", "F3": "Score SYNTAX estimé : élevé (≥ 33).",
		"F4": "Cx : sans sténose significative."}
)

func TestAFieldIsWrittenHereFromTheFactsAndTheListedWords(t *testing.T) {
	text, used, reason := ComposeAIField([][]AIPart{{words("conclusion:"), fact("F1"), words(" ET "), fact("F3")}, {fact("F2")}, {fact("F4")}}, coroFR, "fr", nil)
	require.Empty(t, reason)
	require.Equal(t, "Conclusion : Maladie coronarienne de 3 vaisseaux et Score SYNTAX estimé : élevé (≥ 33). IVA : proximale sévère ~80 %. Cx : sans sténose significative.", text)
	require.Equal(t, []string{"F1", "F3", "F2", "F4"}, used)
	text, _, reason = ComposeAIField([][]AIPart{{words("Overall, "), fact("F1"), words(";"), fact("F2"), words(", and "), fact("F4")}, {fact("F3")}}, echoEN, "en", []string{"F3"})
	require.Empty(t, reason)
	require.Equal(t, "Overall, RV systolic function: abnormal; LAD FFR: 0.76, and aVR ST elevation: present. No occlusion flagged.", text)
	// A fact is never changed, not even its first letter.
	text, _, reason = ComposeAIField([][]AIPart{{fact("F4")}}, echoEN, "en", nil)
	require.Empty(t, reason)
	require.Equal(t, "aVR ST elevation: present.", text)
}

// What the first check let through (it looked for the facts in the text and at nothing
// between them): each is refused here whatever the chat backend answered.
func TestAnythingBesideAFactAndAListedWordInItsPlaceIsRefused(t *testing.T) {
	for name, test := range map[string]struct {
		sentences [][]AIPart
		facts     map[string]string
		language  string
		reason    string
	}{
		"a negation before a fact":       {[][]AIPart{{words("No "), fact("F1")}}, echoEN, "en", AITextNotAllowedHere},
		"a negation before, in French":   {[][]AIPart{{words("Pas de "), fact("F1")}}, coroFR, "fr", AITextNotAllowedHere},
		"a negation between facts":       {[][]AIPart{{fact("F1"), words(" without "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"a negation after the last fact": {[][]AIPart{{fact("F1"), words(" is excluded")}}, echoEN, "en", AITextNotAllowedHere},
		"a suffix after a fact":          {[][]AIPart{{fact("F2"), words("5")}}, echoEN, "en", AIFreeText},
		"a digit between facts":          {[][]AIPart{{fact("F1"), words(" and 2 "), fact("F2")}}, echoEN, "en", AIFreeText},
		"markup":                         {[][]AIPart{{words("<b>Overall</b>: "), fact("F1")}}, echoEN, "en", AIFreeText},
		"a script":                       {[][]AIPart{{fact("F1"), words("<script>"), fact("F2")}}, echoEN, "en", AIFreeText},
		"a direction mark":               {[][]AIPart{{fact("F1"), words(" and\u202e "), fact("F2")}}, echoEN, "en", AIFreeText},
		"a zero-width space":             {[][]AIPart{{fact("F1"), words(" a\u200bnd "), fact("F2")}}, echoEN, "en", AIFreeText},
		"a line break and advice":        {[][]AIPart{{fact("F1"), words("\nRecommend CABG"), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"a word of the other language":   {[][]AIPart{{fact("F1"), words(" et "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"an association":                 {[][]AIPart{{fact("F1"), words(" with "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"a colon after a negative fact":  {[][]AIPart{{fact("F3"), words(": "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"a negative fact with another":   {[][]AIPart{{fact("F3"), words(" and "), fact("F2")}}, echoEN, "en", AINegativeNotAlone},
		"a negative fact, in French":     {[][]AIPart{{fact("F1"), words(", "), fact("F4")}}, coroFR, "fr", AINegativeNotAlone},
		"an opener in the middle":        {[][]AIPart{{fact("F1"), words(", in conclusion: "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"an opener in a later sentence":  {[][]AIPart{{fact("F1")}, {words("Overall: "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"a link at the start":            {[][]AIPart{{words("and "), fact("F1")}}, echoEN, "en", AITextNotAllowedHere},
		"marks stacked":                  {[][]AIPart{{words(":::;;;,,, and overall: "), fact("F1")}}, echoEN, "en", AITextNotAllowedHere},
		"a word twice":                   {[][]AIPart{{fact("F1"), words(" and and "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"two text parts":                 {[][]AIPart{{fact("F1"), words(", "), words("and "), fact("F2")}}, echoEN, "en", AITextNotAllowedHere},
		"text after the last fact":       {[][]AIPart{{fact("F1"), words(" and ")}}, echoEN, "en", AITextAfterLastFact},
		"no fact":                        {[][]AIPart{{words("Overall")}}, echoEN, "en", AISentenceWithout},
		"facts side by side":             {[][]AIPart{{fact("F1"), fact("F2")}}, echoEN, "en", AIFactsNotSeparated},
		"a fact never sent":              {[][]AIPart{{fact("F9")}}, echoEN, "en", AIUnknownFact},
		"a fact that is not a number":    {[][]AIPart{{fact("F1 ")}}, echoEN, "en", AIUnknownFact},
		"a fact twice":                   {[][]AIPart{{fact("F1")}, {fact("F1")}}, echoEN, "en", AIFactRepeated},
		"a part with two keys":           {[][]AIPart{{{"fact": "F1", "text": " and "}}}, echoEN, "en", AIMalformed},
		"a part of another kind":         {[][]AIPart{{{"value": "80 %"}}}, echoEN, "en", AIMalformed},
		"an empty sentence":              {[][]AIPart{{}}, echoEN, "en", AIMalformed},
		"nothing":                        {nil, echoEN, "en", AIEmpty},
		"another language":               {[][]AIPart{{fact("F1")}}, echoEN, "de", AIMalformed},
		"a fact of full stops":           {[][]AIPart{{fact("F1")}}, map[string]string{"F1": " . . "}, "en", AIUnknownFact},
	} {
		text, used, reason := ComposeAIField(test.sentences, test.facts, test.language, nil)
		require.Equal(t, test.reason, reason, name)
		require.Empty(t, text, name)
		require.Empty(t, used, name)
	}
	thirteen := [][]AIPart{}
	for range MaxAISentences + 1 {
		thirteen = append(thirteen, []AIPart{fact("F1")})
	}
	_, _, reason := ComposeAIField(thirteen, echoEN, "en", nil)
	require.Equal(t, AITooLong, reason)
}

func TestARequiredFactMayNotBeLeftOut(t *testing.T) {
	one := [][]AIPart{{words("Overall: "), fact("F3")}}
	_, _, reason := ComposeAIField(one, echoEN, "en", []string{"F1", "F2", "F3"})
	require.Equal(t, AIRequiredMissing, reason)
	text, _, reason := ComposeAIField(one, echoEN, "en", []string{"F3"})
	require.Empty(t, reason)
	require.Equal(t, "Overall: No occlusion flagged.", text)
	// Every fact a field may be sent fits in one answer.
	facts, sentences, required := map[string]string{}, [][]AIPart{}, []string{}
	for index := 1; index <= MaxAIInputs; index++ {
		id := "F" + string(rune('0'+index/10)) + string(rune('0'+index%10))
		if index < 10 {
			id = "F" + string(rune('0'+index))
		}
		facts[id] = "Finding " + strings.Repeat("x", index) + ": present."
		required = append(required, id)
		if (index-1)%10 == 0 {
			sentences = append(sentences, []AIPart{})
		}
		last := len(sentences) - 1
		if len(sentences[last]) > 0 {
			sentences[last] = append(sentences[last], words(", "))
		}
		sentences[last] = append(sentences[last], fact(id))
	}
	_, used, reason := ComposeAIField(sentences, facts, "en", required)
	require.Empty(t, reason)
	require.Len(t, used, MaxAIInputs)
}

func TestAFactThatDeniesSomethingIsKnownByItsWords(t *testing.T) {
	for phrase, denies := range map[string]bool{"No occlusion flagged.": true, "Pericardial effusion: absent.": true, "RCA: without stenosis.": true,
		"Northern wall: note.": false, "RV systolic function: abnormal.": false} {
		require.Equal(t, denies, AINegative(phrase, "en"), phrase)
	}
	for phrase, denies := range map[string]bool{"Aucune occlusion signalée.": true, "IVA : sans sténose significative.": true, "FA à 5 ans : peu probable.": true,
		"Passage en rythme sinusal : présent.": false, "Sténose aortique : modérée.": false} {
		require.Equal(t, denies, AINegative(phrase, "fr"), phrase)
	}
}

func TestTheBasisOfATextChangesWithWhatItIsWrittenFrom(t *testing.T) {
	field := AIField{ID: "conclusion", Label: Text{FR: "Conclusion", EN: "Conclusion"}, Prompt: "Conclusion", Inputs: []string{"lvef"}}
	fact := AIFact{Element: "lvef", Phrase: Text{FR: "FEVG : ~35 %", EN: "LVEF: ~35%"},
		Source: Source{ModelName: "PanEcho", ModelVersion: "1.3.0", JobID: "invented-job-1", CompletedAt: "2026-01-01T10:00:00Z"}}
	basis := AIBasis("template-1", "1.2.3", 3, field, []AIFact{fact}, nil)
	require.Len(t, basis, 32)
	require.Equal(t, basis, AIBasis("template-1", "1.2.3", 3, field, []AIFact{fact}, []Omitted{}))
	change := func(edit func(*AIFact)) AIFact { changed := fact; edit(&changed); return changed }
	prompt := field
	prompt.Prompt = "Résumé"
	for name, other := range map[string]string{
		"another version of the template": AIBasis("template-1", "1.2.3", 4, field, []AIFact{fact}, nil),
		"another exam":                    AIBasis("template-1", "1.2.4", 3, field, []AIFact{fact}, nil),
		"another template":                AIBasis("template-2", "1.2.3", 3, field, []AIFact{fact}, nil),
		"another request":                 AIBasis("template-1", "1.2.3", 3, prompt, []AIFact{fact}, nil),
		"another run":                     AIBasis("template-1", "1.2.3", 3, field, []AIFact{change(func(f *AIFact) { f.Source.JobID = "invented-job-2" })}, nil),
		"a run that ended later":          AIBasis("template-1", "1.2.3", 3, field, []AIFact{change(func(f *AIFact) { f.Source.CompletedAt = "2026-01-01T11:00:00Z" })}, nil),
		"another version of the model":    AIBasis("template-1", "1.2.3", 3, field, []AIFact{change(func(f *AIFact) { f.Source.ModelVersion = "1.3.2" })}, nil),
		"another value":                   AIBasis("template-1", "1.2.3", 3, field, []AIFact{change(func(f *AIFact) { f.Phrase.FR = "FEVG : ~55 %" })}, nil),
		"another value in English":        AIBasis("template-1", "1.2.3", 3, field, []AIFact{change(func(f *AIFact) { f.Phrase.EN = "LVEF: ~55%" })}, nil),
		"a result that is gone":           AIBasis("template-1", "1.2.3", 3, field, nil, []Omitted{{Element: "lvef"}}),
		"one result more":                 AIBasis("template-1", "1.2.3", 3, field, []AIFact{fact, change(func(f *AIFact) { f.Element = "syntax_band" })}, nil),
	} {
		require.NotEqual(t, basis, other, name)
	}
}

// The third review: an accent written as two characters is the same letter.
func TestAnAccentWrittenAsTwoCharactersIsTheSameLetter(t *testing.T) {
	facts := map[string]string{"F1": "FEVG : ~35 %", "F2": "FA a\u0300 5 ans : e\u0301lev\u00e9e"}
	text, _, reason := ComposeAIField([][]AIPart{{{"text": "En re\u0301sume\u0301 : "}, {"fact": "F1"}}}, facts, "fr", nil)
	require.Empty(t, reason)
	require.Equal(t, "En résumé : FEVG : ~35 %.", text)
	for _, word := range aiNegations["fr"] {
		require.True(t, AINegative(norm.NFD.String(word), "fr"), word)
	}
}

func TestACharacterThatDoesNotExistIsNotPrinted(t *testing.T) {
	for _, text := range []string{"x\u0378", "x\U000E0080", "x\uFDD0", "x\u200b", "x\ue000", "x\n"} {
		require.True(t, AIUnprinted(text), "%q", text)
	}
	require.False(t, AIUnprinted("FEVG à l'échographie : ~35 % ; Vmax 3,4 m/s (≥ 33) — « sévère »\u00a0! e\u0301 ½ 😀"))
}
