package entity

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func text(value string) Text { return Text{FR: value, EN: value} }

func validContent() Content {
	return Content{
		Questions: []Question{{ID: "access", Label: text("Voie"), Options: []Option{{ID: "radial", Label: text("radiale")}, {ID: "femoral", Label: text("fémorale")}}}},
		Sections: []Section{{ID: "s1", Title: text("Résultats"), Content: []Item{
			{Type: ItemElement, Element: "lvef"}, {Type: ItemBreak}, {Type: ItemQuestion, Question: "access"}}}},
	}
}

func TestValidateRefusesWhatCannotBeRendered(t *testing.T) {
	content := validContent()
	require.NoError(t, content.Validate())
	require.Equal(t, NoResultNotAssessed, content.Sections[0].IfNoResult, "the default is said, not left empty")

	for name, tc := range map[string]struct {
		change        func(*Content)
		field, reason string
	}{
		"no title":         {func(c *Content) { c.Sections[0].Title = Text{} }, "sections[0].title", ReasonRequired},
		"long title":       {func(c *Content) { c.Sections[0].Title = text(strings.Repeat("a", 81)) }, "sections[0].title", ReasonTooLong},
		"section twice":    {func(c *Content) { c.Sections = append(c.Sections, c.Sections[0]) }, "sections[1].id", ReasonDuplicate},
		"bad section id":   {func(c *Content) { c.Sections[0].ID = "S 1" }, "sections[0].id", ReasonFormat},
		"unknown question": {func(c *Content) { c.Sections[0].Content[2].Question = "x" }, "sections[0].content[2].question", ReasonUnknown},
		"unknown item":     {func(c *Content) { c.Sections[0].Content[0].Type = "html" }, "sections[0].content[0].type", ReasonFormat},
		"two in one item":  {func(c *Content) { c.Sections[0].Content[0].Question = "access" }, "sections[0].content[0].element", ReasonFormat},
		"bad behaviour":    {func(c *Content) { c.Sections[0].IfNoResult = "normal" }, "sections[0].ifNoResult", ReasonFormat},
		"unknown option":   {func(c *Content) { c.Sections[0].ShowIf = &Condition{Question: "access", In: []string{"x"}} }, "sections[0].showIf", ReasonUnknown},
		"empty condition":  {func(c *Content) { c.Sections[0].ShowIf = &Condition{} }, "sections[0].showIf", ReasonFormat},
		"waits for itself": {func(c *Content) { c.Questions[0].OnlyIf = &Condition{Question: "access", In: []string{"radial"}} }, "questions[0].onlyIf", ReasonUnknown},
		"option twice":     {func(c *Content) { c.Questions[0].Options[1].ID = "radial" }, "questions[0].options[1].id", ReasonDuplicate},
		"too many sections": {func(c *Content) {
			for len(c.Sections) <= MaxSections {
				c.Sections = append(c.Sections, Section{ID: "x"})
			}
		}, "sections", ReasonTooMany},
		"control character": {func(c *Content) { c.Sections[0].Title.FR = "a\nb" }, "sections[0].title", ReasonFormat},
		"a date":            {func(c *Content) { c.Sections[0].Title.FR = "Examen du 2031-02-03" }, "sections[0].title", ReasonIdentifier},
		"an insurance number": {func(c *Content) {
			c.Sections[0].Content[0] = Item{Type: ItemText, Text: &Text{FR: "TEST 0000 0000"}}
		}, "sections[0].content[0].text", ReasonIdentifier},
	} {
		t.Run(name, func(t *testing.T) {
			content := validContent()
			tc.change(&content)
			var refused *InvalidError
			require.True(t, errors.As(content.Validate(), &refused))
			require.Equal(t, InvalidError{Field: tc.field, Reason: tc.reason}, *refused)
		})
	}
	ordinary := validContent()
	ordinary.Sections[0].Content[0] = Item{Type: ItemText, Text: &Text{FR: "AAS 80 mg, 12 mois, stent 3,0 x 24 mm, 5000 U"}}
	require.NoError(t, ordinary.Validate(), "doses and sizes are not identifiers")
}

