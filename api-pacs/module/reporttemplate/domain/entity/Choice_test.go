package entity

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func afterPCI(vessels, regimen *Answer) map[string]Answer {
	answers := map[string]Answer{"access": {Option: "right-radial"}, "complication": {Option: "none"}, "treatment": {Option: "pci-done"}}
	if vessels != nil {
		answers["stented-vessels"] = *vessels
	}
	if regimen != nil {
		answers["antithrombotic"] = *regimen
	}
	return answers
}

func sectionOf(t *testing.T, report Report, id string) ReportSection {
	t.Helper()
	for _, section := range report.Sections {
		if section.ID == id {
			return section
		}
	}
	require.Fail(t, "no section "+id)
	return ReportSection{}
}

func TestTheStentedVesselsAreThoseTicked(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	for name, tc := range map[string]struct {
		answer Answer
		want   Text
	}{
		"one":                          {Answer{Options: []string{"lad"}}, Text{FR: "Implantation de stent : IVA", EN: "Stent implantation: LAD"}},
		"order of the list":            {Answer{Options: []string{"rca", "left-main", "lad"}}, Text{FR: "Implantation de stent : tronc commun, IVA et CD", EN: "Stent implantation: left main, LAD and RCA"}},
		"with own words":               {Answer{Options: []string{"lad"}, Text: " septale "}, Text{FR: "Implantation de stent : IVA et septale", EN: "Stent implantation: LAD and septale"}},
		"own words alone":              {Answer{Text: "septale"}, Text{FR: "Implantation de stent : septale", EN: "Stent implantation: septale"}},
		"of an older viewer":           {Answer{Option: "graft"}, Text{FR: "Implantation de stent : pontage", EN: "Stent implantation: bypass graft"}},
		"no stent":                     {Answer{Options: []string{"no-stent"}}, Text{FR: "ICP sans implantation de stent", EN: "PCI without stent implantation"}},
		"no stent, of an older viewer": {Answer{Option: "no-stent"}, Text{FR: "ICP sans implantation de stent", EN: "PCI without stent implantation"}},
		"skipped by the user":          {Answer{Skipped: true}, Text{FR: "Implantation de stent non précisée", EN: "Stent implantation not specified"}},
	} {
		t.Run(name, func(t *testing.T) {
			answers := afterPCI(&tc.answer, &Answer{Option: "asa-ticagrelor-12m"})
			require.NoError(t, template.Content.CheckAnswers(answers))
			report := template.Content.Render(facts(t, "three-vessels-left-main"), answers)
			require.Empty(t, report.Pending)
			sentence := sectionOf(t, report, "pci").Sentences[0]
			require.Equal(t, tc.want, sentence.Text)
			require.Nil(t, sentence.Label)
			require.Equal(t, SourceQuestion, sentence.Source.Kind)
		})
	}
}

func TestTheRegimensReadAsGiven(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	for id, want := range map[string]Text{
		"asa-clopidogrel-12m": {FR: "AAS (aspirine) + clopidogrel (Plavix) pendant 12 mois", EN: "Aspirin + clopidogrel (Plavix) for 12 months"},
		"asa-ticagrelor-12m":  {FR: "AAS (aspirine) à vie + ticagrélor pendant 12 mois", EN: "Aspirin for life + ticagrelor for 12 months"},
		"asa-prasugrel-12m":   {FR: "AAS (aspirine) à vie + prasugrel pendant 12 mois", EN: "Aspirin for life + prasugrel for 12 months"},
		"doac-asa-clopidogrel-12m": {FR: "Fibrillation auriculaire : AOD (anticoagulant oral direct), avec AAS (aspirine) pendant 3 à 7 jours et clopidogrel pendant 12 mois",
			EN: "Atrial fibrillation: DOAC (direct oral anticoagulant), with aspirin for 3 to 7 days and clopidogrel for 12 months"},
	} {
		answers := afterPCI(&Answer{Options: []string{"lad"}}, &Answer{Option: id})
		require.NoError(t, template.Content.CheckAnswers(answers))
		lines := sectionOf(t, template.Content.Render(facts(t, "single-lad"), answers), "recommendation").Sentences
		require.Equal(t, want, lines[1].Text)
	}
}

