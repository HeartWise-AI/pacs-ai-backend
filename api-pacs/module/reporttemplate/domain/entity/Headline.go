package entity

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The main result of an exam, for one line of the study list, and one short line per
// model. Everything is read from the report elements of study-service: the names of the
// segments, the severity words, the rounded numbers and what a model calls are theirs.
// Nothing here compares a number with a limit.

// Levels of a line and of a headline.
const (
	LevelAbnormal = "abnormal"
	// LevelNormal: the model says itself that it found nothing. A finding that is only not
	// flagged ("does not exclude it") is LevelNone.
	LevelNormal = "normal"
	LevelNone   = "none"
)

// HeadlineLine is what one model says on one topic.
type HeadlineLine struct {
	Topic Text
	Text  Text
	Level string
	// Source is the run the line was read from.
	Source FactSource
	// alone is the line as a sentence that needs no topic beside it.
	alone Text
	// rank orders the abnormal lines of the models that lead an exam; the greater first.
	rank int
	lead bool
}

// Headline is the main result of one exam. Text is nil when nothing can be said.
type Headline struct {
	Text      *Text
	Level     string
	ModelName string
	Lines     []HeadlineLine
}

type headlineFacts map[string]Fact

// statement is what a model says of the whole exam when it found nothing: LevelNormal, or
// LevelNone when it adds that it excludes nothing or that it did not see a part.
type statement struct {
	text  Text
	level string
}

// headlineModel reads the elements of one model. nothing is its statement that it found none
// of what it looks for, nil when it does not make it.
type headlineModel struct {
	name     string
	elements []string
	// lead: its abnormal lines come before those of the other models.
	lead bool
	// decides: the exam is not called normal unless this model, when it has a result, says so.
	decides bool
	read    func(facts headlineFacts) (lines []HeadlineLine, nothing *statement)
}

// headlineModels are the models with words in the element registry, in the order their
// lines are shown. DeepCORO-CTO is not here: all its elements begin with "if a chronic
// occlusion is confirmed", and it names an artery on every exam.
var headlineModels = []headlineModel{
	{name: CoronaryModel, lead: true, decides: true, elements: []string{
		"deepcoro-jepa.vessel.left-main", "deepcoro-jepa.vessel.lad", "deepcoro-jepa.vessel.lcx", "deepcoro-jepa.vessel.rca",
		"deepcoro-jepa.cto-segments", "deepcoro-jepa.thrombus-segments", "deepcoro-jepa.lad.physiology"}},
	{name: "DeepCORO-SCAD", read: readFlags(headlineFlag{"deepcoro-scad.suspected", Text{"Dissection spontanée", "Spontaneous dissection"},
		Text{"Dissection coronarienne spontanée suspectée", "Spontaneous coronary artery dissection suspected"}}),
		elements: []string{"deepcoro-scad.suspected"}},
	{name: "DeepCORO-SYNTAX", read: readSyntax, elements: []string{"deepcoro-syntax.band"}},
	{name: "CathEF-CLIP", read: readAngiogramLVEF, elements: []string{"cathef-clip.lvef", "cathef-clip.reduced-ef"}},
	{name: "DeepRV-CLIP", read: readRightVentricle, elements: []string{"deeprv-clip.rv-function"}},
	{name: "DeepCORO-MACE", read: readMACE, elements: []string{"deepcoro-mace.composite-mace"}},
	{name: "echo-sr-measurements", lead: true, read: readMeasuredEcho, elements: []string{measuredLVEF, "echo-sr.as-grade"}},
	{name: "PanEcho", lead: true, decides: true, read: readEcho("panecho"),
		elements: []string{"panecho.lvef", "panecho.lv-systolic-function", "panecho.conclusion"}},
	{name: "EchoAlign", lead: true, decides: true, read: readEcho("echoalign"),
		elements: []string{"echoalign.lvef", "echoalign.lv-systolic-function", "echoalign.conclusion"}},
	{name: "DeepECG-CLIP-DINOv3", lead: true, decides: true, read: readFlags(ecgFlags...), elements: flagElements(ecgFlags)},
}

// nothingHidden are the reasons of an element without a value that hide no finding: the
// model has no such output, or did not have the images for it. With any other (unreadable, a
// version without a description, a provisional or a failed run) the exam is not called normal.
var nothingHidden = set("value_missing not_valid not_imaged not_in_this_version")

// CoronaryModel is the model that leads an angiogram.
const CoronaryModel = "DeepCORO-JEPA"

// notImagedCode is the reason of the registry for a vessel of a side without a video.
const notImagedCode = "not_imaged"

