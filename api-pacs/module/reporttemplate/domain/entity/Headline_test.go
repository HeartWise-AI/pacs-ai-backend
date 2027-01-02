package entity

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testdata/headlines.json: what study-service answers for invented results (its resolver on
// its own test samples). "answers" are the elements of one model, "cases" the answers of an exam.
type headlineExams struct {
	Answers map[string]json.RawMessage   `json:"answers"`
	Cases   map[string]map[string]string `json:"cases"`
	// SideChecks are the side_check of the DeepCORO-JEPA results behind the answers.
	SideChecks map[string]json.RawMessage `json:"sideChecks"`
}

func readHeadlineExams(t *testing.T) headlineExams {
	t.Helper()
	raw, err := os.ReadFile("testdata/headlines.json")
	require.NoError(t, err)
	var exams headlineExams
	require.NoError(t, json.Unmarshal(raw, &exams))
	return exams
}

func (exams headlineExams) exam(t *testing.T, name string) (models []string, facts []Fact, sides CoronarySides) {
	t.Helper()
	require.Contains(t, exams.Cases, name)
	for _, model := range slices.Sorted(maps.Keys(exams.Cases[name])) {
		var answers []Fact
		require.NoError(t, json.Unmarshal(exams.Answers[exams.Cases[name][model]], &answers))
		models, facts = append(models, model), append(facts, answers...)
	}
	return models, facts, CoronarySidesOf(exams.SideChecks[name])
}

func written(headline Headline) (fr, en string) {
	if headline.Text == nil {
		return "", ""
	}
	return headline.Text.FR, headline.Text.EN
}

func TestHeadlineOfAnExam(t *testing.T) {
	const jepa, noStenosisFR, noStenosisEN = "DeepCORO-JEPA", "Pas de sténose significative", "No significant stenosis"
	const quietFR, quietEN = "FEVG ~58 %", "LVEF ~58%"
	const lowAreaFR = "Valve aortique, mesures discordantes : surface valvulaire sous 1,0 cm² sans vitesse ni gradient de sténose sévère"
	const lowAreaEN = "Aortic valve, discordant measurements: valve area under 1.0 cm² without a velocity or gradient of severe stenosis"
	exams := readHeadlineExams(t)
	cases := map[string]struct{ level, model, fr, en string }{
		"severe":           {LevelAbnormal, jepa, "Sténose sévère de l'IVA proximale (~80 %)", "Severe stenosis of the prox LAD (~80%)"},
		"moderate":         {LevelAbnormal, jepa, "Sténose modérée de la CD moyenne (~60 %)", "Moderate stenosis of the mid RCA (~60%)"},
		"mild_to_moderate": {LevelAbnormal, jepa, "Sténose légère à modérée de la Cx proximale (~40 %)", "Mild to moderate stenosis of the prox LCx (~40%)"},
		"mild":             {LevelNormal, jepa, noStenosisFR, noStenosisEN},
		"none":             {LevelNormal, jepa, noStenosisFR, noStenosisEN},
		// The occlusion comes before the severe stenosis.
		"occluded":                     {LevelAbnormal, jepa, "Occlusion de la CD moyenne", "Occlusion of the mid RCA"},
		"left_main":                    {LevelAbnormal, jepa, "Sténose sévère du tronc commun (~60 %)", "Severe stenosis of the left main (~60%)"},
		"three_vessels":                {LevelAbnormal, jepa, "Sténose critique de la CD moyenne (~90 %)", "Critical stenosis of the mid RCA (~90%)"},
		"old_possible":                 {LevelAbnormal, jepa, "Sténose légère de la CD moyenne (~25 %)", "Mild stenosis of the mid RCA (~25%)"},
		"left_not_imaged_lesion_right": {LevelAbnormal, jepa, "Sténose sévère de la CD moyenne (~80 %)", "Severe stenosis of the mid RCA (~80%)"},
		"physiology":                   {LevelAbnormal, jepa, "FFR prédite 0,71 et iFR prédite 0,84 anormales, IVA", "Predicted FFR 0.71 and iFR 0.84 abnormal, LAD"},
		"cto":                          {LevelAbnormal, jepa, "Occlusion chronique : CD moyenne", "Chronic occlusion: mid RCA"},
		"thrombus":                     {LevelAbnormal, jepa, "Thrombus : CD moyenne", "Thrombus: mid RCA"},
		// One side without a video: said, and never a normal exam. The number the model leaves on
		// a segment that it did not assess is not a lesion.
		"right_not_imaged":               {LevelNone, jepa, "Coronaire droite non évaluée, pas de sténose significative à gauche", "Right coronary not assessed, no significant stenosis on the left"},
		"right_not_imaged_raw_lesion":    {LevelNone, jepa, "Coronaire droite non évaluée, pas de sténose significative à gauche", "Right coronary not assessed, no significant stenosis on the left"},
		"left_not_imaged":                {LevelNone, jepa, "Coronaire gauche non évaluée, pas de sténose significative à droite", "Left coronary not assessed, no significant stenosis on the right"},
		"left_not_imaged_left_dominant":  {LevelNone, jepa, "Coronaire gauche non évaluée, pas de sténose significative à droite", "Left coronary not assessed, no significant stenosis on the right"},
		"right_not_imaged_lesion_left":   {LevelAbnormal, jepa, "Sténose sévère de l'IVA proximale (~80 %)", "Severe stenosis of the prox LAD (~80%)"},
		"right_not_imaged_reduced_lvef":  {LevelAbnormal, "CathEF-CLIP", "FEVG ~30 %, réduite", "LVEF ~30%, reduced"},
		"sides_not_checked_lesion":       {LevelAbnormal, jepa, "Sténose sévère de l'IVA proximale (~80 %)", "Severe stenosis of the prox LAD (~80%)"},
		"sides_not_checked_reduced_lvef": {LevelAbnormal, "CathEF-CLIP", "FEVG ~30 %, réduite", "LVEF ~30%, reduced"},
		// Nothing is known, or not of the whole tree: no headline, never a normal one.
		"sides_not_checked": {level: LevelNone},
		"sides_not_said":    {level: LevelNone},
		"sides_not_stated":  {level: LevelNone},
		// Said once, in the lines.
		"sides_not_stated_lesions": {LevelAbnormal, jepa, "Sténose sévère de l'IVA proximale (~80 %)", "Severe stenosis of the prox LAD (~80%)"},
		// A valve area under 1.0 cm² with low velocities.
		"echo_sr_low_area":              {LevelAbnormal, "echo-sr-measurements", lowAreaFR, lowAreaEN},
		"echo_sr_low_area_quiet_models": {LevelAbnormal, "echo-sr-measurements", lowAreaFR, lowAreaEN},
		"echo_sr_disagree": {LevelAbnormal, "echo-sr-measurements",
			"Valve aortique, mesures discordantes : la vitesse, les gradients et la surface valvulaire ne donnent pas le même degré de sténose",
			"Aortic valve, discordant measurements: the velocity, gradients and valve area do not give the same stenosis grade"},
		"unreadable":   {level: LevelNone},
		"old_none":     {level: LevelNone},
		"provisional":  {level: LevelNone},
		"newer_failed": {level: LevelNone},
		// Another model of the exam found something: that is the headline.
		"none_reduced_lvef":  {LevelAbnormal, "CathEF-CLIP", "FEVG ~30 %, réduite", "LVEF ~30%, reduced"},
		"none_scad":          {LevelAbnormal, "DeepCORO-SCAD", "Dissection coronarienne spontanée suspectée", "Spontaneous coronary artery dissection suspected"},
		"none_syntax_high":   {LevelAbnormal, "DeepCORO-SYNTAX", "Score SYNTAX de 23 ou plus", "SYNTAX score 23 or more"},
		"severe_all":         {LevelAbnormal, jepa, "Sténose sévère de l'IVA proximale (~80 %)", "Severe stenosis of the prox LAD (~80%)"},
		"none_all_quiet":     {LevelNormal, jepa, noStenosisFR, noStenosisEN},
		"lvef_contradiction": {LevelAbnormal, "CathEF-CLIP", "FEVG ~50 %, le modèle se contredit", "LVEF ~50%, the model disagrees with itself"},
		"rv_only":            {LevelAbnormal, "DeepRV-CLIP", "Fonction systolique du VD anormale", "Abnormal RV systolic function"},
		"syntax_scaled_high": {LevelAbnormal, "DeepCORO-SYNTAX", "Score SYNTAX de 33 ou plus", "SYNTAX score 33 or more"},
		"syntax_old":         {LevelAbnormal, "DeepCORO-SYNTAX", "Score SYNTAX de 33 ou plus", "SYNTAX score 33 or more"},
		// A secondary model alone does not make an angiogram normal.
		"cathef_only": {level: LevelNone},
		"rv_normal":   {level: LevelNone},
		"syntax_low":  {level: LevelNone},
		// An echo without a finding: its LVEF alone, the measured one first, and none when that one cannot be read.
		"echo_sr_all_quiet":       {LevelNone, "echo-sr-measurements", "FEVG mesurée : 55 %", "Measured LVEF: 55%"},
		"echo_sr_lvef_only":       {LevelNone, "echo-sr-measurements", "FEVG mesurée : 55 %", "Measured LVEF: 55%"},
		"echo_sr_reduced_lvef":    {LevelAbnormal, "echo-sr-measurements", "FEVG mesurée : 35 %, estimation IA : ~58 %", "Measured LVEF: 35%, AI estimate: ~58%"},
		"echo_sr_unreadable_lvef": {level: LevelNone},
		"panecho_quiet":           {LevelNone, "PanEcho", quietFR, quietEN},
		"panecho_old_quiet":       {LevelNone, "PanEcho", quietFR, quietEN},
		"echoalign_quiet":         {LevelNone, "EchoAlign", quietFR, quietEN},
		"echo_both_quiet":         {LevelNone, "PanEcho", quietFR, quietEN},
		"panecho_sample":          {LevelAbnormal, "PanEcho", "Insuffisance mitrale modérée ou sévère", "Moderate or severe mitral regurgitation"},
		"echoalign_sample":        {LevelAbnormal, "EchoAlign", "Insuffisance mitrale modérée", "Moderate mitral regurgitation"},
		"echo_one_finding":        {LevelAbnormal, "EchoAlign", "Insuffisance mitrale modérée", "Moderate mitral regurgitation"},
		"echo_one_unreadable":     {level: LevelNone},
		"echo_sr":                 {LevelAbnormal, "echo-sr-measurements", "Sténose aortique sévère", "Severe AS"},
		"echo_sr_quiet_models":    {LevelAbnormal, "echo-sr-measurements", "Sténose aortique sévère", "Severe AS"},
		// An ECG is never called normal: what is not flagged is not excluded.
		"ecg_quiet": {level: LevelNone},
		"ecg_hcm":   {LevelAbnormal, "DeepECG-CLIP-DINOv3", "Cardiomyopathie hypertrophique suspectée", "Hypertrophic cardiomyopathy suspected"},
		"ecg_many":  {LevelAbnormal, "DeepECG-CLIP-DINOv3", "Occlusion coronarienne aiguë suspectée", "Acute coronary occlusion suspected"},
	}
	cases["syntax_high"] = cases["none_syntax_high"]
	require.ElementsMatch(t, slices.Collect(maps.Keys(exams.Cases)), slices.Collect(maps.Keys(cases)))
	for name, expected := range cases {
		t.Run(name, func(t *testing.T) {
			models, facts, sides := exams.exam(t, name)
			headline := HeadlineOf(models, facts, sides, true)

			fr, en := written(headline)
			require.Equal(t, []string{expected.level, expected.model, expected.fr, expected.en}, []string{headline.Level, headline.ModelName, fr, en})
			for _, line := range headline.Lines {
				require.False(t, line.Level == LevelAbnormal && headline.Level != LevelAbnormal)
				require.Contains(t, models, line.Source.ModelName)
				texts := []string{line.Topic.FR, line.Topic.EN, line.Text.FR, line.Text.EN, fr, en}
				if line.Topic == echoTopic { // the registry's own sentence, whole
					require.Regexp(t, `^Aucune anomalie signalée \((?:IA seule\) ; n'en exclut pas|IA seulement, aucune mesure lue ; n'en exclut pas\))$`, line.Text.FR)
					require.Regexp(t, `^No abnormality flagged \((?:AI only\); does not exclude one|AI only, no measurement read; does not exclude one\))$`, line.Text.EN)
					texts = []string{fr, en}
				}
				for _, text := range texts {
					require.NotRegexp(t, `(?i)anomalie détectée|abnormality detected`, fr+en)
					require.NotRegexp(t, `(?i)signal|flagged|par le modèle|by the model|\{|\.$|  `, text)
				}
				require.NotEmpty(t, line.Topic.FR+line.Text.FR)
				require.NotEmpty(t, line.Topic.EN+line.Text.EN)
			}

			// The same exam with a result left out is never called normal.
			partial := HeadlineOf(models, facts, sides, false)
			require.NotEqual(t, LevelNormal, partial.Level)
			if headline.Level == LevelAbnormal {
				require.Equal(t, headline.Text, partial.Text)
			} else {
				require.Nil(t, partial.Text)
			}
		})
	}
}

func TestLinesOfAnExam(t *testing.T) {
	exams := readHeadlineExams(t)
	for name, expected := range map[string][]string{
		"severe_all": {
			"abnormal|Coronaires|Sténose sévère de l'IVA proximale (~80 %)|Coronary arteries|Severe stenosis of the prox LAD (~80%)",
			"none|Occlusion chronique|Non détectée|Chronic occlusion|Not detected",
			"abnormal|Dissection spontanée|Suspectée|Spontaneous dissection|Suspected",
			"abnormal|Score SYNTAX|23 ou plus, score estimé : 27,0|SYNTAX score|23 or more, estimated score: 27.0",
			"abnormal|Ventricule gauche|FEVG ~30 %, réduite|Left ventricle|LVEF ~30%, reduced",
			"abnormal|Ventricule droit|Fonction systolique anormale|Right ventricle|Abnormal systolic function",
		},
		"none_all_quiet": {
			"normal|Coronaires|Pas de sténose significative|Coronary arteries|No significant stenosis",
			"none|Occlusion chronique|Non détectée|Chronic occlusion|Not detected",
			"none|Dissection spontanée|Non détectée|Spontaneous dissection|Not detected",
			"none|Score SYNTAX|Inférieur à 23, score estimé : 0,0|SYNTAX score|Under 23, estimated score: 0.0",
			"none|Ventricule gauche|FEVG ~55 %|Left ventricle|LVEF ~55%",
			"none|Ventricule droit|Fonction systolique : pas d'anomalie détectée|Right ventricle|Systolic function: no abnormality detected",
			"none|MACE à 1 an|Risque élevé (score combiné 0,71)|MACE at 1 year|High risk (combined score 0.71)",
		},
		"right_not_imaged": {
			"none|Coronaires|Coronaire droite non évaluée, pas de sténose significative à gauche|Coronary arteries|Right coronary not assessed, no significant stenosis on the left",
		},
		"right_not_imaged_lesion_left": {
			"abnormal|Coronaires|Sténose sévère de l'IVA proximale (~80 %)|Coronary arteries|Severe stenosis of the prox LAD (~80%)",
			"none|Coronaires|Coronaire droite non évaluée|Coronary arteries|Right coronary not assessed",
		},
		"left_not_imaged_lesion_right": {
			"abnormal|Coronaires|Sténose sévère de la CD moyenne (~80 %)|Coronary arteries|Severe stenosis of the mid RCA (~80%)",
			"none|Coronaires|Coronaire gauche non évaluée|Coronary arteries|Left coronary not assessed",
		},
		"sides_not_checked": {
			"none|Coronaires|Coronaires filmées non précisées|Coronary arteries|Imaged coronary arteries not stated",
		},
		"occluded": {
			"abnormal|Coronaires|Occlusion de la CD moyenne ; sténose sévère de l'IVA proximale (~80 %)|Coronary arteries|Occlusion of the mid RCA; severe stenosis of the prox LAD (~80%)",
			"none|Occlusion chronique|Non détectée|Chronic occlusion|Not detected",
		},
		"panecho_sample": {
			"none|Ventricule gauche|FEVG ~58 %|Left ventricle|LVEF ~58%",
			"abnormal|Ventricule gauche|Dilatation VG modérée ou sévère|Left ventricle|Moderate or severe LV dilation",
			"abnormal|Ventricule gauche|Fonction systolique VG légèrement réduite|Left ventricle|Mildly reduced LV systolic function",
			"abnormal|Ventricule gauche|Anomalie de la cinétique segmentaire|Left ventricle|Regional wall motion abnormality",
			"abnormal|Valve mitrale|Insuffisance mitrale modérée ou sévère|Mitral valve|Moderate or severe mitral regurgitation",
		},
		"echo_sr": {
			"none|Ventricule gauche|FEVG mesurée : 55 %|Left ventricle|Measured LVEF: 55%",
			"abnormal|Valve aortique|Sténose aortique sévère|Aortic valve|Severe AS",
		},
		"echo_sr_low_area_quiet_models": {
			"none|Ventricule gauche|FEVG mesurée : 55 %|Left ventricle|Measured LVEF: 55%",
			"abnormal|Valve aortique|Mesures discordantes : surface valvulaire sous 1,0 cm² sans vitesse ni gradient de sténose sévère|Aortic valve|Discordant measurements: valve area under 1.0 cm² without a velocity or gradient of severe stenosis",
			"none|Ventricule gauche|FEVG ~58 %|Left ventricle|LVEF ~58%",
			"none|Échocardiographie|Aucune anomalie signalée (IA seule) ; n'en exclut pas|Echocardiography|No abnormality flagged (AI only); does not exclude one",
		},
		"echo_sr_reduced_lvef": {
			"abnormal|Ventricule gauche|FEVG mesurée : 35 %, réduite|Left ventricle|Measured LVEF: 35%, reduced",
			"none|Ventricule gauche|FEVG ~58 %|Left ventricle|LVEF ~58%",
			"none|Ventricule gauche|FEVG ~58 %|Left ventricle|LVEF ~58%",
		},
		"echo_sr_unreadable_lvef": {
			"none|Ventricule gauche|FEVG mesurée illisible|Left ventricle|Measured LVEF unreadable",
			"none|Ventricule gauche|FEVG ~58 %|Left ventricle|LVEF ~58%",
			"none|Échocardiographie|Aucune anomalie signalée (IA seule) ; n'en exclut pas|Echocardiography|No abnormality flagged (AI only); does not exclude one",
		},
		"sides_not_stated": {"none|Coronaires|Coronaires filmées non précisées|Coronary arteries|Imaged coronary arteries not stated"},
		"sides_not_stated_lesions": { // four elements say it
			"abnormal|Coronaires|Sténose sévère de l'IVA proximale (~80 %)|Coronary arteries|Severe stenosis of the prox LAD (~80%)",
			"abnormal|Thrombus|CD moyenne|Thrombus|Mid RCA",
			"abnormal|Physiologie prédite (IVA)|FFR prédite 0,71 et iFR prédite 0,84 anormales|Predicted physiology (LAD)|Predicted FFR 0.71 and iFR 0.84 abnormal",
			"none|Coronaires|Coronaires filmées non précisées|Coronary arteries|Imaged coronary arteries not stated",
			"abnormal|Score SYNTAX|23 ou plus, score estimé : 27,0|SYNTAX score|23 or more, estimated score: 27.0",
		},
		"syntax_low": {
			"none|Score SYNTAX|Inférieur à 23, score estimé : 12,3|SYNTAX score|Under 23, estimated score: 12.3",
			"none|Coronaires|Coronaires filmées non précisées|Coronary arteries|Imaged coronary arteries not stated",
		},
		"unreadable": {}, "provisional": {},
	} {
		models, facts, sides := exams.exam(t, name)
		lines := []string{}
		for _, line := range HeadlineOf(models, facts, sides, true).Lines {
			lines = append(lines, strings.Join([]string{line.Level, line.Topic.FR, line.Text.FR, line.Topic.EN, line.Text.EN}, "|"))
		}
		require.Equal(t, expected, lines, name)
	}
}

// Any damage to what the lead model says takes the normal headline away.
func TestANormalHeadlineNeedsEveryVessel(t *testing.T) {
	exams := readHeadlineExams(t)
	models, facts, sides := exams.exam(t, "none")
	require.Equal(t, LevelNormal, HeadlineOf(models, facts, sides, true).Level)
	for index, fact := range facts {
		if !strings.Contains(fact.ID, ".vessel.") {
			continue
		}
		for name, damage := range map[string]func(*Fact){
			"missing":     func(fact *Fact) { fact.ID = "other" },
			"no value":    func(fact *Fact) { fact.Value = nil },
			"no segments": func(fact *Fact) { fact.Value = json.RawMessage(`{"segments":[]}`) },
			"new degree": func(fact *Fact) {
				fact.Value = json.RawMessage(strings.ReplaceAll(string(fact.Value), "not_flagged", "very_bad"))
			},
			"one unnamed": func(fact *Fact) {
				fact.Value = json.RawMessage(strings.Replace(string(fact.Value), `"segment":"`, `"segment":"x`, 1))
			},
			"other numbers": func(fact *Fact) {
				fact.Value = json.RawMessage(strings.Replace(string(fact.Value), `"percent":0`, `"percent":null`, 1))
			},
			"not assessed": func(fact *Fact) { fact.State = "not_assessed" },
		} {
			damaged := slices.Clone(facts)
			damage(&damaged[index])
			headline := HeadlineOf(models, damaged, sides, true)
			require.Nil(t, headline.Text, "%s %s", fact.ID, name)
			require.Equal(t, LevelNone, headline.Level, "%s %s", fact.ID, name)
		}
	}
	// A lead model with a result and no answer, beside one that found nothing.
	models, facts, sides = exams.exam(t, "panecho_quiet")
	require.Nil(t, HeadlineOf(append(models, "EchoAlign"), facts, sides, true).Text)
}

// The report names no finding, and the model still calls the function reduced.
func TestAnEchoThatContradictsItsConclusionIsNotQuiet(t *testing.T) {
	models, facts, sides := readHeadlineExams(t).exam(t, "panecho_quiet")
	for index := range facts {
		if facts[index].ID == "panecho.lv-systolic-function" {
			facts[index].Value = json.RawMessage(`"1"`)
		}
	}
	headline := HeadlineOf(models, facts, sides, true)
	fr, en := written(headline)
	require.Equal(t, LevelAbnormal, headline.Level)
	require.Equal(t, "Fonction systolique VG modérément ou sévèrement réduite", fr)
	require.Equal(t, "Moderately or severely reduced LV systolic function", en)
	require.Len(t, headline.Lines, 2) // the LVEF, and the function
}

func TestHeadlineElementsAreThoseOfTheModels(t *testing.T) {
	require.Empty(t, HeadlineElements([]string{"MedGemma", "DeepCORO-CTO"}))
	require.Equal(t, []string{"cathef-clip.lvef", "cathef-clip.reduced-ef"}, HeadlineElements([]string{"CathEF-CLIP", "MedGemma"}))
	headline := HeadlineOf([]string{"MedGemma"}, nil, CoronarySides{}, true)
	require.Nil(t, headline.Text)
	require.Equal(t, LevelNone, headline.Level)
	require.NotNil(t, headline.Lines)
}

// Whatever the vessel lines say, a side that was not read or not checked is never normal.
func TestANormalHeadlineNeedsBothSides(t *testing.T) {
	models, facts, _ := readHeadlineExams(t).exam(t, "none")
	require.True(t, CoronarySidesDecide(facts))
	for check, level := range map[string]string{
		`{"available":true,"left_runs":4,"right_runs":3,"not_assessed_side":null}`:                                         LevelNormal,
		`{"available":false,"left_runs":4,"right_runs":3,"not_assessed_side":null}`:                                        LevelNone,
		`{"available":true,"left_runs":4,"right_runs":0,"not_assessed_side":"right","not_assessed_segments":["prox_rca"]}`: LevelNone,
		`{"available":true,"left_runs":4,"right_runs":0,"not_assessed_side":null}`:                                         LevelNone,
		`{"available":true,"left_runs":4,"right_runs":3,"not_assessed_side":"left"}`:                                       LevelNone,
		`{"available":true,"left_runs":4,"right_runs":3,"not_assessed_side":"other"}`:                                      LevelNone,
		`{"available":true,"not_assessed_side":null}`:                                                                      LevelNone,
		`{"available":"yes"}`: LevelNone,
		`null`:                LevelNone,
	} {
		headline := HeadlineOf(models, facts, CoronarySidesOf(json.RawMessage(`{"predictions":{"side_check":`+check+`}}`)), true)
		require.Equal(t, level, headline.Level, check)
		require.Equal(t, level == LevelNormal, headline.Text != nil, check)
		for _, line := range headline.Lines {
			require.True(t, level == LevelNormal || line.Text != noStenosis && line.Level != LevelNormal, check)
		}
	}
	_, lesion, _ := readHeadlineExams(t).exam(t, "severe")
	require.False(t, CoronarySidesDecide(lesion))
	_, unread, _ := readHeadlineExams(t).exam(t, "unreadable")
	require.False(t, CoronarySidesDecide(unread))
}

// quietExams are an angiogram and an echocardiogram on which every model answered every
// element and found nothing.
func quietExams(t *testing.T) map[string]struct {
	models []string
	facts  []Fact
	sides  CoronarySides
} {
	t.Helper()
	exams := readHeadlineExams(t)
	quiet := map[string]struct {
		models []string
		facts  []Fact
		sides  CoronarySides
	}{}
	add := func(name string, facts []Fact, models []string, sides CoronarySides, change map[string]string) {
		for index := range facts {
			if value, found := change[facts[index].ID]; found {
				facts[index].State, facts[index].Reason, facts[index].Value = ElementAssessed, nil, json.RawMessage(value)
				facts[index].Sentence = &Text{FR: "Phrase : ~55 %.", EN: "Sentence: ~55%."}
			}
		}
		quiet[name] = struct {
			models []string
			facts  []Fact
			sides  CoronarySides
		}{models, facts, sides}
	}
	models, facts, sides := exams.exam(t, "none_all_quiet")
	add("angiogram", facts, models, sides, map[string]string{physiologyElement: `"not_abnormal"`})
	models, facts, _ = exams.exam(t, "echo_both_quiet")
	_, measured, _ := exams.exam(t, "echo_sr")
	add("echo", append(facts, measured...), append(models, "echo-sr-measurements"), CoronarySides{}, map[string]string{"echo-sr.as-grade": `"none"`})
	return quiet
}

// One rule: a headline without a finding needs every element of every model of the exam.
func TestAHeadlineWithoutAFindingNeedsEveryElement(t *testing.T) {
	reasoned := func(code, words string) func(*Fact) {
		return func(fact *Fact) {
			fact.Value = nil // Unmarshal writes into the bytes that the other exams share
			require.NoError(t, json.Unmarshal([]byte(`{"state":"not_assessed","value":null,"reason":{"code":"`+code+`","fr":"`+words+`","en":"`+words+`"}}`), fact))
			fact.Sentence = nil
		}
	}
	value := func(value string) func(*Fact) {
		return func(fact *Fact) { fact.Value = json.RawMessage(value) }
	}
	damages := map[string]func(*Fact){
		"removed":           func(fact *Fact) { *fact = Fact{ID: "other"} },
		"no value":          func(fact *Fact) { fact.Value = nil },
		"null":              value(`null`),
		"wrong type":        value(`{"a":1}`),
		"text":              value(`"new_value"`),
		"impossible number": value(`-7.5`),
		"list":              value(`["new_value"]`),
		"no sentence":       func(fact *Fact) { fact.Sentence = nil },
		"empty sentence":    func(fact *Fact) { fact.Sentence = &Text{} },
		"no source":         func(fact *Fact) { fact.Source = nil },
		"another model":     func(fact *Fact) { fact.Source.ModelName = "MedGemma" },
		"newer failed":      func(fact *Fact) { fact.Source.NewerRun = &NewerRun{Status: "failed"} },
		"newer running":     func(fact *Fact) { fact.Source.NewerRun = &NewerRun{Status: "running"} },
		"without a reason":  func(fact *Fact) { fact.State = "not_assessed" },
		"values that clash": reasoned("not_valid", "valeurs discordantes"),
		"unexpected unit":   reasoned("not_valid", "unité inattendue dans le rapport structuré"),
	}
	for _, code := range strings.Fields("not_imaged value_missing value_unreadable not_in_this_version version_not_declared sides_not_stated " +
		"provisional_result latest_run_failed run_in_progress no_result model_not_available unknown_element new_code") {
		damages[code] = reasoned(code, "aucune valeur dans le résultat")
	}
	asked := []string{}
	for name, exam := range quietExams(t) {
		whole := HeadlineOf(exam.models, exam.facts, exam.sides, true)
		require.NotNil(t, whole.Text, name)
		require.Equal(t, map[string]string{"angiogram": LevelNormal, "echo": LevelNone}[name], whole.Level)
		ids := HeadlineElements(exam.models)
		asked = append(asked, ids...)
		for index, fact := range exam.facts {
			require.Contains(t, ids, fact.ID)
			for damage, change := range damages {
				if fact.ID == physiologyElement && damage == "value_missing" {
					continue // harmless: see below
				}
				damaged := slices.Clone(exam.facts)
				source := *fact.Source
				damaged[index].Source = &source
				change(&damaged[index])
				headline := HeadlineOf(exam.models, damaged, exam.sides, true)
				require.NotEqual(t, LevelNormal, headline.Level, "%s %s", fact.ID, damage)
				require.True(t, headline.Text == nil || headline.Level == LevelAbnormal, "%s %s", fact.ID, damage)
			}
		}
		require.Len(t, exam.facts, len(ids))
		require.Equal(t, whole, HeadlineOf(exam.models, exam.facts, exam.sides, true)) // no damage leaked into another
	}
	// Every model is in the table, but the ECG, which is never quiet.
	for _, model := range headlineModels {
		for _, element := range model.elements {
			require.True(t, slices.Contains(asked, element.id) || model.name == "DeepECG-CLIP-DINOv3", element.id)
		}
	}
}

// What the exam does not have hides nothing, in the words of the registry only.
func TestAnElementWithNothingToReadIsHarmless(t *testing.T) {
	exams := quietExams(t)
	without := func(exam string, sides CoronarySides, ids, code, words string) Headline {
		facts := slices.Clone(exams[exam].facts)
		for index := range facts {
			if slices.Contains(strings.Fields(ids), facts[index].ID) {
				facts[index].Value = nil
				require.NoError(t, json.Unmarshal([]byte(`{"state":"not_assessed","sentence":null,"value":null,"reason":{"code":"`+code+`","fr":"`+words+`"}}`), &facts[index]))
			}
		}
		return HeadlineOf(exams[exam].models, facts, sides, true)
	}
	both := exams["angiogram"].sides
	require.Equal(t, LevelNormal, without("angiogram", both, "cathef-clip.lvef cathef-clip.reduced-ef", "not_valid", noLeftRun).Level)
	require.Equal(t, LevelNormal, without("angiogram", both, "deeprv-clip.rv-function", "not_valid", noCoronaryRun).Level)
	require.NotNil(t, without("echo", both, measuredLVEF, "not_valid", noMeasure).Text)
	require.NotNil(t, without("echo", both, "echo-sr.as-grade", "not_valid", noDoppler).Text)

	// No predicted physiology in the result, or one that was not given.
	require.Equal(t, LevelNormal, without("angiogram", both, physiologyElement, "value_missing", "").Level)
	for predictions, level := range map[string]string{
		`"lad_physiology":null`:                             LevelNormal,
		`"lad_physiology":{"ffr":null,"ffr_abnormal":null}`: LevelNormal,
		`"lad_physiology":{"ffr":null,"ffr_abnormal":true}`: LevelNone,
		`"lad_physiology":{"ifr":0.8}`:                      LevelNone,
		`"lad_physiology":"abnormal"`:                       LevelNone,
		`"final_reading":{"physiology":{"call":"x"}}`:       LevelNone,
	} {
		sides := CoronarySidesOf(json.RawMessage(`{"predictions":{"side_check":{"available":true,"left_runs":4,"right_runs":3},` + predictions + `}}`))
		require.Equal(t, level, without("angiogram", sides, physiologyElement, "value_missing", "").Level, predictions)
	}

	// The right side has no video: the SYNTAX score has no value either, and the headline says the side.
	oneSide := CoronarySidesOf(json.RawMessage(`{"predictions":{"side_check":{"available":true,"left_runs":4,"right_runs":0,"not_assessed_side":"right",
		"not_assessed_segments":["prox_rca","mid_rca","dist_rca","pda","posterolateral"]}}}`))
	headline := without("angiogram", oneSide, "deepcoro-jepa.vessel.rca deepcoro-syntax.band", notImagedCode, "")
	require.Equal(t, LevelNone, headline.Level)
	require.NotNil(t, headline.Text)
	require.Contains(t, headline.Text.FR, "Coronaire droite non évaluée")
}

// A finding stands whatever else could not be read, with or without its words.
func TestAFindingAlwaysSurfaces(t *testing.T) {
	exam := quietExams(t)["angiogram"]
	with := func(change func(facts map[string]*Fact)) (string, string, string) {
		facts, known := slices.Clone(exam.facts), map[string]*Fact{}
		for index := range facts {
			known[facts[index].ID] = &facts[index]
		}
		change(known)
		headline := HeadlineOf(exam.models, facts, exam.sides, true)
		fr, en := written(headline)
		return headline.Level, fr, en
	}
	const lvef, call = "cathef-clip.lvef", "cathef-clip.reduced-ef"
	noNumber := func(facts map[string]*Fact) {
		facts[lvef].State, facts[lvef].Sentence, facts[lvef].Value = "not_assessed", nil, nil
	}
	discordance := &Text{FR: "Discordance du modèle.", EN: "The model disagrees with itself."}
	for name, expected := range map[string]struct {
		fr, en string
		change func(facts map[string]*Fact)
	}{
		"reduced without a number": {"FEVG réduite", "Reduced LVEF", func(facts map[string]*Fact) {
			noNumber(facts)
			facts[call].Value = json.RawMessage(`"reduced"`)
		}},
		"reduced and contradicting, without a number": {"FEVG réduite, le modèle se contredit", "Reduced LVEF, the model disagrees with itself", func(facts map[string]*Fact) {
			noNumber(facts)
			facts[call].Value, facts[call].Sentence = json.RawMessage(`"reduced"`), discordance
		}},
		"contradicting, without a number": {"FEVG, le modèle se contredit", "LVEF, the model disagrees with itself", func(facts map[string]*Fact) {
			noNumber(facts)
			facts[call].Sentence = discordance
		}},
		"contradicting in English": {"FEVG ~55 %, le modèle se contredit", "LVEF ~55%, the model disagrees with itself", func(facts map[string]*Fact) {
			facts[call].Sentence = &Text{EN: discordance.EN}
		}},
		"contradicting, said by the number only": {"FEVG ~55 %, le modèle se contredit", "LVEF ~55%, the model disagrees with itself", func(facts map[string]*Fact) {
			facts[lvef].Sentence = &Text{FR: facts[lvef].Sentence.FR + " " + discordance.FR, EN: facts[lvef].Sentence.EN + " " + discordance.EN}
			facts[call].Value = json.RawMessage(`"new_value"`)
		}},
		"dissection without a sentence": {"Dissection coronarienne spontanée suspectée", "Spontaneous coronary artery dissection suspected", func(facts map[string]*Fact) {
			facts["deepcoro-scad.suspected"].Value, facts["deepcoro-scad.suspected"].Sentence = json.RawMessage(`true`), nil
		}},
		"thrombus without a sentence": {"Thrombus : anomalie détectée", "Thrombus: abnormality detected", func(facts map[string]*Fact) {
			facts["deepcoro-jepa.thrombus-segments"].Value, facts["deepcoro-jepa.thrombus-segments"].Sentence = json.RawMessage(`["mid_rca"]`), nil
		}},
	} {
		level, fr, en := with(expected.change)
		require.Equal(t, []string{LevelAbnormal, expected.fr, expected.en}, []string{level, fr, en}, name)
	}
	require.Empty(t, capitalized(""))
	require.Empty(t, uncapitalized(""))
}

// The measured LVEF leads the estimate, and either makes the exam abnormal. A number stands
// beside a word only when one line gives both.
func TestTheLVEFOfAnEcho(t *testing.T) {
	const unreadable = "présente mais illisible, à vérifier dans le rapport d'échographie"
	line := func(fr, en string) string {
		return `[{"fr":"Ventricule gauche — ` + fr + `","en":"Left ventricle — ` + en + `"}]`
	}
	for name, expected := range map[string]struct{ estimate, measured, class, conclusion, level, fr, en string }{
		"estimate alone":                {estimate: "58", level: LevelNone, fr: "FEVG ~58 %", en: "LVEF ~58%"},
		"at the cut-off":                {estimate: "50", level: LevelNone, fr: "FEVG ~50 %", en: "LVEF ~50%"},
		"under it":                      {estimate: "49", level: LevelAbnormal, fr: "FEVG ~49 %, réduite", en: "LVEF ~49%, reduced"},
		"measured":                      {estimate: "58", measured: "55 %", level: LevelNone, fr: "FEVG mesurée : 55 %", en: "Measured LVEF: 55%"},
		"measured at the cut-off":       {estimate: "58", measured: "50 %", level: LevelNone, fr: "FEVG mesurée : 50 %", en: "Measured LVEF: 50%"},
		"measured under it":             {estimate: "58", measured: "49,5 %", level: LevelAbnormal, fr: "FEVG mesurée : 49,5 %, estimation IA : ~58 %", en: "Measured LVEF: 49.5%, AI estimate: ~58%"},
		"both reduced":                  {estimate: "38", measured: "35 %", level: LevelAbnormal, fr: "FEVG mesurée : 35 %, réduite", en: "Measured LVEF: 35%, reduced"},
		"measured normal, estimate not": {estimate: "38", measured: "55 %", level: LevelAbnormal, fr: "FEVG mesurée : 55 %, estimation IA : ~38 %", en: "Measured LVEF: 55%, AI estimate: ~38%"},
		"measured unreadable":           {estimate: "58", measured: unreadable, level: LevelNone},
		"measured unreadable, reduced":  {estimate: "38", measured: unreadable, level: LevelAbnormal, fr: "FEVG ~38 %, réduite", en: "LVEF ~38%, reduced"},
		"line of the estimate": {estimate: "38", conclusion: line("FEVG modérément réduite (estimation IA : 38 % ± 9,7)", "Moderately reduced LVEF (AI estimate: 38 % ± 9.7)"),
			level: LevelAbnormal, fr: "FEVG ~38 %, modérément réduite", en: "LVEF ~38%, moderately reduced"},
		"line of the estimate, measured normal": {estimate: "38", measured: "55 %", conclusion: line("FEVG modérément réduite (estimation IA : 38 ± 10 %)", "Moderately reduced LVEF (AI estimate: 38 ± 10%)"),
			level: LevelAbnormal, fr: "FEVG mesurée : 55 %, estimation IA : ~38 %", en: "Measured LVEF: 55%, AI estimate: ~38%"},
		"line of the estimate, measured reduced": {estimate: "25", measured: "45 %", conclusion: line("FEVG sévèrement réduite (estimation IA : 25 % ± 9,7)", "Severely reduced LVEF (AI estimate: 25 % ± 9.7)"),
			level: LevelAbnormal, fr: "FEVG mesurée : 45 %, estimation IA : ~25 %, réduite", en: "Measured LVEF: 45%, AI estimate: ~25%, reduced"},
		"line of the measured": {estimate: "58", conclusion: line("FEVG légèrement réduite (mesuré : SGL -12,1 % ; FEVG 45 %)", "Mildly reduced LVEF (measured: GLS -12.1 %; LVEF 45 %)"),
			level: LevelAbnormal, fr: "FEVG mesurée : 45 %, légèrement réduite", en: "Measured LVEF: 45%, mildly reduced"},
		"line with another number": {estimate: "58", conclusion: line("FEVG légèrement réduite (mesuré : SGL -12,1 %)", "Mildly reduced LVEF (measured: GLS -12.1 %)"),
			level: LevelAbnormal, fr: "FEVG légèrement réduite", en: "Mildly reduced LVEF"},
		"line with another unit": {estimate: "58", conclusion: line("FEVG légèrement réduite (mesuré : 4,2 m/s)", "Mildly reduced LVEF (measured: 4.2 m/s)"),
			level: LevelAbnormal, fr: "FEVG légèrement réduite", en: "Mildly reduced LVEF"},
		"line with two numbers": {estimate: "58", conclusion: line("FEVG légèrement réduite (mesuré : 45 %)", "Mildly reduced LVEF (measured: 54%)"),
			level: LevelAbnormal, fr: "FEVG légèrement réduite", en: "Mildly reduced LVEF"},
		"line with a probability": {estimate: "58", conclusion: line("Fonction systolique VG modérément réduite (estimation IA, 36 %)", "Moderately reduced LV systolic function (AI estimate, 36 %)"),
			level: LevelAbnormal, fr: "Fonction systolique VG modérément réduite", en: "Moderately reduced LV systolic function"},
		"class": {estimate: "58", class: "0", level: LevelAbnormal, fr: "Fonction systolique VG légèrement réduite", en: "Mildly reduced LV systolic function"},
	} {
		models, facts, sides := readHeadlineExams(t).exam(t, "panecho_quiet")
		for index := range facts {
			fact := &facts[index]
			switch {
			case fact.ID == "panecho.lvef":
				besideFR, besideEN := "", ""
				if expected.measured != "" {
					besideFR = " (valeur mesurée à l'échographie : " + expected.measured + ")"
					besideEN = " (measured by echo: " + strings.NewReplacer(" %", "%", ",", ".").Replace(expected.measured) + ")"
				}
				fact.Value = json.RawMessage(expected.estimate)
				fact.Sentence = &Text{FR: "FEVG à l'échographie, estimation par IA : ~" + expected.estimate + " %" + besideFR + ".", EN: "LVEF from the echo, AI estimate: ~" + expected.estimate + "%" + besideEN + "."}
			case fact.ID == "panecho.lv-systolic-function" && expected.class != "":
				fact.Value = json.RawMessage(`"` + expected.class + `"`)
			case fact.ID == "panecho.conclusion" && expected.conclusion != "":
				fact.Value, fact.Sentence = json.RawMessage(expected.conclusion), &Text{FR: "Lignes.", EN: "Lines."}
			}
		}
		headline := HeadlineOf(models, facts, sides, true)
		fr, en := written(headline)
		require.Equal(t, []string{expected.level, expected.fr, expected.en}, []string{headline.Level, fr, en}, name)
	}
}

// Two LVEF values that do not say the same are both in the headline; otherwise it has the one
// that a report takes. Values are given as model: number.
func TestTheHeadlineSaysTwoLVEFs(t *testing.T) {
	const sr, pan, align, cath = "echo-sr-measurements", "PanEcho", "EchoAlign", "CathEF-CLIP"
	elements := map[string]string{sr: measuredLVEF, pan: "panecho.lvef", align: "echoalign.lvef", cath: "cathef-clip.lvef"}
	fact := func(model, id, value, fr, en string) Fact {
		return Fact{ID: id, State: ElementAssessed, Source: &FactSource{ModelName: model, JobID: "job-" + model}, Value: json.RawMessage(value), Sentence: &Text{FR: fr, EN: en}}
	}
	line := func(place, finding, english string) string {
		return `[{"fr":"` + place + ` — ` + finding + `","en":"Place — ` + english + `"}]`
	}
	severe := line("Ventricule gauche", "Fonction systolique VG sévèrement réduite (estimation IA, 71 %)", "Severely reduced LV systolic function (AI estimate, 71 %)")
	mitral := line("Valve mitrale", "Insuffisance mitrale sévère (estimation IA, 90 %)", "Severe mitral regurgitation (AI estimate, 90 %)")
	for name, expected := range map[string]struct {
		values               map[string]string
		conclusion           string // of EchoAlign
		level, model, fr, en string
	}{
		"demo":                          {map[string]string{pan: "34", align: "20"}, "", LevelAbnormal, pan, "FEVG ~20 % ou ~34 % selon le modèle, réduite", "LVEF ~20% or ~34% depending on the model, reduced"},
		"the other way":                 {map[string]string{pan: "20", align: "34"}, "", LevelAbnormal, pan, "FEVG ~20 % ou ~34 % selon le modèle, réduite", "LVEF ~20% or ~34% depending on the model, reduced"},
		"10 points":                     {map[string]string{pan: "30", align: "40"}, "", LevelAbnormal, pan, "FEVG ~30 % ou ~40 % selon le modèle, réduite", "LVEF ~30% or ~40% depending on the model, reduced"},
		"9 points":                      {map[string]string{pan: "31", align: "40"}, "", LevelAbnormal, pan, "FEVG ~31 %, réduite", "LVEF ~31%, reduced"},
		"9 points, the other way":       {map[string]string{pan: "40", align: "31"}, "", LevelAbnormal, pan, "FEVG ~40 %, réduite", "LVEF ~40%, reduced"},
		"two sides":                     {map[string]string{pan: "50", align: "49"}, "", LevelAbnormal, pan, "FEVG ~49 % ou ~50 % selon le modèle", "LVEF ~49% or ~50% depending on the model"},
		"both normal, near":             {map[string]string{pan: "55", align: "64"}, "", LevelNone, pan, "FEVG ~55 %", "LVEF ~55%"},
		"both normal, far":              {map[string]string{pan: "65", align: "55"}, "", LevelNone, pan, "FEVG ~55 % ou ~65 % selon le modèle", "LVEF ~55% or ~65% depending on the model"},
		"the same":                      {map[string]string{pan: "34", align: "34"}, "", LevelAbnormal, pan, "FEVG ~34 %, réduite", "LVEF ~34%, reduced"},
		"one model":                     {map[string]string{align: "20"}, "", LevelAbnormal, align, "FEVG ~20 %, réduite", "LVEF ~20%, reduced"},
		"function without a number":     {map[string]string{pan: "34", align: "20"}, severe, LevelAbnormal, pan, "FEVG ~20 % ou ~34 % selon le modèle, réduite", "LVEF ~20% or ~34% depending on the model, reduced"},
		"function, both numbers normal": {map[string]string{pan: "65", align: "55"}, severe, LevelAbnormal, align, "Fonction systolique VG sévèrement réduite", "Severely reduced LV systolic function"},
		"a worse finding":               {map[string]string{pan: "34", align: "20"}, mitral, LevelAbnormal, align, "Insuffisance mitrale sévère", "Severe mitral regurgitation"},
		"a finding, both normal":        {map[string]string{pan: "65", align: "55"}, mitral, LevelAbnormal, align, "Insuffisance mitrale sévère", "Severe mitral regurgitation"},
		"not a possible value":          {map[string]string{pan: "34", align: "150"}, "", LevelAbnormal, pan, "FEVG ~34 %, réduite", "LVEF ~34%, reduced"},
		"measured, far":                 {map[string]string{sr: "35", pan: "48"}, "", LevelAbnormal, sr, "FEVG mesurée : 35 %, estimation IA : ~48 %, réduite", "Measured LVEF: 35%, AI estimate: ~48%, reduced"},
		"measured, near":                {map[string]string{sr: "35", pan: "38", align: "41"}, "", LevelAbnormal, sr, "FEVG mesurée : 35 %, réduite", "Measured LVEF: 35%, reduced"},
		"measured, both normal, far":    {map[string]string{sr: "70", align: "55"}, "", LevelNone, sr, "FEVG mesurée : 70 %, estimation IA : ~55 %", "Measured LVEF: 70%, AI estimate: ~55%"},
		"measured, two estimates":       {map[string]string{sr: "55", pan: "58", align: "45"}, "", LevelAbnormal, sr, "FEVG mesurée : 55 %, estimations IA : ~45 % ou ~58 %", "Measured LVEF: 55%, AI estimates: ~45% or ~58%"},
		"angiogram and echo":            {map[string]string{cath: "45", pan: "55"}, "", LevelAbnormal, pan, "FEVG ~45 % ou ~55 % selon le modèle", "LVEF ~45% or ~55% depending on the model"},
		"angiogram and echo, reduced":   {map[string]string{cath: "30", align: "42"}, "", LevelAbnormal, align, "FEVG ~30 % ou ~42 % selon le modèle, réduite", "LVEF ~30% or ~42% depending on the model, reduced"},
		"angiogram and measured":        {map[string]string{cath: "30", sr: "60"}, "", LevelAbnormal, sr, "FEVG mesurée : 60 %, estimation IA : ~30 %", "Measured LVEF: 60%, AI estimate: ~30%"},
		"three models":                  {map[string]string{cath: "30", pan: "42", align: "38"}, "", LevelAbnormal, pan, "FEVG ~30 %, ~38 % ou ~42 % selon le modèle, réduite", "LVEF ~30%, ~38% or ~42% depending on the model, reduced"},
	} {
		models, facts := []string{}, []Fact{}
		for model, value := range expected.values {
			models = append(models, model)
			sign := "~"
			if model == sr {
				sign = ""
				noStenosis := fact(model, "echo-sr.as-grade", `"none"`, "Pas de sténose aortique au Doppler (mesurée).", "No AS by Doppler (measured).")
				facts = append(facts, noStenosis)
			}
			facts = append(facts, fact(model, elements[model], value, "FEVG : "+sign+value+" %.", "LVEF: "+sign+value+"%."))
			switch model {
			case cath:
				call := map[bool]string{true: `"reduced"`, false: `"preserved"`}[value < "40"]
				facts = append(facts, fact(model, "cathef-clip.reduced-ef", call, "Appel.", "Call."))
			case pan:
				facts = append(facts, fact(model, "panecho.lv-systolic-function", `"2"`, "Fonction.", "Function."), fact(model, "panecho.conclusion", `[]`, "Aucune anomalie.", "None."))
			case align:
				conclusion := expected.conclusion
				if conclusion == "" {
					conclusion = `[]`
				}
				facts = append(facts, fact(model, "echoalign.lv-systolic-function", `"normal"`, "Fonction.", "Function."), fact(model, "echoalign.conclusion", conclusion, "Aucune anomalie.", "None."))
			}
		}
		headline := HeadlineOf(models, facts, CoronarySides{}, true)
		fr, en := written(headline)
		require.Equal(t, []string{expected.level, expected.model, expected.fr, expected.en}, []string{headline.Level, headline.ModelName, fr, en}, name)
		for _, line := range headline.Lines { // each stays the one of its model
			require.NotContains(t, line.Text.FR, "selon le modèle", name)
		}
		if name == "demo" {
			require.Len(t, headline.Lines, 2)
			require.Equal(t, "FEVG ~34 %, réduite", headline.Lines[0].Text.FR)
			require.Equal(t, "FEVG ~20 %, réduite", headline.Lines[1].Text.FR)
		}
		// A result left out takes the quiet headline away, two values or not.
		if expected.level == LevelNone {
			require.Nil(t, HeadlineOf(models, facts, CoronarySides{}, false).Text, name)
		}
	}
}

// The LVEF of the headline when the values agree: a measured line before an estimate, the more
// severe of the measured ones with its note, PanEcho before EchoAlign between estimates. An
// impossible or unreadable measured value is not printed and counts for no difference.
func TestWhichLVEFLeads(t *testing.T) {
	const sr, pan, align = "echo-sr-measurements", "PanEcho", "EchoAlign"
	graded := func(wordFR, howFR, wordEN, howEN string) string {
		return `[{"fr":"Ventricule gauche — FEVG ` + wordFR + ` réduite ` + howFR + `","en":"Left ventricle — ` + wordEN + ` reduced LVEF ` + howEN + `"}]`
	}
	severe := graded("sévèrement", "(mesuré : FEVG 25 %)", "Severely", "(measured: LVEF 25 %)")
	severeAI := graded("sévèrement", "(estimation IA : 28 % ± 9,7)", "Severely", "(AI estimate: 28 % ± 9.7)")
	const noteFR, noteEN = " (discordant : non signalé par l'estimation IA)", " (discordant: not flagged by the AI estimate)"
	type run struct{ number, beside, conclusion string } // beside: the measured value in its sentence
	for name, expected := range map[string]struct {
		runs                 map[string]run
		level, model, fr, en string
	}{
		"measured, severe in the report": {map[string]run{sr: {number: "25"}, pan: {"28", "25", severe}}, LevelAbnormal, pan,
			"FEVG mesurée : 25 %, sévèrement réduite", "Measured LVEF: 25%, severely reduced"},
		"one model, measured in its report only": {map[string]run{pan: {number: "25", conclusion: graded("sévèrement", "(mesuré : SGL -12,1 % ; FEVG 25 %)", "Severely", "(measured: GLS -12.1 %; LVEF 25 %)")}}, LevelAbnormal, pan,
			"FEVG mesurée : 25 %, sévèrement réduite", "Measured LVEF: 25%, severely reduced"},
		"the second model has the measured line": {map[string]run{pan: {number: "28"}, align: {number: "27", conclusion: severe}}, LevelAbnormal, align,
			"FEVG mesurée : 25 %, sévèrement réduite", "Measured LVEF: 25%, severely reduced"},
		"measured in a report only, estimates far apart": {map[string]run{pan: {number: "20"}, align: {number: "34", conclusion: severe}}, LevelAbnormal, align,
			"FEVG mesurée : 25 %, sévèrement réduite", "Measured LVEF: 25%, severely reduced"},
		"a note is kept": {map[string]run{sr: {number: "45"}, pan: {"49", "45", graded("légèrement", "(mesuré : FEVG 45 %)"+noteFR, "Mildly", "(measured: LVEF 45 %)"+noteEN)}}, LevelAbnormal, pan,
			"FEVG mesurée : 45 %, légèrement réduite (discordant avec l'estimation IA)", "Measured LVEF: 45%, mildly reduced (discordant with the AI estimate)"},
		"another note is kept": {map[string]run{sr: {number: "35"}, pan: {"38", "35", graded("modérément", "(mesuré : FEVG 35 %) (mesures discordantes)", "Moderately", "(measured: LVEF 35 %) (discordant measurements)")}}, LevelAbnormal, pan,
			"FEVG mesurée : 35 %, modérément réduite (mesures discordantes)", "Measured LVEF: 35%, moderately reduced (discordant measurements)"},
		"two measured values, the lower": {map[string]run{sr: {number: "38"}, pan: {"36", "38", graded("modérément", "(mesuré : FEVG 35 %)", "Moderately", "(measured: LVEF 35 %)")}}, LevelAbnormal, pan,
			"FEVG mesurée : 35 %, modérément réduite", "Measured LVEF: 35%, moderately reduced"},
		"two measured values, the lower first": {map[string]run{sr: {number: "35"}, pan: {"36", "35", graded("modérément", "(mesuré : FEVG 38 %)", "Moderately", "(measured: LVEF 38 %)")}}, LevelAbnormal, sr,
			"FEVG mesurée : 35 %, réduite", "Measured LVEF: 35%, reduced"},
		"measured before a severe estimate": {map[string]run{sr: {number: "31"}, pan: {"28", "31", severeAI}}, LevelAbnormal, sr,
			"FEVG mesurée : 31 %, réduite", "Measured LVEF: 31%, reduced"},
		"estimates: PanEcho first": {map[string]run{pan: {number: "32"}, align: {number: "28", conclusion: severeAI}}, LevelAbnormal, pan,
			"FEVG ~32 %, réduite", "LVEF ~32%, reduced"},

		"estimate 0":                         {map[string]run{pan: {number: "0"}}, LevelNone, "", "", ""},
		"estimate 150":                       {map[string]run{pan: {number: "150"}}, LevelNone, "", "", ""},
		"estimate 0, the other reduced":      {map[string]run{pan: {number: "0"}, align: {number: "34"}}, LevelAbnormal, align, "FEVG ~34 %, réduite", "LVEF ~34%, reduced"},
		"estimate 0, measured":               {map[string]run{sr: {number: "35"}, pan: {number: "0"}}, LevelAbnormal, sr, "FEVG mesurée : 35 %, réduite", "Measured LVEF: 35%, reduced"},
		"measured 150, reduced estimate":     {map[string]run{sr: {number: "150"}, pan: {"34", "150", ""}}, LevelAbnormal, pan, "FEVG ~34 %, réduite", "LVEF ~34%, reduced"},
		"measured 150, normal estimate":      {map[string]run{sr: {number: "150"}, pan: {"58", "150", ""}}, LevelNone, "", "", ""},
		"measured 150 beside the estimate":   {map[string]run{pan: {"58", "150", ""}}, LevelNone, "", "", ""},
		"measured 150 in the record only":    {map[string]run{sr: {number: "150"}, pan: {number: "58"}}, LevelNone, "", "", ""},
		"measured 0":                         {map[string]run{sr: {number: "0"}, pan: {"58", "0", ""}}, LevelNone, "", "", ""},
		"measured 0, beside only":            {map[string]run{pan: {"34", "0", ""}}, LevelAbnormal, pan, "FEVG ~34 %, réduite", "LVEF ~34%, reduced"},
		"measured 150, estimates far apart":  {map[string]run{sr: {number: "150"}, pan: {"34", "150", ""}, align: {"20", "150", ""}}, LevelAbnormal, pan, "FEVG ~20 % ou ~34 % selon le modèle, réduite", "LVEF ~20% or ~34% depending on the model, reduced"},
		"measured 150, alone":                {map[string]run{sr: {number: "150"}}, LevelNone, "", "", ""},
		"measured 100":                       {map[string]run{sr: {number: "100"}}, LevelNone, sr, "FEVG mesurée : 100 %", "Measured LVEF: 100%"},
		"measured 150 in a conclusion line":  {map[string]run{pan: {number: "58", conclusion: graded("légèrement", "(mesuré : FEVG 150 %)", "Mildly", "(measured: LVEF 150 %)")}}, LevelAbnormal, pan, "FEVG légèrement réduite", "Mildly reduced LVEF"},
		"measured unreadable, far estimates": {map[string]run{pan: {"34", "présente mais illisible", ""}, align: {"20", "présente mais illisible", ""}}, LevelAbnormal, pan, "FEVG ~20 % ou ~34 % selon le modèle, réduite", "LVEF ~20% or ~34% depending on the model, reduced"},
	} {
		models, facts := []string{}, []Fact{}
		for model, run := range expected.runs {
			models = append(models, model)
			add := func(id, value, fr, en string) {
				facts = append(facts, Fact{ID: id, State: ElementAssessed, Source: &FactSource{ModelName: model, JobID: "job-" + model}, Value: json.RawMessage(value), Sentence: &Text{FR: fr, EN: en}})
			}
			if model == sr {
				add(measuredLVEF, run.number, "FEVG mesurée à l'échographie : "+run.number+" %.", "LVEF measured by echo: "+run.number+"%.")
				add("echo-sr.as-grade", `"none"`, "Pas de sténose aortique au Doppler (mesurée).", "No AS by Doppler (measured).")
				continue
			}
			besideFR, besideEN := "", ""
			if run.beside != "" {
				percentFR, percentEN := " %", "%"
				if strings.Contains(run.beside, "illisible") {
					percentFR, percentEN = "", ""
				}
				besideFR, besideEN = " (valeur mesurée à l'échographie : "+run.beside+percentFR+")", " (measured by echo: "+run.beside+percentEN+")"
			}
			prefix, normal, conclusion := "panecho", `"2"`, run.conclusion
			if model == align {
				prefix, normal = "echoalign", `"normal"`
			}
			if conclusion == "" {
				conclusion = `[]`
			}
			add(prefix+".lvef", run.number, "FEVG à l'échographie, estimation par IA : ~"+run.number+" %"+besideFR+".", "LVEF from the echo, AI estimate: ~"+run.number+"%"+besideEN+".")
			add(prefix+".lv-systolic-function", normal, "Fonction.", "Function.")
			add(prefix+".conclusion", conclusion, "Conclusion.", "Conclusion.")
		}
		headline := HeadlineOf(models, facts, CoronarySides{}, true)
		fr, en := written(headline)
		assert.Equal(t, []string{expected.level, expected.model, expected.fr, expected.en}, []string{headline.Level, headline.ModelName, fr, en}, name)
		for _, line := range headline.Lines {
			assert.NotRegexp(t, `150|\b0 ?%`, line.Text.FR+line.Text.EN, name)
		}
	}
}

// The LVEF competes once, with the severity that its lines give it and not with that of its words.
func TestTheLeadingLVEFHidesNoWorseFinding(t *testing.T) {
	const sr, pan, align, cath = "echo-sr-measurements", "PanEcho", "EchoAlign", "CathEF-CLIP"
	const mildMeasured = `{"fr":"Ventricule gauche — FEVG légèrement réduite (mesuré : FEVG 45 %)","en":"Left ventricle — Mildly reduced LVEF (measured: LVEF 45 %)"}`
	const mildEstimate = `{"fr":"Ventricule gauche — FEVG légèrement réduite (estimation IA : 45 % ± 9,7)","en":"Left ventricle — Mildly reduced LVEF (AI estimate: 45 % ± 9.7)"}`
	const severeEstimate = `{"fr":"Ventricule gauche — FEVG sévèrement réduite (estimation IA : 28 % ± 9,7)","en":"Left ventricle — Severely reduced LVEF (AI estimate: 28 % ± 9.7)"}`
	const severeFunction = `{"fr":"Ventricule gauche — Fonction systolique VG sévèrement réduite (estimation IA, 71 %)","en":"Left ventricle — Severely reduced LV systolic function (AI estimate, 71 %)"}`
	mitral := func(fr, en string) string {
		return `{"fr":"Valve mitrale — Insuffisance mitrale ` + fr + ` (estimation IA, 90 %)","en":"Mitral valve — ` + en + ` mitral regurgitation (AI estimate, 90 %)"}`
	}
	severeMitral := mitral("sévère", "Severe")
	type run struct{ lvef, beside, conclusion, stenosis string }
	for name, expected := range map[string]struct {
		runs          map[string]run
		model, fr, en string
	}{
		"mild measured, moderate stenosis": {map[string]run{sr: {lvef: "45", stenosis: "moderate"}, pan: {"48", "45", mildMeasured, ""}}, sr,
			"Sténose aortique modérée", "Moderate AS"},
		"mild measured, moderate or severe regurgitation": {map[string]run{sr: {lvef: "45", stenosis: "none"}, pan: {"48", "45", mildMeasured + "," + mitral("modérée ou sévère", "Moderate or severe"), ""}}, pan,
			"Insuffisance mitrale modérée ou sévère", "Moderate or severe mitral regurgitation"},
		"mild measured, severe estimate, severe regurgitation": {map[string]run{pan: {"28", "", severeEstimate + "," + severeMitral, ""}, align: {"34", "", mildMeasured, ""}}, pan,
			"Insuffisance mitrale sévère", "Severe mitral regurgitation"},
		"mild measured, mild regurgitation": {map[string]run{sr: {lvef: "45", stenosis: "none"}, pan: {"48", "45", mildMeasured + "," + mitral("légère", "Mild"), ""}}, pan,
			"FEVG mesurée : 45 %, légèrement réduite", "Measured LVEF: 45%, mildly reduced"},
		"severe estimate alone, severe regurgitation": {map[string]run{pan: {"28", "", severeEstimate + "," + severeMitral, ""}}, pan,
			"FEVG ~28 %, sévèrement réduite", "LVEF ~28%, severely reduced"},
		// Two values: their words have no degree, but the finding keeps the one that a model gives.
		"two values, severe regurgitation": {map[string]run{pan: {"28", "", severeEstimate + "," + severeMitral, ""}, align: {"40", "", "", ""}}, pan,
			"FEVG ~28 % ou ~40 % selon le modèle, réduite", "LVEF ~28% or ~40% depending on the model, reduced"},
		"two values, severe function, severe regurgitation": {map[string]run{pan: {"34", "", "", ""}, align: {"20", "", severeFunction + "," + severeMitral, ""}}, pan,
			"FEVG ~20 % ou ~34 % selon le modèle, réduite", "LVEF ~20% or ~34% depending on the model, reduced"},
		"two values without a degree, severe regurgitation": {map[string]run{pan: {"34", "", severeMitral, ""}, align: {"20", "", "", ""}}, pan,
			"Insuffisance mitrale sévère", "Severe mitral regurgitation"},
		"mild or normal estimate, moderate or severe regurgitation": {map[string]run{pan: {"45", "", mildEstimate + "," + mitral("modérée ou sévère", "Moderate or severe"), ""}, align: {"55", "", "", ""}}, pan,
			"Insuffisance mitrale modérée ou sévère", "Moderate or severe mitral regurgitation"},
		"mild or normal estimate, mild regurgitation": {map[string]run{pan: {"45", "", mildEstimate + "," + mitral("légère", "Mild"), ""}, align: {"55", "", "", ""}}, pan,
			"FEVG ~45 % ou ~55 % selon le modèle", "LVEF ~45% or ~55% depending on the model"},
		"mild measured, normal estimate, moderate stenosis": {map[string]run{sr: {lvef: "45", stenosis: "moderate"}, pan: {"58", "45", mildMeasured, ""}}, sr,
			"Sténose aortique modérée", "Moderate AS"},
		"mild measured with a decimal, moderate stenosis": {map[string]run{sr: {lvef: "45.4", stenosis: "moderate"}, pan: {"48", "45.4", mildMeasured, ""}}, sr,
			"Sténose aortique modérée", "Moderate AS"},
		"mild measured with a half, moderate stenosis": {map[string]run{sr: {lvef: "45.5", stenosis: "moderate"}, pan: {"48", "45.5", mildMeasured, ""}}, sr,
			"Sténose aortique modérée", "Moderate AS"},
		"mild measured with a decimal, normal estimate": {map[string]run{sr: {lvef: "45.4", stenosis: "none"}, pan: {"58", "45.4", mildMeasured, ""}}, sr,
			"FEVG mesurée : 45,4 %, estimation IA : ~58 %", "Measured LVEF: 45.4%, AI estimate: ~58%"},
		"angiogram, impossible estimate": {map[string]run{cath: {lvef: "150"}}, cath, "FEVG réduite", "Reduced LVEF"},
		// The angiogram gives the measured value too.
		"angiogram, mild regurgitation": {map[string]run{cath: {lvef: "28", beside: "25"}, pan: {"28", "25", mitral("légère", "Mild"), ""}}, pan,
			"FEVG mesurée : 25 %, réduite", "Measured LVEF: 25%, reduced"},
		"angiogram, normal estimate, mild regurgitation": {map[string]run{cath: {lvef: "28", beside: "25"}, pan: {"58", "25", mitral("légère", "Mild"), ""}}, pan,
			"FEVG mesurée : 25 %, estimations IA : ~28 % ou ~58 %", "Measured LVEF: 25%, AI estimates: ~28% or ~58%"},
		// Reduced for the angiogram only.
		"angiogram, normal echo, mild regurgitation": {map[string]run{cath: {lvef: "28"}, pan: {"58", "", mitral("légère", "Mild"), ""}}, pan,
			"FEVG ~28 % ou ~58 % selon le modèle", "LVEF ~28% or ~58% depending on the model"},
		"angiogram, normal echo, moderate regurgitation": {map[string]run{cath: {lvef: "28"}, pan: {"58", "", mitral("modérée", "Moderate"), ""}}, pan,
			"Insuffisance mitrale modérée", "Moderate mitral regurgitation"},
		"two values, moderate stenosis": {map[string]run{sr: {lvef: "35", stenosis: "moderate"}, pan: {"58", "35", "", ""}}, sr,
			"FEVG mesurée : 35 %, estimation IA : ~58 %", "Measured LVEF: 35%, AI estimate: ~58%"},
	} {
		models, facts := []string{}, []Fact{}
		for model, run := range expected.runs {
			models = append(models, model)
			add := func(id, value, fr, en string) {
				facts = append(facts, Fact{ID: id, State: ElementAssessed, Source: &FactSource{ModelName: model, JobID: "job-" + model}, Value: json.RawMessage(value), Sentence: &Text{FR: fr, EN: en}})
			}
			if model == sr {
				words := map[string]Text{"moderate": {"Sténose aortique modérée (mesurée).", "Moderate AS (measured)."}, "none": {"Pas de sténose aortique au Doppler (mesurée).", "No AS by Doppler (measured)."}}[run.stenosis]
				add(measuredLVEF, run.lvef, "FEVG mesurée à l'échographie : "+strings.ReplaceAll(run.lvef, ".", ",")+" %.", "LVEF measured by echo: "+run.lvef+"%.")
				add("echo-sr.as-grade", `"`+run.stenosis+`"`, words.FR, words.EN)
				continue
			}
			prefix, normal, besideFR, besideEN := "panecho", `"2"`, "", ""
			if model == align {
				prefix, normal = "echoalign", `"normal"`
			}
			if run.beside != "" {
				besideFR, besideEN = " (valeur mesurée à l'échographie : "+strings.ReplaceAll(run.beside, ".", ",")+" %)", " (measured by echo: "+run.beside+"%)"
			}
			if model == cath {
				add("cathef-clip.lvef", run.lvef, "FEVG : ~"+run.lvef+" %"+besideFR+".", "LVEF: ~"+run.lvef+"%"+besideEN+".")
				add("cathef-clip.reduced-ef", `"reduced"`, "Appel.", "Call.")
				continue
			}
			add(prefix+".lvef", run.lvef, "FEVG à l'échographie, estimation par IA : ~"+run.lvef+" %"+besideFR+".", "LVEF from the echo, AI estimate: ~"+run.lvef+"%"+besideEN+".")
			add(prefix+".lv-systolic-function", normal, "Fonction.", "Function.")
			add(prefix+".conclusion", "["+run.conclusion+"]", "Conclusion.", "Conclusion.")
		}
		headline := HeadlineOf(models, facts, CoronarySides{}, true)
		fr, en := written(headline)
		assert.Equal(t, []string{LevelAbnormal, expected.model, expected.fr, expected.en}, []string{headline.Level, headline.ModelName, fr, en}, name)
	}
}

// Every combination of what the models can say of an LVEF, with a valve and a coronary finding:
// an oracle that knows only what was put in the exam tells which finding is the headline.
func TestNoLVEFHidesAWorseFinding(t *testing.T) {
	const sr, pan, align, cath = "echo-sr-measurements", "PanEcho", "EchoAlign", "CathEF-CLIP"
	const mismatch = -1                    // an estimate that the French and the English do not print the same
	const mild, moderate, severe = 1, 2, 3 // a finding without a degree counts as moderate
	add := func(facts []Fact, model, id, value, fr, en string) []Fact {
		return append(facts, Fact{ID: id, State: ElementAssessed, Source: &FactSource{ModelName: model, JobID: "job-" + model}, Value: json.RawMessage(value), Sentence: &Text{FR: fr, EN: en}})
	}
	// The degree of the reports: under 50, 40 and 30.
	degree := func(lvef int) int {
		switch {
		case lvef >= 50 || lvef <= 0: // normal, or not possible
			return 0
		case lvef >= 40:
			return mild
		case lvef >= 30:
			return moderate
		}
		return severe
	}
	words := map[int][2]string{mild: {"légèrement", "Mildly"}, moderate: {"modérément", "Moderately"}, severe: {"sévèrement", "Severely"}}
	valves := map[int][2]string{mild: {"légère", "Mild"}, moderate: {"modérée", "Moderate"}, severe: {"sévère", "Severe"}}
	stenoses := map[int]string{0: "none", mild: "mild", moderate: "moderate", severe: "severe"}
	possible := func(value int) bool { return value > 0 && value <= 100 }
	percents := func(value int) (fr, en string) {
		if value == mismatch {
			return "58 %", "35%"
		}
		number := strconv.Itoa(value)
		return number + " %", number + "%"
	}

	// What one model of the echo says: nothing (no run), or an estimate, with the line of its report
	// (graded) or a severe function without a number.
	type echo struct {
		run              bool
		estimate         int
		graded, function bool
	}
	panechos, echoaligns := []echo{{}}, []echo{{}}
	for _, estimate := range []int{20, 28, 34, 45, 55, 58, 0, 150, mismatch} {
		said := []echo{{run: true, estimate: estimate}}
		if degree(estimate) > 0 {
			said = append(said, echo{run: true, estimate: estimate, graded: true})
		}
		panechos, echoaligns = append(panechos, said...), append(echoaligns, said...)
		panechos = append(panechos, echo{run: true, estimate: estimate, function: true})
	}
	// Where the measured value is.
	type measure struct {
		value                  int
		record, beside, report bool
		decimal                bool // it has one, which the report rounds off
	}
	measures := []measure{{}}
	for _, value := range []int{25, 45, 58, 150} {
		measures = append(measures, measure{value: value, record: true}, measure{value: value, beside: true}, measure{value: value, record: true, beside: true})
		if degree(value) > 0 {
			measures = append(measures, measure{value: value, report: true}, measure{value: value, record: true, beside: true, report: true},
				measure{value: value, record: true, beside: true, decimal: true}, measure{value: value, record: true, beside: true, report: true, decimal: true})
		}
	}
	coronaryModels, coronaryFacts, sides := readHeadlineExams(t).exam(t, "severe")
	lesion, _ := written(HeadlineOf(coronaryModels, coronaryFacts, sides, true))
	require.NotEmpty(t, lesion)
	number, degreeWord := regexp.MustCompile(`~?\d+(,\d+)? %`), regexp.MustCompile(`(légère|modéré|sévère)ment`)

	var ran atomic.Int64
	check := func(t *testing.T, measured measure, first, second echo, angiogram, valve int, coronary bool) {
		var models []string
		var facts []Fact
		besideFR, besideEN := "", ""
		fr, en := percents(measured.value)
		wholeFR, wholeEN, recorded := fr, en, strconv.Itoa(measured.value)
		if measured.decimal {
			fr, en, recorded = strings.Replace(fr, " %", ",4 %", 1), strings.Replace(en, "%", ".4%", 1), recorded+".4"
		}
		if measured.beside {
			besideFR, besideEN = " (valeur mesurée à l'échographie : "+fr+")", " (measured by echo: "+en+")"
		}
		valveLeft := valve
		allowed := []string{} // the values of the exam
		unreadable := measured.value > 100
		if measured.record {
			models = append(models, sr)
			facts = add(facts, sr, measuredLVEF, recorded, "FEVG mesurée à l'échographie : "+fr+".", "LVEF measured by echo: "+en+".")
			if !first.run && !second.run {
				facts = add(facts, sr, "echo-sr.as-grade", `"`+stenoses[valve]+`"`, "Sténose aortique "+valves[valve][0]+" (mesurée).", valves[valve][1]+" AS (measured).")
				valveLeft = 0
			} else {
				facts = add(facts, sr, "echo-sr.as-grade", `"none"`, "Pas de sténose aortique au Doppler (mesurée).", "No AS by Doppler (measured).")
			}
		}
		if possible(measured.value) {
			allowed = append(allowed, fr, wholeFR)
		}
		reportLeft, reported := measured.report, false
		worstEstimate, wordOf := 0, map[string]string{}
		for index, model := range []string{pan, align} {
			said := []echo{first, second}[index]
			if !said.run {
				continue
			}
			models = append(models, model)
			prefix, normal := []string{"panecho", "echoalign"}[index], []string{`"2"`, `"normal"`}[index]
			estimateFR, estimateEN := percents(said.estimate)
			if possible(said.estimate) {
				allowed = append(allowed, "~"+estimateFR)
			}
			unreadable = unreadable || !possible(said.estimate)
			lines := []Text{}
			ofThis := degree(said.estimate)
			if ofThis > 0 && !said.graded {
				ofThis = moderate
			}
			switch {
			case reportLeft:
				reportLeft, reported = false, true
				word := words[degree(measured.value)]
				wordOf[wholeFR] = word[0]
				lines = append(lines, Text{"Ventricule gauche — FEVG " + word[0] + " réduite (mesuré : FEVG " + wholeFR + ")", "Left ventricle — " + word[1] + " reduced LVEF (measured: LVEF " + wholeEN + ")"})
			case said.graded && ofThis > 0:
				word := words[ofThis]
				wordOf["~"+estimateFR] = word[0]
				lines = append(lines, Text{"Ventricule gauche — FEVG " + word[0] + " réduite (estimation IA : " + estimateFR + " ± 9,7)", "Left ventricle — " + word[1] + " reduced LVEF (AI estimate: " + estimateFR + " ± 9.7)"})
			case said.function:
				ofThis = severe
				lines = append(lines, Text{"Ventricule gauche — Fonction systolique VG sévèrement réduite (estimation IA, 71 %)", "Left ventricle — Severely reduced LV systolic function (AI estimate, 71 %)"})
			}
			worstEstimate = max(worstEstimate, ofThis)
			if valveLeft > 0 {
				lines = append(lines, Text{"Valve mitrale — Insuffisance mitrale " + valves[valve][0] + " (estimation IA, 90 %)", "Mitral valve — " + valves[valve][1] + " mitral regurgitation (AI estimate, 90 %)"})
				valveLeft = 0
			}
			conclusion, err := json.Marshal(lines)
			require.NoError(t, err)
			facts = add(facts, model, prefix+".lvef", strconv.Itoa(said.estimate), "FEVG à l'échographie, estimation par IA : ~"+estimateFR+besideFR+".", "LVEF from the echo, AI estimate: ~"+estimateEN+besideEN+".")
			facts = add(facts, model, prefix+".lv-systolic-function", normal, "Fonction.", "Function.")
			facts = add(facts, model, prefix+".conclusion", string(conclusion), "Conclusion.", "Conclusion.")
		}
		hasEcho := len(models) > 0
		reducedCall := angiogram != 0 && angiogram != 45 && angiogram != 58
		if angiogram != 0 {
			models = append(models, cath)
			estimateFR, estimateEN := percents(angiogram)
			if possible(angiogram) {
				allowed = append(allowed, "~"+estimateFR)
			}
			unreadable = unreadable || !possible(angiogram)
			call := map[bool]string{true: `"reduced"`, false: `"preserved"`}[reducedCall]
			facts = add(facts, cath, "cathef-clip.lvef", strconv.Itoa(angiogram), "FEVG : ~"+estimateFR+besideFR+".", "LVEF: ~"+estimateEN+besideEN+".")
			facts = add(facts, cath, "cathef-clip.reduced-ef", call, "Appel.", "Call.")
		}
		if len(models) == 0 || valveLeft > 0 || reportLeft || measured.beside && !measured.record && len(facts) == 0 {
			return // the exam has no place for one of them
		}
		if coronary {
			models, facts = append(models, coronaryModels...), append(facts, coronaryFacts...)
		}

		// The oracle. A severity of 0 is no finding.
		known := possible(measured.value)
		reducedMeasured := known && measured.value < 50
		lvef := worstEstimate
		switch {
		case reducedMeasured && reported:
			lvef = degree(measured.value)
		case reducedMeasured:
			lvef = moderate
		case known:
			lvef = min(lvef, moderate)
		}
		places := map[string]float64{"lvef": float64(lvef), "valve": float64(valve) - 0.1} // the LVEF before a valve of the same severity
		if coronary {
			places["coronary"] = 1.5 // the rule of the angiogram: after a moderate finding of the echo
		}
		if onlyAngiogram := lvef == 0 && reducedCall; onlyAngiogram && hasEcho {
			places["lvef"] = mild
		} else if onlyAngiogram || lvef > 0 && !hasEcho {
			places["lvef"] = 0.5 // an angiogram alone: after a lesion
		}
		expected, place := "", 0.0
		for finding, of := range places {
			if of > place {
				expected, place = finding, of
			}
		}

		ran.Add(1)
		headline := HeadlineOf(models, facts, sides, true)
		text, _ := written(headline)
		shown := ""
		switch {
		case text == lesion:
			shown = "coronary"
		case strings.Contains(text, "FEVG") || strings.Contains(text, "Fonction systolique"):
			shown = "lvef"
		case text != "":
			shown = "valve"
		}
		fails := func(rule string) {
			t.Errorf("%s: %q, expected %q; measured %+v, PanEcho %+v, EchoAlign %+v, CathEF %d, valve %d, coronary %t", rule, text, expected, measured, first, second, angiogram, valve, coronary)
		}
		if expected != "" && (shown != expected || headline.Level != LevelAbnormal) {
			fails("the most severe finding")
		}
		if expected == "" && shown != "lvef" && shown != "" || headline.Level == LevelNormal {
			fails("no finding")
		}
		if expected == "" && unreadable && angiogram != 45 && text != "" {
			fails("a quiet headline with a value that is not possible")
		}
		for _, line := range headline.Lines {
			for _, value := range number.FindAllString(line.Text.FR, -1) {
				if line.Topic == leftVentricleTopic && !slices.Contains(allowed, value) {
					fails("a line with a value that the exam does not have")
				}
			}
		}
		if reducedMeasured && shown == "valve" && valve == mild {
			fails("a reduced measured LVEF behind a mild finding")
		}
		if shown != "lvef" {
			return
		}
		numbers := number.FindAllString(text, -1)
		for _, value := range numbers {
			if !slices.Contains(allowed, value) {
				fails("a value that the exam does not have")
			}
		}
		if reducedMeasured && !slices.Contains(numbers, fr) && !(reported && slices.Contains(numbers, wholeFR)) {
			fails("the measured value is not said")
		}
		said := degreeWord.FindAllString(text, -1)
		if len(said) > 1 || len(said) == 1 && len(numbers) > 0 && (len(numbers) != 1 || wordOf[numbers[0]] != said[0]) {
			fails("a word that is not the one of the value")
		}
	}
	t.Run("exams", func(t *testing.T) {
		for _, measured := range measures {
			t.Run(fmt.Sprintf("%+v", measured), func(t *testing.T) {
				t.Parallel()
				exam := 0
				check := func(first, second echo, angiogram, valve int, coronary bool) {
					if exam++; exam%headlineExamStep == 0 {
						check(t, measured, first, second, angiogram, valve, coronary)
					}
				}
				for _, first := range panechos {
					for _, second := range echoaligns {
						for _, angiogram := range []int{0, 28, 45, 58, mismatch} {
							for valve := range severe + 1 {
								check(first, second, angiogram, valve, false)
								if angiogram == 0 || angiogram == 28 {
									check(first, second, angiogram, valve, true)
								}
							}
							if t.Failed() {
								return
							}
						}
					}
				}
			})
		}
	})
	t.Logf("%d combinations", ran.Load())
	require.Greater(t, ran.Load(), int64(150000/headlineExamStep))
}

// The cut-off of an LVEF is the one of the reports of the models.
func TestTheLVEFCutIsThatOfTheReports(t *testing.T) {
	for _, model := range []string{"PanEcho", "EchoAlign"} {
		raw, err := os.ReadFile("../../../../../inference-models/" + model + "/data/echo_report_thresholds.json")
		if os.IsNotExist(err) {
			t.Skip("only api-pacs is here")
		}
		require.NoError(t, err)
		var thresholds struct {
			MeasuredRules []struct {
				ID, Compare string
				Cuts        map[string][]float64
			}
		}
		require.NoError(t, json.Unmarshal(raw, &thresholds))
		found := false
		for _, rule := range thresholds.MeasuredRules {
			if rule.ID == "lvef" {
				found = true
				require.Equal(t, "lt", rule.Compare)
				require.Equal(t, map[string][]float64{"any": {normalLVEF, 40, 30}}, rule.Cuts)
			}
		}
		require.True(t, found, model)
	}
}

// A finding that the coronary models did not make means nothing when a side was not read.
func TestNotDetectedNeedsBothSides(t *testing.T) {
	exam := quietExams(t)["angiogram"]
	count := func(models []string, sides CoronarySides) (lines int) {
		for _, line := range HeadlineOf(models, exam.facts, sides, true).Lines {
			if line.Text == notDetected {
				lines++
			}
		}
		return lines
	}
	require.Equal(t, 2, count(exam.models, exam.sides)) // chronic occlusion and dissection
	require.Zero(t, count(exam.models, CoronarySides{}))
	require.Zero(t, count([]string{"DeepCORO-SCAD"}, CoronarySides{}))
	require.Zero(t, count(exam.models, CoronarySidesOf(json.RawMessage(`{"predictions":{"side_check":{"available":true,"left_runs":4,"right_runs":0,"not_assessed_side":"right"}}}`))))
}

// The LVEF measured by an echo beside the one of an angiogram.
func TestAMeasuredLVEFBesideTheAngiogram(t *testing.T) {
	exam := quietExams(t)["angiogram"]
	for measured, expected := range map[string][]string{"55 %": {LevelNormal, "Pas de sténose significative"}, "35 %": {LevelAbnormal, "FEVG mesurée : 35 %, estimation IA : ~55 %"}, "présente": {LevelNone, ""}} {
		facts := slices.Clone(exam.facts)
		for index := range facts {
			if facts[index].ID == "cathef-clip.lvef" {
				facts[index].Sentence = &Text{FR: "FEVG : ~55 % (valeur mesurée à l'échographie : " + measured + ").", EN: "LVEF: ~55% (measured by echo: " + strings.ReplaceAll(measured, " %", "%") + ")."}
			}
		}
		headline := HeadlineOf(exam.models, facts, exam.sides, true)
		fr, _ := written(headline)
		require.Equal(t, expected, []string{headline.Level, fr})
	}
}

// A bracket is left out only when it says how a value was found.
func TestAWarningInBracketsStays(t *testing.T) {
	exam := quietExams(t)["echo"]
	with := func(id, value, fr, en string) Headline {
		facts := slices.Clone(exam.facts)
		for index := range facts {
			if facts[index].ID == id {
				facts[index].Value, facts[index].Sentence = json.RawMessage(value), &Text{FR: fr, EN: en}
			}
		}
		return HeadlineOf(exam.models, facts, exam.sides, true)
	}
	for grade, words := range map[string]Text{
		"none":         {"Pas de sténose aortique au Doppler, surface < 1,0 cm2 (mesurée, discordante)", "No AS by Doppler, AVA < 1.0 cm2 (measured, discordant)"},
		"none_or_mild": {"Pas de sténose aortique modérée ou sévère, surface < 1,0 cm2 (mesurée, discordante)", "No moderate or severe AS, AVA < 1.0 cm2 (measured, discordant)"},
		"mild":         {"Sténose aortique légère, surface < 1,0 cm2 (mesurée, discordante)", "Mild AS, AVA < 1.0 cm2 (measured, discordant)"},
	} {
		headline := with("echo-sr.as-grade", `"`+grade+`"`, words.FR+".", words.EN+".")
		require.Equal(t, LevelAbnormal, headline.Level, grade)
		require.Equal(t, words, *headline.Text)
		// One language is enough.
		require.Equal(t, LevelAbnormal, with("echo-sr.as-grade", `"`+grade+`"`, "", words.EN+".").Level, grade)
		require.Equal(t, LevelAbnormal, with("echo-sr.as-grade", `"`+grade+`"`, words.FR+".", "").Level, grade)
	}
	require.Equal(t, "Sténose aortique légère", with("echo-sr.as-grade", `"mild"`, "Sténose aortique légère (mesurée).", "Mild AS (measured).").Text.FR)

	for line, expected := range map[Text]Text{
		{"Valve aortique — Sténose aortique sévère (mesuré : 4,2 m/s) (discordant : non signalé par l'estimation IA)", "Aortic valve — Severe AS (measured: 4.2 m/s) (discordant: not flagged by the AI estimate)"}:             {"Sténose aortique sévère (discordant avec l'estimation IA)", "Severe AS (discordant with the AI estimate)"},
		{"Valve aortique — Pas de sténose aortique au Doppler, surface < 1,0 cm2 (mesurée, discordante)", "Aortic valve — No AS by Doppler, AVA < 1.0 cm2 (measured, discordant)"}:                                              {"Pas de sténose aortique au Doppler, surface < 1,0 cm2 (mesures discordantes)", "No AS by Doppler, AVA < 1.0 cm2 (discordant measurements)"},
		{"Ventricule gauche — FEVG modérément réduite (mesuré : 38 %) (discordant : non signalé par l'estimation IA)", "Left ventricle — Moderately reduced LVEF (measured: 38%) (discordant: not flagged by the AI estimate)"}: {"FEVG mesurée : 38 %, modérément réduite (discordant avec l'estimation IA)", "Measured LVEF: 38%, moderately reduced (discordant with the AI estimate)"},
		{"Valve mitrale — Insuffisance mitrale modérée (estimation IA, 90 %)", "Mitral valve — Moderate mitral regurgitation (AI estimate, 90 %)"}:                                                                              {"Insuffisance mitrale modérée", "Moderate mitral regurgitation"},
	} {
		value, err := json.Marshal([]map[string]string{{"fr": line.FR, "en": line.EN}})
		require.NoError(t, err)
		headline := with("panecho.conclusion", string(value), line.FR, line.EN)
		require.Equal(t, LevelAbnormal, headline.Level)
		require.Equal(t, expected, *headline.Text)
	}
	// "At least 23" with an estimate under it.
	facts := []Fact{{ID: "deepcoro-syntax.band", State: ElementAssessed, Source: &FactSource{ModelName: "DeepCORO-SYNTAX"}, Value: json.RawMessage("2"), Sentence: &Text{
		FR: "Score SYNTAX de 23 ou plus. Score estimé : au moins 23 (somme gauche + droite 19,0 ; seuil du modèle 16,98).",
		EN: "SYNTAX score 23 or more. Estimated score: at least 23 (sum left + right 19.0; model cut-off 16.98)."}}}
	require.Equal(t, "23 ou plus, score estimé : au moins 23 (somme gauche + droite 19,0 ; seuil du modèle 16,98)", HeadlineOf([]string{"DeepCORO-SYNTAX"}, facts, CoronarySides{}, true).Lines[0].Text.FR)
}

// The group follows the score, whatever the group and the sentence say; without a score there is no line.
func TestTheRiskGroupFollowsTheScore(t *testing.T) {
	read := func(value, details string) []HeadlineLine {
		return HeadlineOf([]string{"DeepCORO-MACE"}, []Fact{{ID: maceRiskElement, State: ElementAssessed, Value: json.RawMessage(value), Details: json.RawMessage(details),
			Sentence: &Text{FR: "Risque élevé (score combiné 0,90) : suite.", EN: "High risk (combined score 0.90): more."},
			Source:   &FactSource{ModelName: "DeepCORO-MACE", JobID: "job"}}}, CoronarySides{}, true).Lines
	}
	for score, expected := range map[string]Text{
		"0.219": {FR: "Risque faible (score combiné 0,219)", EN: "Low risk (combined score 0.219)"},
		"0.22":  {FR: "Risque intermédiaire (score combiné 0,22)", EN: "Intermediate risk (combined score 0.22)"},
		"0.519": {FR: "Risque intermédiaire (score combiné 0,519)", EN: "Intermediate risk (combined score 0.519)"},
		"0.52":  {FR: "Risque élevé (score combiné 0,52)", EN: "High risk (combined score 0.52)"},
	} {
		for _, value := range []string{`"high"`, `"low"`, `["high"]`, `null`} {
			lines := read(value, `{"score":`+score+`}`)
			require.Len(t, lines, 1, "%s %s", score, value)
			require.Equal(t, expected, lines[0].Text)
			require.Equal(t, LevelNone, lines[0].Level)
		}
	}
	for _, details := range []string{``, `null`, `{}`, `{"score":null}`, `{"score":"0.5"}`, `{"score":1.2}`, `{"score":-0.1}`, `[0.5]`} {
		require.Empty(t, read(`"high"`, details), details)
	}
}
