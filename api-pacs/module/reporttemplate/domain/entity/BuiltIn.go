package entity

import (
	"slices"
	"time"
)

// Built-in templates ship with the code: a release updates them, nobody edits
// them, everybody may duplicate them.

func said(fr, en string) Item {
	return Item{Type: ItemText, Text: &Text{FR: fr, EN: en}}
}

func asked(question string) Item { return Item{Type: ItemQuestion, Question: question} }

func pick(id, fr, en string) Option { return Option{ID: id, Label: Text{FR: fr, EN: en}} }

// lines puts each element on its own line.
func lines(ids ...string) []Item {
	items := []Item{}
	for index, id := range ids {
		if index > 0 {
			items = append(items, Item{Type: ItemBreak})
		}
		items = append(items, Item{Type: ItemElement, Element: id})
	}
	return items
}

// BuiltInTemplates returns the built-in templates, as new values.
func BuiltInTemplates() []Template {
	shipped, updated := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	templates := []Template{{
		ID: "builtin-coro", Name: Text{FR: "Coronarographie diagnostique", EN: "Diagnostic coronary angiography"},
		DotPhrase: ".coro", ExamType: "angiogram", Content: diagnosticAngiography(),
	}}
	for index := range templates {
		template := &templates[index]
		template.Origin, template.Shared, template.Version = OriginBuiltIn, true, 2
		template.CreatedAt, template.UpdatedAt = shipped, updated
		template.Languages = Languages(*template.Content)
	}
	return templates
}

// stentedVessels are the vessels in the words of the coronary models' reports, and the PCI
// without a stent.
func stentedVessels() []Option {
	return []Option{
		pick("left-main", "tronc commun", "left main"),
		pick("lad", "IVA", "LAD"),
		pick("diagonal", "diagonale", "diagonal"),
		pick("lcx", "Cx", "LCx"),
		pick("marginal", "marginale", "marginal"),
		pick("ramus", "bissectrice", "ramus"),
		pick("rca", "CD", "RCA"),
		pick("pda", "IVP", "PDA"),
		pick("plv", "RVG", "PLV"),
		pick("graft", "pontage", "bypass graft"),
		{ID: "no-stent", Label: Text{FR: "aucun stent", EN: "no stent"}, Exclusive: true,
			Sentence: &Text{FR: "ICP sans implantation de stent", EN: "PCI without stent implantation"}},
	}
}