const measuredLVEF = "echo-sr.lvef"

// HeadlineElements are the elements to resolve for the models that have a result.
func HeadlineElements(models []string) []string {
	elements := []string{}
	for _, model := range headlineModels {
		if slices.Contains(models, model.name) {
			elements = append(elements, model.elements...)
		}
	}
	return elements
}

// HeadlineOf reads the headline and the lines of one exam. facts are the elements of
// HeadlineElements(models), all read from the runs the exam shows. complete is false when
// a result of the exam was left out (made on a part of it, or by another run than the one
// shown): the exam is then never called normal. sides is what CoronaryModel read, asked for
// only when CoronarySidesDecide.
func HeadlineOf(models []string, facts []Fact, sides CoronarySides, complete bool) Headline {
	known := headlineFacts{}
	for _, fact := range facts {
		known[fact.ID] = fact
		if fact.State != ElementAssessed && (fact.Reason == nil || !nothingHidden[fact.Reason.Code]) {
			complete = false
		}
	}
	headline := Headline{Level: LevelNone, Lines: []HeadlineLine{}}
	var nothing *statement
	nothingModel, undecided := "", !complete
	for _, model := range headlineModels {
		if !slices.Contains(models, model.name) {
			continue
		}
		read := model.read
		if model.name == CoronaryModel {
			read = sides.readCoronaries
		}
		lines, says := read(known)
		source, newer := known.source(model.elements)
		for _, line := range lines {
			line.Source, line.lead = source, model.lead
			headline.Lines = append(headline.Lines, line)
		}
		if !model.decides {
			continue
		}
		if says == nil || newer {
			undecided = true
		} else if nothing == nil {
			nothing, nothingModel = says, source.ModelName
		}
	}
	var worst *HeadlineLine
	for index := range headline.Lines {
		line := &headline.Lines[index]
		if line.Level == LevelAbnormal && (worst == nil || line.lead && !worst.lead || line.lead == worst.lead && line.rank > worst.rank) {
			worst = line
		}
	}
	switch {
	case worst != nil:
		headline.Text, headline.Level, headline.ModelName = &worst.alone, LevelAbnormal, worst.Source.ModelName
	case nothing != nil && !undecided:
		headline.Text, headline.Level, headline.ModelName = &nothing.text, nothing.level, nothingModel
	}
	return headline
}

// source is the run of these elements, which are of one model, and whether a later run of
// that model failed or has not finished.
func (facts headlineFacts) source(elements []string) (FactSource, bool) {
	for _, id := range elements {
		if source := facts[id].Source; source != nil {
			return *source, source.NewerRun != nil
		}
	}
	return FactSource{}, false
}

// value decodes the value of an assessed element; false when there is none to read.
func (facts headlineFacts) value(id string, into any) bool {
	fact := facts[id]
	return fact.assessed() && fact.Source != nil && len(fact.Value) > 0 && string(fact.Value) != "null" && json.Unmarshal(fact.Value, into) == nil
}

func abnormal(topic, text, alone Text, rank int) HeadlineLine {
	return HeadlineLine{Topic: topic, Text: text, Level: LevelAbnormal, alone: alone, rank: rank}
}

func capital(text Text) Text { return Text{FR: capitalized(text.FR), EN: capitalized(text.EN)} }

func capitalized(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(first)) + text[size:]
}

func uncapitalized(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	return string(unicode.ToLower(first)) + text[size:]
}

var notDetected = Text{FR: "Non détectée", EN: "Not detected"}

// Coronary arteries.

var (
	coronaryTopic   = Text{FR: "Coronaires", EN: "Coronary arteries"}
	occlusionTopic  = Text{FR: "Occlusion chronique", EN: "Chronic occlusion"}
	thrombusTopic   = Text{FR: "Thrombus", EN: "Thrombus"}
	physiologyTopic = Text{FR: "Physiologie prédite (IVA)", EN: "Predicted physiology (LAD)"}
	noStenosis      = Text{FR: "Pas de sténose significative", EN: "No significant stenosis"}
	sidesUnknown    = Text{FR: "Coronaires filmées non précisées", EN: "Imaged coronary arteries not stated"}

	coronaryVessels = []string{"deepcoro-jepa.vessel.left-main", "deepcoro-jepa.vessel.lad", "deepcoro-jepa.vessel.lcx", "deepcoro-jepa.vessel.rca"}
	// The degrees of the registry, the least first.
	coronaryDegrees = []string{"not_flagged", "mild", "mild_to_moderate", "moderate", "possible", "severe", "critical", "occluded"}
	// "de" and "of" before the name the registry gives a segment.
	beforeSegment = map[string]Text{
		"left_main": {"du ", "of the "}, "bx": {"du ", "of the "},
		"prox_lad": {"de l'", "of the "}, "mid_lad": {"de l'", "of the "}, "dist_lad": {"de l'", "of the "},
		"D1": {"de la ", "of "}, "D2": {"de la ", "of "}, "om1": {"de l'", "of "}, "om2": {"de l'", "of "}, "pda": {"de l'", "of the "},
	}
)