func TestDotPhrase(t *testing.T) {
	for given, want := range map[string]string{".coro": ".coro", " Coro ": ".coro", "echo-2": ".echo-2"} {
		phrase, err := NormalizeDotPhrase(given)
		require.NoError(t, err, given)
		require.Equal(t, want, phrase)
	}
	for _, given := range []string{"", ".", ".5", "...", ".c", ".co ro", ".échographie", "." + strings.Repeat("a", 33)} {
		_, err := NormalizeDotPhrase(given)
		require.Error(t, err, given)
	}
}

func TestLanguagesAreThoseTheTemplateIsWrittenIn(t *testing.T) {
	content := validContent()
	require.Equal(t, []string{"fr", "en"}, Languages(content))
	content.Sections[0].Title.EN = ""
	require.Equal(t, []string{"fr"}, Languages(content))
}

func TestBuiltInTemplatesAreValidInBothLanguages(t *testing.T) {
	phrases := map[string]bool{}
	for _, template := range BuiltInTemplates() {
		content := *template.Content
		require.NoError(t, content.Validate(), template.ID)
		require.Equal(t, []string{"fr", "en"}, template.Languages)
		phrase, err := NormalizeDotPhrase(template.DotPhrase)
		require.NoError(t, err)
		require.Equal(t, phrase, template.DotPhrase)
		require.False(t, phrases[phrase])
		phrases[phrase] = true
	}
	require.True(t, phrases[".coro"])
}

// facts reads invented answers made by the element registry itself (cardio-agent #1180).
func facts(t *testing.T, name string) []Fact {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".json")
	require.NoError(t, err)
	var resolved struct{ Elements []Fact }
	require.NoError(t, json.Unmarshal(raw, &resolved))
	require.NotEmpty(t, resolved.Elements)
	return resolved.Elements
}

func with(facts []Fact, changed Fact) []Fact {
	out := []Fact{}
	for _, fact := range facts {
		if fact.ID != changed.ID {
			out = append(out, fact)
		}
	}
	return append(out, changed)
}

func plain(report Report, english bool) string {
	say := func(text Text) string {
		if english {
			return text.EN
		}
		return text.FR
	}
	lines := []string{}
	for _, section := range report.Sections {
		lines = append(lines, "# "+say(section.Title))
		for _, sentence := range section.Sentences {
			line := say(sentence.Text)
			if sentence.Label != nil {
				line = say(*sentence.Label) + " | " + line
			}
			lines = append(lines, "["+sentence.Source.Kind+"] "+line)
		}
	}
	return strings.Join(lines, "\n")
}

var coroAnswers = map[string]Answer{"access": {Option: "right-radial"}, "complication": {Option: "none"},
	"treatment": {Option: "cabg"}, "antithrombotic": {Option: "asa"}}

func TestCoroReportInFrenchAndEnglish(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	report := template.Content.Render(facts(t, "three-vessels-left-main"), coroAnswers)
	require.Empty(t, report.Pending)
	require.Empty(t, report.Omitted)
	require.Equal(t, strings.TrimSpace(`
# Procédure
[question] Coronarographie par voie radiale droite, sans complication
# Résultats
[model] Tronc commun | significatif ~50 %
[model] IVA | proximale sévère ~80 %, puis moyenne légère à modérée ~40 %
[model] Cx | moyenne sévère ~80 % ; OM1 légère à modérée ~40 %
[model] CD | moyenne critique ~90 % ; atteinte légère ailleurs
[model] Dominance | droite
[model] Physiologie prédite (IVA) | FFR prédite 0,71 et iFR prédite 0,84 anormales (IVA proximale et moyenne ; probabilité anormale ~90 % et ~90 %)
# Conclusion
[rule] Maladie coronarienne de 3 vaisseaux avec atteinte du tronc commun
[model] Score SYNTAX estimé (gauche + droite) | élevé (≥ 33). Cette somme n'a pas été évaluée par rapport au score de référence
# Recommandation
[question] Pontage (PAC), à discuter en Heart Team
[question] AAS seul en attendant`), plain(report, false))
	english := plain(report, true)
	require.Contains(t, english, "[question] Coronary angiography, right radial, no complications")
	require.Contains(t, english, "[model] LAD | prox severe ~80%, then mid mild to moderate ~40%")
	require.Contains(t, english, "[rule] Three-vessel coronary artery disease with left main involvement")

	lad := report.Sections[1].Sentences[1].Source
	require.Equal(t, "DeepCORO-JEPA", lad.ModelName)
	require.Equal(t, "2.2.10", lad.ModelVersion)
	require.Nil(t, lad.Provenance)
	dominance := report.Sections[1].Sentences[4].Source
	require.Equal(t, &Text{FR: "classificateur d'angiographie, 7 injections sur 8", EN: "angiogram classifier, 7 of 8 runs"}, dominance.Provenance)
	require.NotNil(t, report.Sections[2].Sentences[0].Source.Rule, "a computed sentence states its rule")
}

