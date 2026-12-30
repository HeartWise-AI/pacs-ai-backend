package entity

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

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
	const quietFR, quietEN = "FEVG ~58 %, pas d'anomalie détectée", "LVEF ~58%, no abnormality detected"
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
		"unreadable":        {level: LevelNone},
		"old_none":          {level: LevelNone},
		"provisional":       {level: LevelNone},
		"newer_failed":      {level: LevelNone},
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
		// Echo: "does not exclude one", so the level is none.
		"panecho_quiet":        {LevelNone, "PanEcho", quietFR, quietEN},
		"panecho_old_quiet":    {LevelNone, "PanEcho", quietFR, quietEN},
		"echoalign_quiet":      {LevelNone, "EchoAlign", quietFR, quietEN},
		"echo_both_quiet":      {LevelNone, "PanEcho", quietFR, quietEN},
		"panecho_sample":       {LevelAbnormal, "PanEcho", "Insuffisance mitrale modérée ou sévère", "Moderate or severe mitral regurgitation"},
		"echoalign_sample":     {LevelAbnormal, "EchoAlign", "Insuffisance mitrale modérée", "Moderate mitral regurgitation"},
		"echo_one_finding":     {LevelAbnormal, "EchoAlign", "Insuffisance mitrale modérée", "Moderate mitral regurgitation"},
		"echo_one_unreadable":  {level: LevelNone},
		"echo_sr":              {LevelAbnormal, "echo-sr-measurements", "Sténose aortique sévère", "Severe AS"},
		"echo_sr_quiet_models": {LevelAbnormal, "echo-sr-measurements", "Sténose aortique sévère", "Severe AS"},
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
				for _, text := range []string{line.Topic.FR, line.Topic.EN, line.Text.FR, line.Text.EN, fr, en} {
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
			"normal|Ventricule droit|Pas d'anomalie détectée|Right ventricle|No abnormality detected",
			"none|MACE composite à 1 an|Score du modèle 43 %|Composite MACE at 1 year|Model score 43%",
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
			"none|Occlusion chronique|Non détectée|Chronic occlusion|Not detected",
		},
		"occluded": {
			"abnormal|Coronaires|Occlusion de la CD moyenne ; sténose sévère de l'IVA proximale (~80 %)|Coronary arteries|Occlusion of the mid RCA; severe stenosis of the prox LAD (~80%)",
			"none|Occlusion chronique|Non détectée|Chronic occlusion|Not detected",
		},
		"panecho_sample": {
			"abnormal|Ventricule gauche|FEVG ~58 %, fonction systolique VG légèrement réduite|Left ventricle|LVEF ~58%, mildly reduced LV systolic function",
			"abnormal|Ventricule gauche|Dilatation VG modérée ou sévère|Left ventricle|Moderate or severe LV dilation",
			"abnormal|Ventricule gauche|Anomalie de la cinétique segmentaire|Left ventricle|Regional wall motion abnormality",
			"abnormal|Valve mitrale|Insuffisance mitrale modérée ou sévère|Mitral valve|Moderate or severe mitral regurgitation",
		},
		"echo_sr": {
			"none|Ventricule gauche|FEVG mesurée 55 %|Left ventricle|Measured LVEF 55%",
			"abnormal|Valve aortique|Sténose aortique sévère|Aortic valve|Severe AS",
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
	require.Equal(t, "FEVG ~58 %, fonction systolique VG modérément ou sévèrement réduite", fr)
	require.Equal(t, "LVEF ~58%, moderately or severely reduced LV systolic function", en)
	require.Len(t, headline.Lines, 1)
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