type coronaryLesion struct {
	degree, percent int
	text            Text
}

// readLesion words one segment of a vessel line. listed is false for a segment that the
// registry does not name on the line of its vessel: not flagged, or mild without a flag.
func readLesion(segment AISegment, label, word Text, flagged bool) (lesion coronaryLesion, listed bool) {
	lesion.degree = slices.Index(coronaryDegrees, segment.Severity)
	if segment.Percent != nil {
		lesion.percent = *segment.Percent
	}
	if segment.Severity == "not_flagged" || segment.Severity == "mild" && !flagged {
		return lesion, false
	}
	before, found := beforeSegment[segment.Name]
	if !found {
		before = Text{FR: "de la ", EN: "of the "} // the segments of the Cx and of the CD, the RVG
	}
	place := Text{FR: before.FR + label.FR, EN: before.EN + label.EN}
	percent := Text{}
	if segment.Percent != nil {
		digits := strconv.Itoa(lesion.percent)
		percent = Text{FR: " (~" + digits + " %)", EN: " (~" + digits + "%)"}
	}
	switch segment.Severity {
	case "occluded":
		lesion.text = Text{FR: "Occlusion " + place.FR, EN: "Occlusion " + place.EN}
	case "possible": // a lesion without a degree or a percentage
		lesion.text = Text{FR: "Sténose " + place.FR, EN: "Stenosis " + place.EN}
	default:
		lesion.text = Text{FR: "Sténose " + uncapitalized(word.FR) + " " + place.FR + percent.FR,
			EN: capitalized(word.EN) + " stenosis " + place.EN + percent.EN}
	}
	return lesion, true
}

// CoronarySides is which side of the coronary tree CoronaryModel read (side_check of its
// result). The zero value: nothing says it, and its silence on a vessel then means nothing.
type CoronarySides struct {
	checked bool
	// missing is the side without a video, "left" or "right"; "" when both were read.
	missing  string
	segments []string // those of the missing side
}

// CoronarySidesOf reads the stored result of CoronaryModel. The vessel lines of study-service
// leave out a side that was not imaged, but not that the sides were never checked
// (side_check.available false): they then read as those of a whole exam.
func CoronarySidesOf(result json.RawMessage) CoronarySides {
	var stored struct {
		Predictions struct {
			SideCheck struct {
				Available bool     `json:"available"`
				LeftRuns  *int     `json:"left_runs"`
				RightRuns *int     `json:"right_runs"`
				Missing   *string  `json:"not_assessed_side"`
				Segments  []string `json:"not_assessed_segments"`
			} `json:"side_check"`
		} `json:"predictions"`
	}
	if json.Unmarshal(result, &stored) != nil || !stored.Predictions.SideCheck.Available {
		return CoronarySides{}
	}
	check := stored.Predictions.SideCheck
	sides := CoronarySides{checked: true, segments: check.Segments}
	if check.Missing != nil {
		sides.missing = *check.Missing
	}
	none := func(runs *int) bool { return runs == nil || *runs <= 0 }
	if none(check.LeftRuns) != (sides.missing == "left") || none(check.RightRuns) != (sides.missing == "right") {
		return CoronarySides{} // the numbers of videos say something else
	}
	return sides
}

// CoronarySidesDecide tells whether the vessel lines name no lesion, so that what they mean
// depends on the sides that were read.
func CoronarySidesDecide(facts []Fact) bool {
	known := headlineFacts{}
	for _, fact := range facts {
		known[fact.ID] = fact
	}
	lesions, read, _ := known.coronaryLesions()
	return len(lesions) == 0 && len(read) > 0
}