func TestPredictedPhysiologyHasItsOwnLineAndNeverReadsSevere(t *testing.T) {
	content := Content{Sections: []Section{{ID: "s", Title: text("Résultats"), Content: []Item{
		{Type: ItemElement, Element: "deepcoro-jepa.vessel.lad"}, {Type: ItemElement, Element: "deepcoro-jepa.lad.physiology"},
		{Type: ItemElement, Element: "deepcoro-jepa.dominance"}}}}}
	sentences := content.Render(facts(t, "three-vessels-left-main"), nil).Sections[0].Sentences
	require.Len(t, sentences, 3)
	require.False(t, sentences[0].Predicted)
	require.True(t, sentences[1].Predicted)
	require.False(t, sentences[2].Predicted)
	require.NotRegexp(t, `(?i)sévère|severe`, sentences[1].Text.FR+sentences[1].Text.EN)
	require.NotEmpty(t, sentences[1].Cautions)
}

// The short text replaces the words beside the label, never the label: the name of the vessel is always said once.
func TestTheShortTextIsPrintedBesideTheLabel(t *testing.T) {
	flagged := Fact{ID: "lcx", Label: &Text{FR: "Cx", EN: "LCx"}, State: ElementAssessed, Origin: "model",
		Sentence:  &Text{FR: "Cx : Cx moyenne légère à modérée ~40 %.", EN: "LCx: mid LCx mild to moderate ~40%."},
		ShortText: &Text{FR: "moyenne légère à modérée ~40 %", EN: "mid mild to moderate ~40%"}}
	one := func(fact Fact, items ...Item) Sentence {
		return oneLine(NoResultNotAssessed, append([]Item{item("lcx")}, items...)...).Render([]Fact{fact}, nil).Sections[0].Sentences[0]
	}
	line := one(flagged)
	require.Equal(t, &Text{FR: "Cx", EN: "LCx"}, line.Label)
	require.Equal(t, *flagged.ShortText, line.Text)
	require.Equal(t, "Cx : moyenne légère à modérée ~40 %, sans calcification",
		one(flagged, said(", sans calcification", ", no calcification")).Text.FR, "in a longer line the label comes first")

	// a result stored before DeepCORO-JEPA 2.2.14 still has the flag words: its text is printed as stored
	stored := flagged
	stored.ShortText = &Text{FR: "moyenne légère à modérée ~40 % (signalée par le modèle, à vérifier)", EN: "mid mild to moderate ~40% (flagged by the model, to verify)"}
	require.Equal(t, *stored.ShortText, one(stored).Text)

	half := flagged
	half.ShortText = &Text{FR: "moyenne légère à modérée ~40 %"}
	require.Contains(t, one(half).Text.EN, "mid LCx mild to moderate", "without both languages, the sentence")
	unnamed := flagged
	unnamed.Sentence = &Text{FR: "Cx moyenne légère.", EN: "Mid LCx mild."}
	require.Equal(t, "Cx moyenne légère", one(unnamed).Text.FR, "no label in the sentence: the short text would not say which vessel")

	missing := flagged
	missing.State, missing.ShortText = ElementNotAssessed, &Text{FR: "non évalué (côté gauche non filmé)", EN: "not assessed (left side not imaged)"}
	missing.Sentence = &Text{FR: "Cx : non évalué (côté gauche non filmé).", EN: "LCx: not assessed (left side not imaged)."}
	require.Equal(t, "non évalué (côté gauche non filmé)", one(missing).Text.FR)
}

