package entity

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func value(id, fr, en string) Fact {
	return Fact{ID: id, Label: &Text{FR: id, EN: id}, State: ElementAssessed, Origin: "model", Sentence: &Text{FR: fr, EN: en},
		Source: &FactSource{ModelName: "Invented", ModelVersion: "1.0.0", CompletedAt: "2026-12-20T15:04:05Z"}}
}

var ladOnly = []Fact{value("lad", "IVA : IVA proximale sévère ~80 %.", "LAD: prox LAD severe ~80%.")}

func item(id string) Item { return Item{Type: ItemElement, Element: id} }

func oneLine(behaviour string, items ...Item) Content {
	return Content{Sections: []Section{{ID: "s", Title: text("Résultats"), IfNoResult: behaviour, Content: items}},
		Questions: []Question{{ID: "access", Label: text("Voie"), Options: []Option{{ID: "radial", Label: text("radiale")}}}}}
}

// A severe finding must not leave the report because its neighbour on the line has no value.
func TestAMissingValueNeverTakesAFoundOneWithIt(t *testing.T) {
	separated := []Item{item("lad"), said(" ; ", "; "), item("rca")}

	report := oneLine(NoResultOmit, separated...).Render(ladOnly, nil)
	require.Len(t, report.Sections, 1)
	require.Equal(t, "IVA proximale sévère ~80 %", report.Sections[0].Sentences[0].Text.FR, "no separator is left hanging")
	require.Equal(t, "IVA", report.Sections[0].Sentences[0].Label.FR)
	require.Equal(t, SentenceWritten, report.Sections[0].Sentences[0].State)
	require.Len(t, report.Omitted, 1)
	require.Equal(t, "rca", report.Omitted[0].Element)

	three := oneLine(NoResultOmit, item("rca"), said(" ; ", "; "), item("lad"), said(" ; ", "; "), item("cx"), said(" ; ", "; "), item("lad"))
	report = three.Render(ladOnly, nil)
	require.Equal(t, "IVA : IVA proximale sévère ~80 % ; IVA : IVA proximale sévère ~80 %", report.Sections[0].Sentences[0].Text.FR)
	require.Len(t, report.Omitted, 2)

	// With the user's own words around it, a gap would read as a blank value: it is said in its place.
	worded := oneLine(NoResultOmit, said("CD ", "RCA "), item("rca"), said(", et ", ", and "), item("lad"))
	report = worded.Render(ladOnly, nil)
	require.Contains(t, report.Sections[0].Sentences[0].Text.FR, "sévère ~80 %")
	require.Contains(t, report.Sections[0].Sentences[0].Text.FR, "non évalué")

	for _, behaviour := range []string{NoResultNotAssessed, NoResultAsk} {
		line := oneLine(behaviour, separated...).Render(ladOnly, nil).Sections[0].Sentences[0]
		require.Contains(t, line.Text.FR, "sévère ~80 %", behaviour)
		require.Contains(t, line.Text.FR, "non évalué", behaviour)
		require.Equal(t, SentenceWritten, line.State, "a line with a finding does not look like a missing one")
	}
}

func TestALineIsLeftOutOnlyWhenNothingOnItHasAValue(t *testing.T) {
	report := oneLine(NoResultOmit, said("CD ", "RCA "), item("rca"), said(", Cx ", ", LCx "), item("cx")).Render(ladOnly, nil)
	require.Empty(t, report.Sections)
	require.Len(t, report.Omitted, 2)

	asked := Item{Type: ItemQuestion, Question: "access"}
	report = oneLine(NoResultOmit, item("lad"), said(" ; ", "; "), asked).Render(ladOnly, map[string]Answer{"access": {Skipped: true}})
	require.Contains(t, report.Sections[0].Sentences[0].Text.FR, "sévère ~80 %")
	require.Equal(t, "access", report.Omitted[0].Element)
	require.Equal(t, "non précisé", report.Omitted[0].Reason.FR)
}