func TestTheTreatmentsOfferedInCoro(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	for _, question := range template.Content.Questions {
		if question.ID != "antithrombotic" {
			continue
		}
		ids := []string{}
		for _, option := range question.Options {
			ids = append(ids, option.ID)
		}
		require.Equal(t, []string{"asa-clopidogrel-12m", "asa-ticagrelor-12m", "asa-prasugrel-12m", "doac-asa-clopidogrel-12m", "asa", "unchanged"}, ids)
		return
	}
	require.Fail(t, "no antithrombotic question")
}

// A copy of the first version of .coro, stored before the options were removed.
func TestAStoredCopyKeepsARemovedOption(t *testing.T) {
	stored, err := json.Marshal(firstDiagnosticAngiography())
	require.NoError(t, err)
	content, err := DecodeContent(stored)
	require.NoError(t, err)
	require.NoError(t, content.Validate())
	for option, want := range map[string]Text{
		"asa-clopidogrel": {FR: "AAS et clopidogrel", EN: "ASA and clopidogrel"},
		"asa-ticagrelor":  {FR: "AAS et ticagrélor", EN: "ASA and ticagrelor"},
	} {
		answers := map[string]Answer{"treatment": {Option: "pci"}, "antiplatelet": {Option: option}}
		require.NoError(t, content.CheckAnswers(answers))
		require.Equal(t, want, sectionOf(t, content.Render(facts(t, "single-lad"), answers), "recommendation").Sentences[1].Text)
	}
}

// No vessel and no regimen comes from a result: both are asked, and hold the confirmation.
func TestAChoiceNobodyMadeIsAskedAndNeverFilled(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	report := template.Content.Render(facts(t, "three-vessels-left-main"), afterPCI(nil, nil))
	require.Len(t, report.Pending, 2)
	require.True(t, report.Pending[0].Multiple)
	require.False(t, report.Pending[1].Multiple)
	stents := sectionOf(t, report, "pci").Sentences[0]
	require.Equal(t, Text{FR: "Implantation de stent : à préciser", EN: "Stent implantation: to be specified"}, stents.Text)
	require.Equal(t, SentenceToComplete, stents.State)
	regimen := sectionOf(t, report, "recommendation").Sentences[1]
	require.Equal(t, toCompleteText, regimen.Text)
	require.Equal(t, SentenceToComplete, regimen.State)
}

func TestStentsAreAskedOnlyWhenPCIWasDone(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	for _, treatment := range []string{"medical", "pci", "cabg", "heart-team"} {
		for name, vessels := range map[string]*Answer{"not asked": nil, "an answer of before does not count": {Options: []string{"lad"}}} {
			answers := afterPCI(vessels, &Answer{Option: "asa"})
			answers["treatment"] = Answer{Option: treatment}
			report := template.Content.Render(facts(t, "single-lad"), answers)
			require.Empty(t, report.Pending, "%s: %s", treatment, name)
			require.Empty(t, report.Omitted)
			require.NotContains(t, plain(report, false), "stent", "%s: %s", treatment, name)
		}
	}
}

func TestAnswersWithSeveralOptions(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	for name, answers := range map[string]map[string]Answer{
		"not a multiple question": {"antithrombotic": {Options: []string{"asa-ticagrelor-12m", "asa-prasugrel-12m"}}},
		"one, not multiple":       {"antithrombotic": {Options: []string{"asa-ticagrelor-12m"}}},
		"unknown option":          {"stented-vessels": {Options: []string{"lad", "x"}}},
		"empty option":            {"stented-vessels": {Options: []string{""}}},
		"twice the same":          {"stented-vessels": {Options: []string{"lad", "lad"}}},
		"none":                    {"stented-vessels": {Options: []string{}}},
		"both forms":              {"stented-vessels": {Option: "lad", Options: []string{"rca"}}},
		"chosen and skipped":      {"stented-vessels": {Options: []string{"lad"}, Skipped: true}},
		"no stent and a vessel":   {"stented-vessels": {Options: []string{"lad", "no-stent"}}},
		"no stent and own words":  {"stented-vessels": {Options: []string{"no-stent"}, Text: "septale"}},
		"of an element":           {"element:deepcoro-jepa.vessel.lad": {Options: []string{"lad"}}},
	} {
		require.Error(t, template.Content.CheckAnswers(answers), name)
	}
}