func TestANewerRunWithoutResultIsPassedOn(t *testing.T) {
	var resolved struct{ Elements []Fact }
	require.NoError(t, json.Unmarshal([]byte(`{"elements":[{"id":"lad","state":"assessed","origin":"model","sentence":{"fr":"IVA : a.","en":"LAD: a."},
		"source":{"modelName":"M","modelVersion":"1.0.0","completedAt":"2026-12-20T10:00:00-05:00","provenance":null,
		"newerRun":{"status":"failed","startedAt":"2026-12-24T09:58:00-05:00","completedAt":null,"modelVersion":null}}}]}`), &resolved))
	source := oneLine(NoResultNotAssessed, item("lad")).Render(resolved.Elements, nil).Sections[0].Sentences[0].Source
	require.Equal(t, "2026-12-20T10:00:00-05:00", source.CompletedAt)
	require.Equal(t, &NewerRun{Status: "failed", StartedAt: "2026-12-24T09:58:00-05:00"}, source.NewerRun)
	raw, err := json.Marshal(source)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"newerRun":{"status":"failed","startedAt":"2026-12-24T09:58:00-05:00"}`)
	require.NotContains(t, string(raw), "provenance")
}

func TestUnansweredQuestionsArePendingAndSaidInTheDraft(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	report := template.Content.Render(facts(t, "single-lad"), nil)
	ids := []string{}
	for _, question := range report.Pending {
		ids = append(ids, question.ID)
	}
	require.Equal(t, []string{"access", "complication", "treatment", "antithrombotic"}, ids)
	require.Equal(t, "Coronarographie par voie à préciser, à préciser", report.Sections[0].Sentences[0].Text.FR)
	require.Equal(t, SentenceToComplete, report.Sections[0].Sentences[0].State)

	skipped := template.Content.Render(facts(t, "single-lad"), map[string]Answer{"access": {Skipped: true}, "complication": {Skipped: true},
		"treatment": {Text: "  Suivi   clinique "}, "antithrombotic": {Skipped: true}})
	require.Empty(t, skipped.Pending, "a skipped question is not asked again")
	own := skipped.Sections[3].Sentences[0]
	require.Equal(t, text("Suivi clinique"), own.Text)
	require.True(t, own.Untranslated)
}

// A value nobody gave: said, left out and listed, or asked for. Never blank.
func TestAMissingValueIsNeverBlank(t *testing.T) {
	content := func(behaviour string) Content {
		return Content{Sections: []Section{{ID: "s", Title: text("Fonction"), IfNoResult: behaviour, Content: []Item{
			{Type: ItemElement, Element: "deepcoro-jepa.lad.physiology"}, {Type: ItemBreak}, {Type: ItemElement, Element: "gone.element"}}}}}
	}
	single := facts(t, "single-lad") // no physiology value in this case

	said := content(NoResultNotAssessed).Render(single, nil).Sections[0].Sentences
	require.Equal(t, "non évalué (aucune valeur dans le résultat)", said[0].Text.FR)
	require.Equal(t, "not assessed (the result holds no value)", said[0].Text.EN)
	require.Equal(t, SentenceNotAssessed, said[0].State)
	require.Equal(t, text("non évalué").FR, said[1].Text.FR, "an element the registry dropped does not break the report")
	require.Contains(t, said[1].Label.FR, "gone.element")

	omitted := content(NoResultOmit).Render(single, nil)
	require.Empty(t, omitted.Sections, "a section with nothing left has no title either")
	require.Len(t, omitted.Omitted, 2, "what is left out is said beside the report")
	require.Equal(t, "aucune valeur dans le résultat", omitted.Omitted[0].Reason.FR)

	asked := content(NoResultAsk).Render(single, nil)
	require.Len(t, asked.Pending, 2)
	require.Equal(t, "element:deepcoro-jepa.lad.physiology", asked.Pending[0].ID)
	require.NotNil(t, asked.Pending[0].Reason)
	answered := content(NoResultAsk).Render(single, map[string]Answer{
		"element:deepcoro-jepa.lad.physiology": {Text: "FFR mesurée 0,85"}, "element:gone.element": {Skipped: true}})
	require.Empty(t, answered.Pending)
	require.Equal(t, SourceQuestion, answered.Sections[0].Sentences[0].Source.Kind, "the user gave it, not the model")
	require.Equal(t, "FFR mesurée 0,85", answered.Sections[0].Sentences[0].Text.FR)
	require.Equal(t, SentenceNotAssessed, answered.Sections[0].Sentences[1].State)
}

func TestMeasuredEchoValueNamesItsSource(t *testing.T) {
	measured := Fact{ID: "lvef", Label: &Text{FR: "FEVG", EN: "LVEF"}, State: ElementAssessed, Origin: "measured", ResolvedFrom: "echo-sr.lvef",
		Sentence: &Text{FR: "FEVG mesurée à l'échographie : 42 %.", EN: "LVEF measured by echo: 42%."},
		Source:   &FactSource{ModelName: "echo-sr-measurements", ModelVersion: "1.0.0"}}
	content := Content{Sections: []Section{{ID: "s", Title: text("VG"), Content: lines("lvef")}}}
	sentence := content.Render(with(facts(t, "single-lad"), measured), nil).Sections[0].Sentences[0]
	require.Equal(t, "FEVG mesurée à l'échographie", sentence.Label.FR)
	require.Equal(t, "42 %", sentence.Text.FR)
	require.Equal(t, SourceMeasured, sentence.Source.Kind)
	require.Equal(t, "echo-sr.lvef", sentence.Source.Element)
}

func TestConditions(t *testing.T) {
	yes := &Condition{Question: "pci", In: []string{"yes"}}
	content := Content{
		Questions: []Question{
			{ID: "pci", Label: text("ICP"), Options: []Option{{ID: "yes", Label: text("oui")}, {ID: "no", Label: text("non")}}},
			{ID: "stent", Label: text("Stent"), OnlyIf: yes},
		},
		Sections: []Section{
			{ID: "a", Title: text("ICP"), ShowIf: yes, Content: []Item{{Type: ItemText, Text: &Text{FR: "Stent", EN: "Stent"}}, asked("stent")}},
			{ID: "b", Title: text("Sans FEVG"), ShowIf: &Condition{Element: "lvef", Is: ElementNotAssessed}, Content: []Item{said("a", "a")}},
			{ID: "c", Title: text("Cachée"), Hidden: true, Content: []Item{said("a", "a")}},
		},
	}
	require.NoError(t, content.Validate())
	first := content.Render(facts(t, "single-lad"), nil)
	require.Empty(t, first.Sections)
	require.Len(t, first.Pending, 1, "the question that decides is asked, the dependent one waits")
	second := content.Render(facts(t, "single-lad"), map[string]Answer{"pci": {Option: "yes"}})
	require.Equal(t, "stent", second.Pending[0].ID)
	require.Equal(t, "Stent à préciser", second.Sections[0].Sentences[0].Text.FR)
	third := content.Render(facts(t, "single-lad"), map[string]Answer{"pci": {Option: "no"}, "stent": {Text: "3,0 x 24"}})
	require.Empty(t, third.Pending)
	require.Empty(t, third.Sections, "an answer to a question no longer asked does not count")
	require.Equal(t, "b", content.Render(nil, map[string]Answer{"pci": {Option: "no"}}).Sections[0].ID)
}

func TestAnswersMustBeToTheTemplatesQuestions(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	require.NoError(t, template.Content.CheckAnswers(coroAnswers))
	for name, answers := range map[string]map[string]Answer{
		"unknown question": {"x": {Skipped: true}}, "unknown option": {"access": {Option: "x"}}, "empty": {"access": {}},
		"two answers": {"access": {Option: "right-radial", Text: "a"}}, "unknown element": {"element:lvef": {Text: "42"}},
		"too long": {"access": {Text: strings.Repeat("a", 601)}},
	} {
		require.Error(t, template.Content.CheckAnswers(answers), name)
	}
}
