package entity

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
		"a provisional result":            AIBasis("template-1", "1.2.3", 3, field, []AIFact{change(func(f *AIFact) { f.Provisional = true })}, nil),
		"a result that is gone":           AIBasis("template-1", "1.2.3", 3, field, nil, []Omitted{{Element: "lvef"}}),
		"one result more":                 AIBasis("template-1", "1.2.3", 3, field, []AIFact{fact, change(func(f *AIFact) { f.Element = "syntax_band" })}, nil),
	} {
		require.NotEqual(t, basis, other, name)
	}
}

func TestACharacterThatDoesNotExistIsNotPrinted(t *testing.T) {
	for _, text := range []string{"x\u0378", "x\U000E0080", "x\uFDD0", "x\u200b", "x\ue000", "x\n"} {
		require.True(t, AIUnprinted(text), "%q", text)
	}
	require.False(t, AIUnprinted("FEVG à l'échographie : ~35 % ; Vmax 3,4 m/s (≥ 33) — « sévère »\u00a0! e\u0301 ½ 😀"))
}

func TestTheTotalSyntaxScoreAfterItsClassIsInTheText(t *testing.T) {
	line := func(element, job, fr, en string) AIFact {
		return AIFact{Source: Source{Element: element, ModelName: "DeepCORO-SYNTAX", JobID: job}, Phrase: Text{FR: fr, EN: en}}
	}
	const class, total = "deepcoro-syntax.band", "deepcoro-syntax.score"
	band := line(class, "j1", "Score SYNTAX de 23 ou plus. Score estimé : 29,3 (gauche 19,7 + droite 9,6)", "SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6)")
	score := line(total, "j1", "Score SYNTAX estimé : ~29,3 points ; dépistage : 23 ou plus", "Estimated SYNTAX score: ~29.3 points; screening: 23 or more")
	const fr = "Atteinte sévère de l'IVA. Score SYNTAX de 23 ou plus. Score estimé de 29,3 (gauche 19,7 + droite 9,6)."
	const en = "Severe disease of the LAD. SYNTAX score 23 or more. Estimated score 29.3 (left 19.7 + right 9.6)."

	for text, language := range map[string]string{
		fr: "fr", en: "en",
		fr + " Dominance droite.": "fr",
		"Score SYNTAX de 23 ou plus. Score estimé\u00a0: 29,3 (gauche 19,7 + droite 9,6).":  "fr",
		"Score SYNTAX de 23 ou plus. Score estimé de ~29,3 points.":                         "fr",
		"SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6).":           "en",
		"SYNTAX score 23 or more. Estimated score of ~29.3 points (left 19.7 + right 9.6).": "en",
	} {
		require.True(t, AISaid(text, score, []AIFact{band}, language), text)
	}

	for name, other := range map[string]AIFact{
		"more than":              line(total, "j1", "Score SYNTAX estimé : plus de 29,3 points", "Estimated SYNTAX score: more than 29.3 points"),
		"under":                  line(total, "j1", "Score SYNTAX estimé : inférieur à 29,3 points", "Estimated SYNTAX score: under 29.3 points"),
		"at least":               line(total, "j1", "Score SYNTAX estimé : au moins 29,3 points", "Estimated SYNTAX score: at least 29.3 points"),
		"one side":               line(total, "j1", "Score SYNTAX estimé, gauche : ~29,3 points", "Estimated SYNTAX score, left: ~29.3 points"),
		"another value":          line(total, "j1", "Score SYNTAX estimé : ~29,4 points", "Estimated SYNTAX score: ~29.4 points"),
		"a part of the number":   line(total, "j1", "Score SYNTAX estimé : ~29 points", "Estimated SYNTAX score: ~29 points"),
		"the limit of the class": line(total, "j1", "Score SYNTAX estimé : ~23 points", "Estimated SYNTAX score: ~23 points"),
		"another class":          line(total, "j1", "Score SYNTAX estimé : ~29,3 points ; dépistage : 33 ou plus", "Estimated SYNTAX score: ~29.3 points; screening: 33 or more"),
		"no class":               line(total, "j1", "Score SYNTAX estimé : ~29,3 points", "Estimated SYNTAX score: ~29.3 points"),
		"an unknown class":       line(total, "j1", "Score SYNTAX estimé : ~29,3 points ; dépistage : 28 ou plus", "Estimated SYNTAX score: ~29.3 points; screening: 28 or more"),
		"a remark on the class":  line(total, "j1", "Score SYNTAX estimé : ~29,3 points ; dépistage : 23 ou plus (à refaire)", "Estimated SYNTAX score: ~29.3 points; screening: 23 or more (to repeat)"),
		"another unit":           line(total, "j1", "Score SYNTAX estimé : 29,3 %", "Estimated SYNTAX score: 29.3%"),
		"the score of a side":    line("deepcoro-syntax.territory-left", "j1", score.Phrase.FR, score.Phrase.EN),
		"another run":            line(total, "j2", score.Phrase.FR, score.Phrase.EN),
		"no run":                 line(total, "", score.Phrase.FR, score.Phrase.EN),
	} {
		require.False(t, AISaid(fr, other, []AIFact{band}, "fr"), name)
		require.False(t, AISaid(en, other, []AIFact{band}, "en"), name)
	}

	for text, language := range map[string]string{
		"Score SYNTAX de 23 ou plus. Score estimé de 29,3 (gauche 19,7 + droite 9,6) ou plus.": "fr",
		"Score SYNTAX de 23 ou plus. Score estimé de 29,3 (gauche seulement).":                 "fr",
		"Score SYNTAX de 23 ou plus. Score estimé de 29,3 ou plus.":                            "fr",
		"Score SYNTAX de 23 ou plus. Score estimé de 28,3 (gauche 19,7 + droite 9,6).":         "fr",
		"Score SYNTAX de 23 ou plus. Score non estimé : 29,3.":                                 "fr",
		"Score SYNTAX de 23 ou plus. Dominance droite. Score estimé de 29,3.":                  "fr",
		"Score SYNTAX inférieur à 23. Score estimé de 29,3.":                                   "fr",
		"Pas de score SYNTAX de 23 ou plus. Score estimé de 29,3.":                             "fr",
		"Score estimé de 29,3 (gauche 19,7 + droite 9,6).":                                     "fr",
		"FEVG de 29,3 %.": "fr",
		"":                "fr",
		"SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6) or more.":     "en",
		"SYNTAX score 23 or more. Estimated score: 29.3 (at least).":                          "en",
		"SYNTAX score 23 or more. Estimated score: 29.3 (left only).":                         "en",
		"SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6) %.":           "en",
		"SYNTAX score 23 or more. Estimated score: 29.3 (%).":                                 "en",
		"SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6), to repeat.":  "en",
		"SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6) (left only).": "en",
		"SYNTAX score 23 or more, not confirmed. Estimated score: 29.3.":                      "en",
	} {
		require.False(t, AISaid(text, score, []AIFact{band}, language), text)
	}

	// The other inputs of the review of 2026-12-30.
	under := line(class, "j1", "Score SYNTAX inférieur à 23. Score estimé : 12,4 (gauche 8,0 + droite 4,4)", "SYNTAX score under 23. Estimated score: 12.4 (left 8.0 + right 4.4)")
	bound := line(total, "j1", "Score SYNTAX estimé : inférieur à 12,4 points", "Estimated SYNTAX score: under 12.4 points")
	require.False(t, AISaid(under.Phrase.FR+".", bound, []AIFact{under}, "fr"))
	require.False(t, AISaid(under.Phrase.EN+".", bound, []AIFact{under}, "en"))
	sum := line(class, "j1", "Score SYNTAX (gauche + droite) de 23 ou plus. Score estimé : 29,3", "SYNTAX score (left + right) 23 or more. Estimated score: 29.3")
	for _, side := range []AIFact{
		line(total, "j1", "Score SYNTAX estimé, gauche : ~29,3 points", "Estimated SYNTAX score, left: ~29.3 points"),
		line(total, "j1", "Score SYNTAX estimé, droite : ~29,3 points", "Estimated SYNTAX score, right: ~29.3 points"),
	} {
		require.False(t, AISaid(sum.Phrase.FR+".", side, []AIFact{sum}, "fr"))
		require.False(t, AISaid(sum.Phrase.EN+".", side, []AIFact{sum}, "en"))
	}
	jepa := Source{ModelName: "DeepCORO-JEPA", JobID: "j1"}
	for text, facts := range map[string][2]AIFact{
		"LAD not assessed, LCx abnormal. Predicted FFR: 0.76.": {
			{Source: jepa, Phrase: Text{EN: "Predicted LAD FFR: 0.76"}}, {Source: jepa, Phrase: Text{EN: "LAD physiology abnormal. Predicted FFR: 0.76."}}},
		"Fonction VG — normale. GLS : 18,5 %.": {
			{Source: jepa, Phrase: Text{FR: "GLS : -18,5 %"}}, {Source: jepa, Phrase: Text{FR: "GLS : -18,5 %"}}},
	} {
		require.False(t, AISaid(text, facts[0], facts[1:], "fr"), text)
		require.False(t, AISaid(text, facts[0], facts[1:], "en"), text)
	}

	require.False(t, AISaid(fr, score, nil, "fr"), "the text is not written from the class")
	require.False(t, AISaid(fr, score, []AIFact{line("deepcoro-syntax.rule-out", "j1", band.Phrase.FR, band.Phrase.EN)}, "fr"))
}