func TestASkippedQuestionIsNotAnOpenOne(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	open := template.Content.Render(facts(t, "single-lad"), map[string]Answer{"access": {Option: "right-radial"}})
	require.Equal(t, "Coronarographie par voie radiale droite, à préciser", open.Sections[0].Sentences[0].Text.FR)
	require.Equal(t, SentenceToComplete, open.Sections[0].Sentences[0].State)
	skipped := template.Content.Render(facts(t, "single-lad"), map[string]Answer{"access": {Option: "right-radial"},
		"complication": {Skipped: true}, "treatment": {Skipped: true}, "antithrombotic": {Skipped: true}})
	require.Equal(t, Text{FR: "Coronarographie par voie radiale droite, complication non précisée",
		EN: "Coronary angiography, right radial, complication not specified"}, skipped.Sections[0].Sentences[0].Text)
	for _, section := range skipped.Sections {
		for _, sentence := range section.Sentences {
			require.NotEqual(t, SentenceToComplete, sentence.State, sentence.Text.FR)
			require.NotContains(t, sentence.Text.FR, "à préciser")
		}
	}
	require.Equal(t, "not_specified", skipped.Sections[3].Sentences[0].State)
	// Alone on its line, it says what was not specified.
	require.Equal(t, "Recommandation", skipped.Sections[3].Sentences[0].Label.FR)
	require.Equal(t, "non précisée", skipped.Sections[3].Sentences[0].Text.FR)
	require.Equal(t, "Traitement antithrombotique", skipped.Sections[3].Sentences[1].Label.FR)
	require.Equal(t, "non précisé", skipped.Sections[3].Sentences[1].Text.FR)
	require.Equal(t, "Recommendation", open.Sections[3].Sentences[0].Label.EN)
	answered := template.Content.Render(facts(t, "single-lad"), map[string]Answer{"treatment": {Option: "medical"}})
	require.Nil(t, answered.Sections[3].Sentences[0].Label)
}

// Inside a sentence, a skipped answer says which one it is, with its gender and number.
func TestASkippedAnswerInASentenceNamesItsQuestion(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	both := template.Content.Render(facts(t, "single-lad"), map[string]Answer{"access": {Skipped: true}, "complication": {Skipped: true}})
	sentence := both.Sections[0].Sentences[0]
	require.Equal(t, Text{FR: "Coronarographie par voie d'abord non précisée, complication non précisée",
		EN: "Coronary angiography, access site not specified, complication not specified"}, sentence.Text)
	require.Equal(t, SentenceNotSpecified, sentence.State)

	for _, asked := range []struct{ label, agreement, before, want string }{
		{"Voie", "f", "Coronarographie, ", "Coronarographie, voie non précisée"},
		{"Voies d'abord", "fp", "Coronarographie, ", "Coronarographie, voies d'abord non précisées"},
		{"Stents", "mp", "ICP, ", "ICP, stents non précisés"},
		{"ICP", "f", "Conduite : ", "Conduite : ICP non précisée"},
		{"Voie d'abord", "f", "", "Voie d'abord non précisée, fin"},
		// The user's own question: its gender is not known.
		{"Voie d'abord", "", "Coronarographie ", "Coronarographie (Voie d'abord : non précisé)"},
	} {
		items := []Item{{Type: ItemQuestion, Question: "q"}}
		if asked.before == "" {
			items = append(items, said(", fin", ", end"))
		} else {
			items = append([]Item{said(asked.before, asked.before)}, items...)
		}
		content := Content{Sections: []Section{{ID: "s", Title: text("Procédure"), Content: items}},
			Questions: []Question{{ID: "q", Label: text(asked.label), Agreement: asked.agreement}}}
		require.NoError(t, content.Validate())
		require.Equal(t, asked.want, content.Render(nil, map[string]Answer{"q": {Skipped: true}}).Sections[0].Sentences[0].Text.FR)
	}
	wrong := Content{Questions: []Question{{ID: "q", Label: text("Voie"), Agreement: "x"}}}
	require.Error(t, wrong.Validate())
}

