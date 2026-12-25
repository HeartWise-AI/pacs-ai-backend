package entity

import "time"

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
	shipped := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	templates := []Template{{
		ID: "builtin-coro", Name: Text{FR: "Coronarographie diagnostique", EN: "Diagnostic coronary angiography"},
		DotPhrase: ".coro", ExamType: "angiogram", Content: diagnosticAngiography(),
	}}
	for index := range templates {
		template := &templates[index]
		template.Origin, template.Shared, template.Version = OriginBuiltIn, true, 1
		template.CreatedAt, template.UpdatedAt = shipped, shipped
		template.Languages = Languages(*template.Content)
	}
	return templates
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
				pick("cabg", "Pontage (PAC), à discuter en Heart Team", "CABG, for Heart Team discussion"),
				pick("heart-team", "Discussion en Heart Team", "Heart Team discussion"),
			}},
			{ID: "antiplatelet", Label: Text{FR: "Traitement antiplaquettaire", EN: "Antiplatelet treatment"}, Agreement: "m", Options: []Option{
				pick("asa", "AAS seul en attendant", "ASA alone for now"),
				pick("asa-clopidogrel", "AAS et clopidogrel", "ASA and clopidogrel"),
				pick("asa-ticagrelor", "AAS et ticagrélor", "ASA and ticagrelor"),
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
			{ID: "conclusion", Title: Text{FR: "Conclusion", EN: "Conclusion"}, IfNoResult: NoResultNotAssessed,
				Content: lines("diseased_vessel_count", "syntax_band")},
			{ID: "recommendation", Title: Text{FR: "Recommandation", EN: "Recommendation"}, IfNoResult: NoResultNotAssessed, Content: []Item{
				asked("treatment"), {Type: ItemBreak}, asked("antiplatelet"),
			}},
		},
	}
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