// The lines are those of the report elements, and the texts those of the chat backend: none is written by hand.
func TestTheLinesOfTheReportElementsGiveTheTotalSyntaxScore(t *testing.T) {
	var stored struct {
		Cases []struct {
			Name     string
			Elements []Fact
			Text     Text
		}
	}
	raw, err := os.ReadFile("testdata/syntax-total.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &stored))
	// Zero is printed 0,0 in one line and 0 in the other, and up to 6.0.6 a total of 14,0 is printed 14.
	said := map[string]bool{"under 23": true, "23 or more": true, "33 or more": true, "zero": true, "6.0.6, zero": true, "6.0.6, under 23, a whole number": true}
	facts, texts := map[string][]AIFact{}, map[string]Text{}
	for _, one := range stored.Cases {
		written, missing := AIFacts([]string{"syntax_band", "deepcoro-syntax.score"}, one.Elements)
		require.Empty(t, missing, one.Name)
		require.Len(t, written, 2, one.Name)
		facts[one.Name], texts[one.Name] = written, one.Text
		require.Equal(t, said[one.Name], AISaid(one.Text.FR, written[1], written[:1], "fr"), one.Name)
		require.Equal(t, said[one.Name], AISaid(one.Text.EN, written[1], written[:1], "en"), one.Name)
	}
	require.Len(t, facts, 12)
	// The line of another class, or of another total, beside each text.
	for name := range said {
		for other, written := range facts {
			if other == name || strings.HasSuffix(name, "zero") && strings.HasSuffix(other, "zero") {
				continue
			}
			require.False(t, AISaid(texts[name].FR, written[1], facts[name][:1], "fr"), name+" / "+other)
			require.False(t, AISaid(texts[name].EN, written[1], facts[name][:1], "en"), name+" / "+other)
		}
	}
}