func diagnosticAngiography() *Content {
	return &Content{
		Questions: []Question{
			{ID: "access", Label: Text{FR: "Voie d'abord", EN: "Access site"}, Agreement: "f", Options: []Option{
				pick("right-radial", "radiale droite", "right radial"),
				pick("left-radial", "radiale gauche", "left radial"),
				pick("right-femoral", "fémorale droite", "right femoral"),
				pick("left-femoral", "fémorale gauche", "left femoral"),
			}},
			{ID: "complication", Label: Text{FR: "Complication", EN: "Complication"}, Agreement: "f", Options: []Option{
				pick("none", "sans complication", "no complications"),
			}},
			{ID: "treatment", Label: Text{FR: "Recommandation", EN: "Recommendation"}, Agreement: "f", Options: []Option{
				pick("medical", "Traitement médical", "Medical treatment"),
				pick("pci", "Intervention coronarienne percutanée (ICP)", "Percutaneous coronary intervention (PCI)"),
				pick("pci-done", "ICP réalisée pendant l'examen", "PCI performed during the exam"),
				pick("cabg", "Pontage (PAC), à discuter en Heart Team", "CABG, for Heart Team discussion"),
				pick("heart-team", "Discussion en Heart Team", "Heart Team discussion"),
			}},
			// Asked only where the "pci" section is shown. It has no condition of its own, so that it
			// can be inserted in a template without this "treatment" question.
			{ID: "stented-vessels", Label: Text{FR: "Vaisseaux traités par stent", EN: "Stented vessels"}, Agreement: "mp",
				Multiple: true, Options: stentedVessels(),
				// Neither "no stent" nor a skipped question may read as a stent implanted.
				Before:    &Text{FR: "Implantation de stent : ", EN: "Stent implantation: "},
				IfSkipped: &Text{FR: "Implantation de stent non précisée", EN: "Stent implantation not specified"}},
			// Another id than the "antiplatelet" of the first version: a copy made of that version
			// keeps its own question, and the builder offers this one beside it.
			{ID: "antithrombotic", Label: Text{FR: "Traitement antithrombotique", EN: "Antithrombotic treatment"}, Agreement: "m", Options: []Option{
				// The words of the regimens after PCI, drugs and durations, are those of the clinicians.
				pick("asa-clopidogrel-12m", "AAS (aspirine) + clopidogrel (Plavix) pendant 12 mois", "Aspirin + clopidogrel (Plavix) for 12 months"),
				pick("asa-ticagrelor-12m", "AAS (aspirine) à vie + ticagrélor pendant 12 mois", "Aspirin for life + ticagrelor for 12 months"),
				pick("asa-prasugrel-12m", "AAS (aspirine) à vie + prasugrel pendant 12 mois", "Aspirin for life + prasugrel for 12 months"),
				// No duration was given for the DOAC: "with" keeps the 3 to 7 days on the aspirin alone.
				pick("doac-asa-clopidogrel-12m", "Fibrillation auriculaire : AOD (anticoagulant oral direct), avec AAS (aspirine) pendant 3 à 7 jours et clopidogrel pendant 12 mois",
					"Atrial fibrillation: DOAC (direct oral anticoagulant), with aspirin for 3 to 7 days and clopidogrel for 12 months"),
				pick("asa", "AAS seul en attendant", "ASA alone for now"),
				pick("unchanged", "Traitement antiplaquettaire inchangé", "Antiplatelet treatment unchanged"),
			}},
		},
		Sections: []Section{
			{ID: "procedure", Title: Text{FR: "Procédure", EN: "Procedure"}, IfNoResult: NoResultNotAssessed, Content: []Item{
				said("Coronarographie par voie ", "Coronary angiography, "), asked("access"), said(", ", ", "), asked("complication"),
			}},
			{ID: "findings", Title: Text{FR: "Résultats", EN: "Findings"}, IfNoResult: NoResultNotAssessed, Content: lines(
				"deepcoro-jepa.vessel.left-main", "deepcoro-jepa.vessel.lad", "deepcoro-jepa.vessel.lcx",
				"deepcoro-jepa.vessel.rca", "deepcoro-jepa.dominance", "deepcoro-jepa.lad.physiology")},
			// Only when PCI was done: a recommended PCI has no stent yet.
			{ID: "pci", Title: Text{FR: "Intervention coronarienne percutanée (ICP)", EN: "Percutaneous coronary intervention (PCI)"},
				IfNoResult: NoResultNotAssessed, ShowIf: &Condition{Question: "treatment", In: []string{"pci-done"}}, Content: []Item{asked("stented-vessels")}},
			{ID: "conclusion", Title: Text{FR: "Conclusion", EN: "Conclusion"}, IfNoResult: NoResultNotAssessed,
				Content: lines("diseased_vessel_count", "syntax_band")},
			{ID: "recommendation", Title: Text{FR: "Recommandation", EN: "Recommendation"}, IfNoResult: NoResultNotAssessed, Content: []Item{
				asked("treatment"), {Type: ItemBreak}, asked("antithrombotic"),
			}},
		},
	}
}

// ForAnswers returns the version of a template that a report was begun with. The first version of
// .coro had another question on the antiplatelet treatment: a report that holds its answer, open
// while the server was updated, is filled with that version and keeps its words. Any other
// template is returned as it is: a stored one holds its own questions.
func ForAnswers(template Template, answers map[string]Answer) Template {
	if _, begun := answers["antiplatelet"]; begun && template.ID == "builtin-coro" && template.Origin == OriginBuiltIn {
		template.Version, template.UpdatedAt, template.Content = 1, template.CreatedAt, firstDiagnosticAngiography()
	}
	return template
}

// firstDiagnosticAngiography is the first version of .coro: no section for a PCI that was done,
// and the treatments without a duration.
func firstDiagnosticAngiography() *Content {
	content := diagnosticAngiography()
	content.Sections = slices.DeleteFunc(content.Sections, func(section Section) bool { return section.ID == "pci" })
	content.Questions = slices.DeleteFunc(content.Questions, func(question Question) bool { return question.ID == "stented-vessels" })
	for index := range content.Questions {
		switch question := &content.Questions[index]; question.ID {
		case "treatment":
			question.Options = slices.DeleteFunc(question.Options, func(option Option) bool { return option.ID == "pci-done" })
		case "antithrombotic":
			*question = Question{ID: "antiplatelet", Label: Text{FR: "Traitement antiplaquettaire", EN: "Antiplatelet treatment"}, Agreement: "m", Options: []Option{
				pick("asa", "AAS seul en attendant", "ASA alone for now"),
				pick("asa-clopidogrel", "AAS et clopidogrel", "ASA and clopidogrel"),
				pick("asa-ticagrelor", "AAS et ticagrélor", "ASA and ticagrelor"),
				pick("unchanged", "Traitement antiplaquettaire inchangé", "Antiplatelet treatment unchanged"),
			}}
		}
	}
	recommendation := content.Sections[len(content.Sections)-1].Content
	recommendation[len(recommendation)-1] = asked("antiplatelet")
	return content
}

// BuiltInTemplate returns one built-in template.
func BuiltInTemplate(id string) (Template, bool) {
	for _, template := range BuiltInTemplates() {
		if template.ID == id {
			return template, true
		}
	}
	return Template{}, false
}