// coronaryLesions are the worst lesion of each vessel, the worst first, and the segments that
// were read. sound is false when something of a line could not be read.
func (facts headlineFacts) coronaryLesions() (worst []coronaryLesion, read map[string]bool, sound bool) {
	read, sound = map[string]bool{}, true
	for _, id := range coronaryVessels {
		if reason := facts[id].Reason; reason != nil && reason.Code == notImagedCode {
			continue // its segments are then not read
		}
		var value struct {
			Segments []struct {
				Label         Text `json:"label"`
				SeverityLabel Text `json:"severityLabel"`
				ToVerify      bool `json:"toVerify"`
			} `json:"segments"`
		}
		// aiSegmentsOf answers nothing when one segment cannot be read.
		segments := aiSegmentsOf(facts[id])
		if len(segments) == 0 || !facts.value(id, &value) || len(value.Segments) != len(segments) {
			sound = false
			continue
		}
		var vessel *coronaryLesion
		for index, segment := range segments {
			more := value.Segments[index]
			lesion, listed := readLesion(segment, more.Label, more.SeverityLabel, more.ToVerify)
			if read[segment.Name] || segment.Percent == nil && !listed {
				sound = false // named twice, or nothing is known of it
			}
			read[segment.Name] = true
			if listed && (more.Label.FR == "" || more.Label.EN == "" || more.SeverityLabel.FR == "" || more.SeverityLabel.EN == "") {
				// A lesion without its words: the line of the vessel, as the report prints it.
				lesion.text = Text{FR: withoutFinalStop(facts[id].Sentence.FR), EN: withoutFinalStop(facts[id].Sentence.EN)}
			}
			if listed && (vessel == nil || lesion.degree > vessel.degree || lesion.degree == vessel.degree && lesion.percent > vessel.percent) {
				vessel = &lesion
			}
		}
		if vessel != nil {
			worst = append(worst, *vessel)
		}
	}
	// Within a degree: the left main, then the IVA, the Cx and the CD.
	slices.SortStableFunc(worst, func(a, b coronaryLesion) int { return b.degree - a.degree })
	return worst, read, sound
}

// allRead tells whether every segment was read, but those of the missing side; at least the
// three of the RCA, or the left main and the proximal LAD and LCx, are of the side read.
func (sides CoronarySides) allRead(read map[string]bool) bool {
	for name := range aiSegments {
		if !read[name] && (sides.missing == "" || !slices.Contains(sides.segments, name)) {
			return false
		}
	}
	switch sides.missing {
	case "left":
		return read["prox_rca"] && read["mid_rca"] && read["dist_rca"]
	case "right":
		return read["left_main"] && read["prox_lad"] && read["prox_lcx"]
	}
	return true
}

func (sides CoronarySides) readCoronaries(facts headlineFacts) (lines []HeadlineLine, nothing *statement) {
	worst, read, sound := facts.coronaryLesions()
	notRead, missing := facts.notRead()
	switch {
	case len(worst) > 0:
		// The worst lesion of each vessel.
		text := worst[0].text
		for _, lesion := range worst[1:] {
			text.FR += " ; " + uncapitalizedLesion(lesion.text.FR)
			text.EN += "; " + uncapitalizedLesion(lesion.text.EN)
		}
		lines = append(lines, abnormal(coronaryTopic, text, worst[0].text, 10+worst[0].degree))
		if missing != "" {
			lines = append(lines, HeadlineLine{Topic: coronaryTopic, Text: notRead, Level: LevelNone})
		}
	case sound && sides.checked && sides.missing == missing && sides.allRead(read):
		switch missing {
		case "":
			nothing = &statement{noStenosis, LevelNormal}
		case "right":
			nothing = &statement{Text{FR: notRead.FR + ", pas de sténose significative à gauche", EN: notRead.EN + ", no significant stenosis on the left"}, LevelNone}
		case "left":
			nothing = &statement{Text{FR: notRead.FR + ", pas de sténose significative à droite", EN: notRead.EN + ", no significant stenosis on the right"}, LevelNone}
		}
		if nothing != nil {
			lines = append(lines, HeadlineLine{Topic: coronaryTopic, Text: nothing.text, Level: nothing.level})
		}
	case missing != "":
		lines = append(lines, HeadlineLine{Topic: coronaryTopic, Text: notRead, Level: LevelNone})
	case len(read) > 0 && !sides.checked:
		lines = append(lines, HeadlineLine{Topic: coronaryTopic, Text: sidesUnknown, Level: LevelNone})
	}

	if names, flagged, read := facts.flaggedSegments("deepcoro-jepa.cto-segments"); flagged {
		lines = append(lines, abnormal(occlusionTopic, capital(names), Text{FR: "Occlusion chronique : " + names.FR, EN: "Chronic occlusion: " + names.EN}, 3))
	} else if read && missing == "" {
		lines = append(lines, HeadlineLine{Topic: occlusionTopic, Text: notDetected, Level: LevelNone})
	}
	if names, flagged, _ := facts.flaggedSegments("deepcoro-jepa.thrombus-segments"); flagged {
		lines = append(lines, abnormal(thrombusTopic, capital(names), Text{FR: "Thrombus : " + names.FR, EN: "Thrombus: " + names.EN}, 2))
	}
	var call string
	if facts.value("deepcoro-jepa.lad.physiology", &call) && call == "abnormal" {
		_, text := splitLabel(facts["deepcoro-jepa.lad.physiology"].Sentence.Filled())
		text = capital(withoutBrackets(text))
		lines = append(lines, abnormal(physiologyTopic, text, Text{FR: text.FR + ", IVA", EN: text.EN + ", LAD"}, 1))
	}
	return lines, nothing
}