// "This sum has not been evaluated" belongs to the score and to its category: a report says it once.
func TestARemarkOfSeveralElementsIsSaidOnce(t *testing.T) {
	remark := Text{FR: "Cette somme n'a pas été évaluée.", EN: "This sum has not been evaluated."}
	score, band := value("score", "Score : ~18,9 points. "+remark.FR, "Score: ~18.9 points. "+remark.EN),
		value("band", "Score : faible (1 à 22) ; dépistage : positif. "+remark.FR, "Score: low (1-22); screening: positive. "+remark.EN)
	score.OncePerReport, band.OncePerReport = []Text{remark}, []Text{remark}
	said := func(ids ...string) []string {
		content := Content{Sections: []Section{}}
		for _, id := range ids {
			content.Sections = append(content.Sections, Section{ID: "s-" + id, Title: text("Titre"), Content: []Item{item(id)}})
		}
		out := []string{}
		for _, section := range content.Render([]Fact{score, band}, nil).Sections {
			out = append(out, section.Sentences[0].Text.FR)
		}
		return out
	}
	full, short := "faible (1 à 22) ; dépistage : positif. Cette somme n'a pas été évaluée", "faible (1 à 22) ; dépistage : positif"
	require.Equal(t, []string{"~18,9 points. Cette somme n'a pas été évaluée", short}, said("score", "band"))
	require.Equal(t, []string{full}, said("band"), "alone, it keeps the remark")
	require.Equal(t, []string{full, "~18,9 points"}, said("band", "score"), "the first of the report says it")
}

// A section that depends on something nobody decided is said to be left out.
func TestAConditionalSectionNeverVanishesWithoutAWord(t *testing.T) {
	yes := &Condition{Question: "pci", In: []string{"yes"}}
	content := Content{
		Questions: []Question{
			{ID: "pci", Label: text("ICP"), Options: []Option{{ID: "yes", Label: text("oui")}, {ID: "no", Label: text("non")}}},
			{ID: "stent", Label: text("Stent"), OnlyIf: yes, Options: []Option{{ID: "yes", Label: text("oui")}}},
		},
		Sections: []Section{
			{ID: "a", Title: text("Résultats"), ShowIf: yes, Content: []Item{item("lad")}},
			{ID: "b", Title: text("Détails"), ShowIf: &Condition{Question: "stent", In: []string{"yes"}}, Content: []Item{item("lad")}},
			{ID: "c", Title: text("FEVG"), ShowIf: &Condition{Element: "lvef", Is: ElementAssessed}, Content: []Item{item("lad")}},
			{ID: "d", Title: text("Cachée"), Hidden: true, ShowIf: yes, Content: []Item{item("lad")}},
			{ID: "e", Title: text("Sans IVA"), ShowIf: &Condition{Element: "lad", Is: ElementNotAssessed}, Content: []Item{item("lad")}},
		},
	}
	left := func(answers map[string]Answer) map[string]string {
		out := map[string]string{}
		for _, omitted := range content.Render(ladOnly, answers).Omitted {
			out[omitted.Label.FR] = omitted.Reason.FR
		}
		return out
	}
	missing := "FEVG"
	skipped := left(map[string]Answer{"pci": {Skipped: true}})
	require.Len(t, skipped, 3)
	require.Contains(t, skipped["Résultats"], "ICP")
	require.Contains(t, skipped["Résultats"], "non précisé")
	require.Contains(t, skipped["Détails"], "ICP", "through the question that decides whether the other is asked")
	require.NotEmpty(t, skipped[missing])
	own := left(map[string]Answer{"pci": {Text: "oui"}})
	require.Contains(t, own["Résultats"], "réponse libre")
	require.Contains(t, left(nil)["Résultats"], "sans réponse")
	require.Equal(t, []string{missing}, keys(left(map[string]Answer{"pci": {Option: "no"}})), "another choice is a decision, not a gap")
}

func keys(values map[string]string) []string {
	out := []string{}
	for key := range values {
		out = append(out, key)
	}
	return out
}

func TestTheWordsBeforeAPredictedValueStayWithIt(t *testing.T) {
	ffr := value("ffr", "FFR prédite (IVA) : 0,71 anormale.", "Predicted FFR (LAD): 0.71 abnormal.")
	ffr.Concept = "lad_physiology"
	sentences := oneLine(NoResultNotAssessed, item("lad"), said("Physiologie", "Physiology"), item("ffr")).
		Render(append([]Fact{ffr}, ladOnly...), nil).Sections[0].Sentences
	require.Len(t, sentences, 2)
	require.Equal(t, "IVA proximale sévère ~80 %", sentences[0].Text.FR)
	require.False(t, sentences[0].Predicted)
	require.True(t, sentences[1].Predicted)
	require.Contains(t, sentences[1].Text.FR, "Physiologie")
	require.Contains(t, sentences[1].Text.FR, "0,71 anormale")
}
