package entity

import (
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