// uncapitalizedLesion keeps the name of a vessel as it is: "IVA : ..." is not a sentence of ours.
func uncapitalizedLesion(text string) string {
	if strings.Contains(text, ": ") {
		return text
	}
	return uncapitalized(text)
}

// notRead is the side whose vessels were not imaged, in words; "" when there is none.
func (facts headlineFacts) notRead() (text Text, side string) {
	notImaged := func(id string) bool { return facts[id].Reason != nil && facts[id].Reason.Code == notImagedCode }
	left, right := notImaged(coronaryVessels[0]) || notImaged(coronaryVessels[1]), notImaged(coronaryVessels[3])
	switch {
	case left && right:
		return Text{FR: "Coronaires non évaluées", EN: "Coronary arteries not assessed"}, "both"
	case left:
		return Text{FR: "Coronaire gauche non évaluée", EN: "Left coronary not assessed"}, "left"
	case right:
		return Text{FR: "Coronaire droite non évaluée", EN: "Right coronary not assessed"}, "right"
	}
	return Text{}, ""
}

// flaggedSegments are the names of the segments that carry a finding, from the sentence
// "Thrombus : signalement de l'IA, CD moyenne." of the registry.
func (facts headlineFacts) flaggedSegments(id string) (names Text, flagged, read bool) {
	var segments []string
	if !facts.value(id, &segments) {
		return Text{}, false, false
	}
	if len(segments) == 0 {
		return Text{}, false, true
	}
	sentence := facts[id].Sentence.Filled()
	_, namesFR, okFR := strings.Cut(withoutFinalStop(sentence.FR), "signalement de l'IA, ")
	_, namesEN, okEN := strings.Cut(withoutFinalStop(sentence.EN), "flagged by AI, ")
	if !okFR || !okEN { // other words: the sentence as it is, never a finding left out
		return Text{FR: withoutFinalStop(sentence.FR), EN: withoutFinalStop(sentence.EN)}, true, true
	}
	return Text{FR: namesFR, EN: namesEN}, true, true
}

// Findings a model flags, yes or no.

type headlineFlag struct {
	element      string
	topic, alone Text
}

var ecgFlags = []headlineFlag{
	{"deepecg-clip.acute-occlusion", Text{"Occlusion coronarienne aiguë", "Acute coronary occlusion"},
		Text{"Occlusion coronarienne aiguë suspectée", "Acute coronary occlusion suspected"}},
	{"deepecg-clip.structural-disease", Text{"Cardiopathie structurelle", "Structural heart disease"},
		Text{"Cardiopathie structurelle suspectée", "Structural heart disease suspected"}},
	{"deepecg-clip.lvef-40-or-less", Text{"FEVG de 40 % ou moins", "LVEF 40% or less"},
		Text{"FEVG de 40 % ou moins suspectée", "LVEF 40% or less suspected"}},
	{"deepecg-clip.lvef-below-50", Text{"FEVG sous 50 %", "LVEF below 50%"},
		Text{"FEVG sous 50 % suspectée", "LVEF below 50% suspected"}},
	{"deepecg-clip.hcm", Text{"Cardiomyopathie hypertrophique", "Hypertrophic cardiomyopathy"},
		Text{"Cardiomyopathie hypertrophique suspectée", "Hypertrophic cardiomyopathy suspected"}},
}

func flagElements(flags []headlineFlag) []string {
	elements := []string{}
	for _, flag := range flags {
		elements = append(elements, flag.element)
	}
	return elements
}

// readFlags never says normal: in the registry, a finding that is not flagged is not excluded.
func readFlags(flags ...headlineFlag) func(headlineFacts) ([]HeadlineLine, *statement) {
	return func(facts headlineFacts) (lines []HeadlineLine, _ *statement) {
		for index, flag := range flags {
			var flagged bool
			switch {
			case !facts.value(flag.element, &flagged):
			case flagged:
				lines = append(lines, abnormal(flag.topic, Text{FR: "Suspectée", EN: "Suspected"}, flag.alone, len(flags)-index))
			default:
				lines = append(lines, HeadlineLine{Topic: flag.topic, Text: notDetected, Level: LevelNone})
			}
		}
		return lines, nil
	}
}

