package entity

import (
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

func TestAValueThatAnotherLineOfTheRunGivesIsInTheText(t *testing.T) {
	run := Source{ModelName: "DeepCORO-SYNTAX", JobID: "invented-job"}
	line := func(source Source, fr, en string) AIFact { return AIFact{Source: source, Phrase: Text{FR: fr, EN: en}} }
	band := line(run, "Score SYNTAX de 23 ou plus. Score estimé : 29,3 (gauche 19,7 + droite 9,6)", "SYNTAX score 23 or more. Estimated score: 29.3 (left 19.7 + right 9.6)")
	score := line(run, "Score SYNTAX estimé : ~29,3 points", "Estimated SYNTAX score: ~29.3 points")
	fr := "Atteinte sévère de l'IVA. Score SYNTAX de 23 ou plus. Score estimé de 29,3 (gauche 19,7 + droite 9,6)."
	en := "Severe disease of the LAD. SYNTAX score 23 or more. Estimated score 29.3 (left 19.7 + right 9.6)."
	require.True(t, AISaid(fr, score, []AIFact{band}, "fr"))
	require.True(t, AISaid(en, score, []AIFact{band}, "en"))
	require.True(t, AISaid(strings.ReplaceAll(fr, "29,3", "29,30"), score, []AIFact{band}, "fr"))

	for name, other := range map[string]AIFact{
		"another value":              line(run, "Score SYNTAX estimé : ~29,4 points", "Estimated SYNTAX score: ~29.4 points"),
		"a part of the number":       line(run, "Score SYNTAX estimé : ~29 points", "Estimated SYNTAX score: ~29 points"),
		"the limit of the class":     line(run, "Score SYNTAX estimé : ~23 points", "Estimated SYNTAX score: ~23 points"),
		"the value of one side":      line(run, "Score SYNTAX estimé : ~19,7 points", "Estimated SYNTAX score: ~19.7 points"),
		"at least the value":         line(run, "Score SYNTAX estimé : au moins 29,3", "Estimated SYNTAX score: at least 29.3"),
		"the value of another thing": line(run, "Score SYNTAX estimé, territoire gauche : ~29,3 points", "Estimated SYNTAX score, left territory: ~29.3 points"),
		"another unit":               line(run, "Score SYNTAX estimé : 29,3 %", "Estimated SYNTAX score: 29.3%"),
		"a remark":                   line(run, "Score SYNTAX estimé : 29,3 points, à refaire", "Estimated SYNTAX score: 29.3 points, to repeat"),
		"another name":               line(run, "FEVG : 29,3", "LVEF: 29.3"),
		"no number":                  line(run, "Score SYNTAX estimé : élevé", "Estimated SYNTAX score: high"),
		"another run":                line(Source{ModelName: "DeepCORO-SYNTAX", JobID: "another"}, score.Phrase.FR, score.Phrase.EN),
		"no run":                     line(Source{ModelName: "DeepCORO-SYNTAX"}, score.Phrase.FR, score.Phrase.EN),
	} {
		require.False(t, AISaid(fr, other, []AIFact{band}, "fr"), name)
		require.False(t, AISaid(en, other, []AIFact{band}, "en"), name)
	}
	for _, text := range []string{
		"Score SYNTAX de 23 ou plus. Score estimé de 28,3 (gauche 19,7 + droite 9,6).",
		"Score SYNTAX de 23 ou plus. Score estimé de 29,3 ou plus.",
		"Score SYNTAX de 23 ou plus. Score non estimé : 29,3.",
		"Score SYNTAX de 23 ou plus.",
		"FEVG de 29,3 %.",
		"",
	} {
		require.False(t, AISaid(text, score, []AIFact{band}, "fr"), text)
	}
	require.False(t, AISaid(fr, score, nil, "fr"), "no line in the text gives it")
}