func TestAConditionOnSeveralOptions(t *testing.T) {
	content := validContent()
	content.Questions[0].Multiple = true
	content.Sections = append(content.Sections, Section{ID: "s2", Title: text("Fémorale"),
		ShowIf: &Condition{Question: "access", In: []string{"femoral"}}, Content: []Item{said("a", "a")}})
	require.NoError(t, content.Validate())
	shown := func(answer Answer) (bool, int) {
		report := content.Render(facts(t, "single-lad"), map[string]Answer{"access": answer})
		return len(report.Sections) == 2, len(report.Omitted)
	}
	for _, tc := range []struct {
		answer  Answer
		shown   bool
		omitted int
	}{
		{Answer{Options: []string{"radial", "femoral"}}, true, 0},
		{Answer{Options: []string{"radial"}}, false, 0},
		// The user's own words may say it: the report tells that the section was left out.
		{Answer{Options: []string{"radial"}, Text: "autre"}, false, 1},
	} {
		is, omitted := shown(tc.answer)
		require.Equal(t, tc.shown, is, tc.answer)
		require.Equal(t, tc.omitted, omitted, tc.answer)
	}
}

func TestAMultipleQuestionNeedsOptionsAndIsStoredOnlyWhenSet(t *testing.T) {
	content := validContent()
	stored, err := json.Marshal(content)
	require.NoError(t, err)
	require.NotContains(t, string(stored), "multiple", "a template without it is stored as before")
	content.Questions[0].Multiple = true
	stored, err = json.Marshal(content)
	require.NoError(t, err)
	read, err := DecodeContent(stored)
	require.NoError(t, err)
	require.True(t, read.Questions[0].Multiple)
	content.Questions[0].Options = nil
	var refused *InvalidError
	require.True(t, errors.As(content.Validate(), &refused))
	require.Equal(t, InvalidError{Field: "questions[0].options", Reason: ReasonRequired}, *refused)
}

func TestTheWordsOfAQuestionAreValidated(t *testing.T) {
	for name, tc := range map[string]struct {
		change        func(*Question)
		field, reason string
	}{
		"exclusive, one answer":   {func(q *Question) { q.Multiple, q.Options[0].Exclusive = false, true }, "questions[0].options[0].exclusive", ReasonFormat},
		"sentence, not exclusive": {func(q *Question) { q.Options[0].Sentence = &Text{FR: "a"} }, "questions[0].options[0].sentence", ReasonFormat},
		"empty sentence":          {func(q *Question) { q.Options[0].Exclusive, q.Options[0].Sentence = true, &Text{} }, "questions[0].options[0].sentence", ReasonRequired},
		"a date before":           {func(q *Question) { q.Before = &Text{FR: "Examen du 2031-02-03"} }, "questions[0].before", ReasonIdentifier},
		"long, skipped":           {func(q *Question) { q.IfSkipped = &Text{FR: strings.Repeat("a", 201)} }, "questions[0].ifSkipped", ReasonTooLong},
	} {
		t.Run(name, func(t *testing.T) {
			content := validContent()
			content.Questions[0].Multiple = true
			tc.change(&content.Questions[0])
			var refused *InvalidError
			require.True(t, errors.As(content.Validate(), &refused))
			require.Equal(t, InvalidError{Field: tc.field, Reason: tc.reason}, *refused)
		})
	}
	content := validContent()
	content.Questions[0].Before = &Text{FR: "Voie"}
	require.Equal(t, []string{"fr"}, Languages(content))
}

// The questions can be inserted by hand in a copy made of the first version of .coro.
func TestTheChoicesFitATemplateWithoutTheOthers(t *testing.T) {
	template, _ := BuiltInTemplate("builtin-coro")
	content := validContent()
	for _, question := range template.Content.Questions {
		if question.ID == "stented-vessels" || question.ID == "antithrombotic" {
			content.Questions = append(content.Questions, question)
			content.Sections[0].Content = append(content.Sections[0].Content, Item{Type: ItemBreak}, asked(question.ID))
		}
	}
	require.Len(t, content.Questions, 3)
	require.NoError(t, content.Validate())
}