var (
	syntaxTopic         = Text{FR: "Score SYNTAX", EN: "SYNTAX score"}
	leftVentricleTopic  = Text{FR: "Ventricule gauche", EN: "Left ventricle"}
	rightVentricleTopic = Text{FR: "Ventricule droit", EN: "Right ventricle"}
	aorticValveTopic    = Text{FR: "Valve aortique", EN: "Aortic valve"}

	brackets = regexp.MustCompile(`\s*\([^()]*\)`)
	// The number of "FEVG à l'échographie, estimation par IA : ~58 %."
	printedNumber = map[string]*regexp.Regexp{"fr": regexp.MustCompile(`^[^:]+ : ([~<]?[\d,]+ %)`), "en": regexp.MustCompile(`^[^:]+: ([~<]?[\d.]+%)`)}
	// Where a line of an echo report says how it knows: "(estimation IA, 38 %)".
	howKnown = regexp.MustCompile(` \((?:estimation IA|mesuré|AI estimate|measured).*$`)
)

func withoutBrackets(text Text) Text {
	return Text{FR: brackets.ReplaceAllString(text.FR, ""), EN: brackets.ReplaceAllString(text.EN, "")}
}

// readSyntax shortens "Score SYNTAX inférieur à 23. Score estimé : 12,3 (gauche ...)." The
// value is the class: 2 for 23 or more, 3 for 33 or more. A low score is not a normal exam.
func readSyntax(facts headlineFacts) ([]HeadlineLine, *statement) {
	var class int
	if !facts.value("deepcoro-syntax.band", &class) {
		return nil, nil
	}
	sentence := withoutBrackets(facts["deepcoro-syntax.band"].Sentence.Filled())
	classFR, scoreFR, okFR := strings.Cut(withoutFinalStop(sentence.FR), ". ")
	classEN, scoreEN, okEN := strings.Cut(withoutFinalStop(sentence.EN), ". ")
	shortFR, namedFR := strings.CutPrefix(classFR, "Score SYNTAX ")
	shortEN, namedEN := strings.CutPrefix(classEN, "SYNTAX score ")
	scoreFR, _, _ = strings.Cut(scoreFR, ". ")
	scoreEN, _, _ = strings.Cut(scoreEN, ". ")
	if !okFR || !okEN || !namedFR || !namedEN { // the words of another registry
		if class < 2 {
			return nil, nil
		}
		whole := Text{FR: withoutFinalStop(sentence.FR), EN: withoutFinalStop(sentence.EN)}
		return []HeadlineLine{abnormal(syntaxTopic, whole, whole, 0)}, nil
	}
	text := capital(Text{FR: strings.TrimPrefix(shortFR, "de ") + ", " + uncapitalized(scoreFR), EN: shortEN + ", " + uncapitalized(scoreEN)})
	if class >= 2 {
		return []HeadlineLine{abnormal(syntaxTopic, text, Text{FR: classFR, EN: classEN}, 0)}, nil
	}
	return []HeadlineLine{{Topic: syntaxTopic, Text: text, Level: LevelNone}}, nil
}

// number is the number of an element as the registry prints it: "~58 %".
func (facts headlineFacts) number(id string) (Text, bool) {
	fact := facts[id]
	if !fact.assessed() || fact.Source == nil {
		return Text{}, false
	}
	fr, en := printedNumber["fr"].FindStringSubmatch(fact.Sentence.FR), printedNumber["en"].FindStringSubmatch(fact.Sentence.EN)
	if fr == nil || en == nil {
		return Text{}, false
	}
	return Text{FR: fr[1], EN: en[1]}, true
}

func (facts headlineFacts) lvef(id string) (Text, bool) {
	number, found := facts.number(id)
	return Text{FR: "FEVG " + number.FR, EN: "LVEF " + number.EN}, found
}

// readAngiogramLVEF: the call is "below 40%" or not, so a value that is not flagged gets no
// word: it is not said to be preserved.
func readAngiogramLVEF(facts headlineFacts) ([]HeadlineLine, *statement) {
	text, found := facts.lvef("cathef-clip.lvef")
	var call string
	called := facts.value("cathef-clip.reduced-ef", &call)
	reduced := called && call == "reduced"
	switch {
	case called && strings.Contains(facts["cathef-clip.reduced-ef"].Sentence.FR, "Discordance"):
		// One of the two says that the LVEF is reduced.
		text = Text{FR: text.FR + ", le modèle se contredit", EN: text.EN + ", the model disagrees with itself"}
		if !found {
			return nil, nil
		}
		return []HeadlineLine{abnormal(leftVentricleTopic, text, text, 0)}, nil
	case reduced && found:
		text = Text{FR: text.FR + ", réduite", EN: text.EN + ", reduced"}
		return []HeadlineLine{abnormal(leftVentricleTopic, text, text, 0)}, nil
	case reduced:
		text = Text{FR: "FEVG réduite (< 40 %)", EN: "Reduced LVEF (< 40%)"}
		return []HeadlineLine{abnormal(leftVentricleTopic, text, text, 0)}, nil
	case found:
		return []HeadlineLine{{Topic: leftVentricleTopic, Text: text, Level: LevelNone}}, nil
	}
	return nil, nil
}

func readRightVentricle(facts headlineFacts) ([]HeadlineLine, *statement) {
	var call string
	if !facts.value("deeprv-clip.rv-function", &call) {
		return nil, nil
	}
	switch call {
	case "abnormal":
		return []HeadlineLine{abnormal(rightVentricleTopic, Text{FR: "Fonction systolique anormale", EN: "Abnormal systolic function"},
			Text{FR: "Fonction systolique du VD anormale", EN: "Abnormal RV systolic function"}, 0)}, nil
	case "normal":
		return []HeadlineLine{{Topic: rightVentricleTopic, Text: noAbnormality, Level: LevelNormal}}, nil
	}
	return nil, nil
}

func readMACE(facts headlineFacts) ([]HeadlineLine, *statement) {
	fact := facts["deepcoro-mace.composite-mace"]
	if !fact.assessed() || fact.Source == nil {
		return nil, nil
	}
	topic, text := splitLabel(fact.Sentence.Filled())
	if topic == nil {
		return nil, nil
	}
	return []HeadlineLine{{Topic: *topic, Text: capital(text), Level: LevelNone}}, nil
}

// Echocardiography.

var (
	noAbnormality = Text{FR: "Pas d'anomalie détectée", EN: "No abnormality detected"}
	echoTopic     = Text{FR: "Échocardiographie", EN: "Echocardiography"}
	// The classes of LV systolic function that the models report as reduced, in the words of their reports.
	reducedFunction = map[string]Text{
		"0": {"légèrement réduite", "mildly reduced"}, "1": {"modérément ou sévèrement réduite", "moderately or severely reduced"},
		"mildly_reduced": {"légèrement réduite", "mildly reduced"}, "moderately_reduced": {"modérément réduite", "moderately reduced"},
		"severely_reduced": {"sévèrement réduite", "severely reduced"},
	}
)

// echoRank orders findings by the degree their own words give: severe, then those without a
// degree or moderate ("moderate or severe" is not known to be severe), then mild. Between
// findings of one degree, the LVEF comes first, then the valves.
func echoRank(finding, topic string) int {
	words := strings.ToLower(finding)
	rank := 20
	switch {
	case strings.Contains(strings.NewReplacer("moderate or severe", "", "moderately or severely", "").Replace(words), "severe"):
		rank = 30
	case strings.Contains(words, "mild"):
		rank = 10
	}
	switch {
	case strings.Contains(words, "lvef") || strings.Contains(words, "lv systolic function"):
		return rank + 2
	case strings.Contains(strings.ToLower(topic), "valve"):
		return rank + 1
	}
	return rank
}

func readMeasuredEcho(facts headlineFacts) (lines []HeadlineLine, _ *statement) {
	if text, found := facts.number(measuredLVEF); found {
		lines = append(lines, HeadlineLine{Topic: leftVentricleTopic, Level: LevelNone,
			Text: Text{FR: "FEVG mesurée " + text.FR, EN: "Measured LVEF " + text.EN}})
	}
	var grade string
	if facts.value("echo-sr.as-grade", &grade) {
		text := withoutBrackets(facts["echo-sr.as-grade"].Sentence.Filled())
		text = Text{FR: withoutFinalStop(text.FR), EN: withoutFinalStop(text.EN)}
		if grade == "mild" || grade == "moderate" || grade == "severe" {
			lines = append(lines, abnormal(aorticValveTopic, text, text, echoRank(grade, aorticValveTopic.EN)))
		} else {
			lines = append(lines, HeadlineLine{Topic: aorticValveTopic, Text: text, Level: LevelNone})
		}
	}
	return lines, nil
}

// readEcho reads the conclusion of the model's own report: its findings, or an empty list
// when it looked and flagged nothing. A conclusion that says that something is missing is not
// an empty one.
func readEcho(model string) func(headlineFacts) ([]HeadlineLine, *statement) {
	return func(facts headlineFacts) (lines []HeadlineLine, nothing *statement) {
		lvef, hasLVEF := facts.lvef(model + ".lvef")
		var conclusion []Text
		var notes struct {
			NotListed  json.RawMessage `json:"notListed"`
			Incomplete json.RawMessage `json:"incomplete"`
		}
		read := facts.value(model+".conclusion", &conclusion)
		if details := facts[model+".conclusion"].Details; read && len(details) > 0 && json.Unmarshal(details, &notes) != nil {
			read = false
		}
		ventricle := HeadlineLine{Topic: leftVentricleTopic, Text: lvef, Level: LevelNone}
		if !read {
			// Without the report, the class the model gives LV systolic function.
			var class string
			if facts.value(model+".lv-systolic-function", &class) {
				if word, reduced := reducedFunction[class]; reduced {
					ventricle = leftVentricle(lvef, hasLVEF, Text{FR: "Fonction systolique VG " + word.FR, EN: capitalized(word.EN) + " LV systolic function"})
				}
			}
			if ventricle.Level != LevelNone || hasLVEF {
				lines = append(lines, ventricle)
			}
			return lines, nil
		}
		findings := []HeadlineLine{}
		for _, line := range conclusion {
			topicFR, textFR, okFR := strings.Cut(line.FR, " — ")
			topicEN, textEN, okEN := strings.Cut(line.EN, " — ")
			if !okFR || !okEN {
				continue // the note that points to rows of the report; the conclusion is then not empty
			}
			topic, finding := Text{FR: topicFR, EN: topicEN}, Text{FR: howKnown.ReplaceAllString(textFR, ""), EN: howKnown.ReplaceAllString(textEN, "")}
			if strings.HasSuffix(finding.EN, "reduced LVEF") {
				// Read from the measured value: its number, not the model's.
				measured, found := facts.number(measuredLVEF)
				word := strings.TrimPrefix(finding.FR, "FEVG ")
				if found && word != finding.FR {
					finding = Text{FR: "FEVG " + measured.FR + ", " + word, EN: "LVEF " + measured.EN + ", " + uncapitalized(strings.TrimSuffix(finding.EN, " LVEF"))}
				}
				ventricle = abnormal(leftVentricleTopic, finding, finding, echoRank(textEN, topicEN))
				hasLVEF = true
			} else if strings.HasSuffix(finding.EN, "reduced LV systolic function") {
				ventricle = leftVentricle(lvef, hasLVEF, finding)
				hasLVEF = true
			} else {
				findings = append(findings, abnormal(topic, finding, finding, echoRank(finding.EN, topic.EN)))
			}
		}
		// A report that names no finding while the model calls the function reduced is not a normal one.
		var class string
		if ventricle.Level == LevelNone && facts.value(model+".lv-systolic-function", &class) {
			if word, reduced := reducedFunction[class]; reduced {
				ventricle = leftVentricle(lvef, hasLVEF, Text{FR: "Fonction systolique VG " + word.FR, EN: capitalized(word.EN) + " LV systolic function"})
			}
		}
		if hasLVEF || ventricle.Level != LevelNone {
			lines = append(lines, ventricle)
		}
		lines = append(lines, findings...)
		if ventricle.Level == LevelNone && len(conclusion) == 0 && len(notes.NotListed) == 0 && len(notes.Incomplete) == 0 {
			lines = append(lines, HeadlineLine{Topic: echoTopic, Text: noAbnormality, Level: LevelNone})
			said := noAbnormality
			if hasLVEF {
				said = Text{FR: lvef.FR + ", " + uncapitalized(said.FR), EN: lvef.EN + ", " + uncapitalized(said.EN)}
			}
			nothing = &statement{said, LevelNone}
		}
		return lines, nothing
	}
}

// leftVentricle is the line of a reduced function, with the LVEF when there is one. The two
// come from two outputs of the model: "réduite" is said of the function, not of the number.
func leftVentricle(lvef Text, hasLVEF bool, finding Text) HeadlineLine {
	text := finding
	if hasLVEF {
		text = Text{FR: lvef.FR + ", " + uncapitalized(finding.FR), EN: lvef.EN + ", " + uncapitalized(finding.EN)}
	}
	return abnormal(leftVentricleTopic, text, text, echoRank(finding.EN, leftVentricleTopic.EN))
}
