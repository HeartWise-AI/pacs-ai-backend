package entity

import (
	"cmp"
	"encoding/json"
	"math"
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
// Nothing here compares a number with a limit, but the LVEF of an echo: see normalLVEF.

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
	// lvef: an LVEF that is reduced, with its number. function: the same without a number.
	lvef, function bool
	// measured is the number of an lvef line that was measured, not estimated.
	measured Text
	// graded: the line has the degree that its model gives, and the note of the report.
	graded bool
}

// Headline is the main result of one exam. Text is nil when nothing can be said.
type Headline struct {
	Text      *Text
	Level     string
	ModelName string
	Lines     []HeadlineLine
}

type headlineFacts map[string]Fact

// statement is the headline that a model gives an exam on which it found nothing: LevelNormal,
// or LevelNone when it did not see a part. An echo has no such words, only its LVEF.
type statement struct {
	text  Text
	level string
	lvef  bool // the text is an LVEF
}

// headlineModel reads the elements of one model. nothing is its statement for an exam without
// a finding, nil when it has none.
type headlineModel struct {
	name     string
	elements []headlineElement
	// lead: its abnormal lines come before those of the other models.
	lead bool
	// echo: it reads the echocardiogram.
	echo bool
	// decides: the exam has no quiet headline unless this model, when it has a result, says so.
	decides bool
	// coronary: it reads the coronary arteries, so that what it does not find means nothing
	// unless both sides are known to have been read.
	coronary bool
	read     func(facts headlineFacts) (lines []HeadlineLine, nothing *statement)
}

// headlineElement is one element of a model.
type headlineElement struct {
	id string
	// known tells whether the reader of the model recognises the value.
	known func(facts headlineFacts, id string) bool
	// nothingToRead is the reason (not_valid, in French) of an element whose images or
	// measurement the exam does not have; "" when the element must have a value.
	nothingToRead string
}

const (
	noLeftRun     = "aucune injection de la coronaire gauche lisible"
	noCoronaryRun = "aucune injection coronaire lisible"
	noMeasure     = "non mesuré pendant l'échographie"
	noDoppler     = "aucun Doppler aortique mesuré"
)

// headlineModels are the models with words in the element registry, in the order their
// lines are shown. DeepCORO-CTO is not here: all its elements begin with "if a chronic
// occlusion is confirmed", and it names an artery on every exam.
var headlineModels = []headlineModel{
	{name: CoronaryModel, lead: true, decides: true, coronary: true, elements: []headlineElement{
		{id: "deepcoro-jepa.vessel.left-main", known: knownVessel}, {id: "deepcoro-jepa.vessel.lad", known: knownVessel},
		{id: "deepcoro-jepa.vessel.lcx", known: knownVessel}, {id: "deepcoro-jepa.vessel.rca", known: knownVessel},
		{id: "deepcoro-jepa.cto-segments", known: knownSegments}, {id: "deepcoro-jepa.thrombus-segments", known: knownSegments},
		{id: physiologyElement, known: oneOf("abnormal not_abnormal")}}},
	{name: "DeepCORO-SCAD", coronary: true, read: readFlags(headlineFlag{"deepcoro-scad.suspected", Text{"Dissection spontanée", "Spontaneous dissection"},
		Text{"Dissection coronarienne spontanée suspectée", "Spontaneous coronary artery dissection suspected"}}),
		elements: []headlineElement{{id: "deepcoro-scad.suspected", known: knownFlag}}},
	{name: "DeepCORO-SYNTAX", read: readSyntax, elements: []headlineElement{{id: "deepcoro-syntax.band", known: knownSyntaxClass}}},
	{name: "CathEF-CLIP", read: readAngiogramLVEF, elements: []headlineElement{
		{id: "cathef-clip.lvef", known: knownNumber, nothingToRead: noLeftRun},
		{id: "cathef-clip.reduced-ef", known: oneOf("reduced preserved"), nothingToRead: noLeftRun}}},
	{name: "DeepRV-CLIP", read: readRightVentricle, elements: []headlineElement{
		{id: "deeprv-clip.rv-function", known: oneOf("abnormal normal"), nothingToRead: noCoronaryRun}}},
	{name: "DeepCORO-MACE", read: readMACE, elements: []headlineElement{{id: maceRiskElement, known: knownRiskGroup}}},
	{name: "echo-sr-measurements", lead: true, echo: true, read: readMeasuredEcho, elements: []headlineElement{
		{id: measuredLVEF, known: knownNumber, nothingToRead: noMeasure},
		{id: "echo-sr.as-grade", known: oneOf("none none_or_mild mild moderate severe"), nothingToRead: noDoppler}}},
	{name: "PanEcho", lead: true, echo: true, decides: true, read: readEcho("panecho"), elements: []headlineElement{
		{id: "panecho.lvef", known: knownNumber}, {id: "panecho.lv-systolic-function", known: oneOf("0 1 2")},
		{id: "panecho.conclusion", known: knownLines}}},
	{name: "EchoAlign", lead: true, echo: true, decides: true, read: readEcho("echoalign"), elements: []headlineElement{
		{id: "echoalign.lvef", known: knownNumber},
		{id: "echoalign.lv-systolic-function", known: oneOf("normal mildly_reduced moderately_reduced severely_reduced")},
		{id: "echoalign.conclusion", known: knownLines}}},
	{name: "DeepECG-CLIP-DINOv3", lead: true, decides: true, read: readFlags(ecgFlags...), elements: flagElements(ecgFlags)},
}

// CoronaryModel is the model that leads an angiogram.
const CoronaryModel = "DeepCORO-JEPA"

// notImagedCode is the reason of the registry for a vessel of a side without a video.
const notImagedCode = "not_imaged"

const (
	measuredLVEF      = "echo-sr.lvef"
	physiologyElement = "deepcoro-jepa.lad.physiology"
	maceRiskElement   = "deepcoro-mace.risk-group"
)

// HeadlineElements are the elements to resolve for the models that have a result.
func HeadlineElements(models []string) []string {
	elements := []string{}
	for _, model := range headlineModels {
		if slices.Contains(models, model.name) {
			for _, element := range model.elements {
				elements = append(elements, element.id)
			}
		}
	}
	return elements
}

// readWhole is the one condition of a headline without a finding, whatever the models of the
// exam: every element asked for came back from its model, no later run of that model failed
// or is unfinished, and the element has words and a value that its reader recognises, or a
// reason that hides nothing.
func (facts headlineFacts) readWhole(models []string, sides CoronarySides) bool {
	for _, model := range headlineModels {
		if !slices.Contains(models, model.name) {
			continue
		}
		for _, element := range model.elements {
			fact := facts[element.id]
			if fact.Source == nil || fact.Source.ModelName != model.name || fact.Source.NewerRun != nil {
				return false
			}
			if fact.State == ElementAssessed && !blank(*fact.Sentence) && element.known(facts, element.id) {
				continue
			}
			if fact.State == ElementAssessed || !facts.hidesNothing(element, sides) {
				return false
			}
		}
	}
	return true
}

// hidesNothing tells whether an element has no value because there was nothing to read:
//   - the side of the coronary tree has no video, and the vessel lines say it too;
//   - no readable image or no measurement, in the very words of the registry: not_valid is
//     also the code of values that disagree and of an unexpected unit;
//   - no predicted physiology in the stored result. value_missing alone also covers a call
//     without its number.
//
// A value missing anywhere else, or an output that this version does not describe, may be a finding.
func (facts headlineFacts) hidesNothing(element headlineElement, sides CoronarySides) bool {
	reason := facts[element.id].Reason
	if reason == nil {
		return false
	}
	switch reason.Code {
	case notImagedCode:
		_, side := facts.notRead()
		return side != ""
	case "not_valid":
		return element.nothingToRead != "" && reason.FR == element.nothingToRead
	case "value_missing":
		return element.id == physiologyElement && sides.checked && !sides.physiology
	}
	return false
}

func blank(text Text) bool {
	return withoutFinalStop(text.FR) == "" || withoutFinalStop(text.EN) == ""
}

func knownVessel(facts headlineFacts, id string) bool { return len(aiSegmentsOf(facts[id])) > 0 }

func knownFlag(facts headlineFacts, id string) bool {
	var flagged bool
	return facts.value(id, &flagged)
}

func knownSegments(facts headlineFacts, id string) bool {
	var segments []string
	return facts.value(id, &segments) && !slices.ContainsFunc(segments, func(name string) bool { return !aiSegments[name] })
}

func knownSyntaxClass(facts headlineFacts, id string) bool {
	var class int
	return facts.value(id, &class) && class >= 0 && class <= 3
}

func knownNumber(facts headlineFacts, id string) bool {
	var number float64
	_, found := facts.number(id)
	_, unreadable := facts.measuredBeside(id)
	return found && !unreadable && facts.value(id, &number) && number > 0 && number <= 100
}

func knownRiskGroup(facts headlineFacts, id string) bool {
	return oneOf("low intermediate high")(facts, id) && len(readRiskGroup(facts)) > 0
}

func knownLines(facts headlineFacts, id string) bool {
	var lines []Text
	return facts.value(id, &lines) && !slices.ContainsFunc(lines, blank)
}

func oneOf(values string) func(headlineFacts, string) bool {
	known := set(values)
	return func(facts headlineFacts, id string) bool {
		var value string
		return facts.value(id, &value) && known[value]
	}
}

// HeadlineOf reads the headline and the lines of one exam. facts are the elements of
// HeadlineElements(models), all read from the runs the exam shows. complete is false when
// a result of the exam was left out (made on a part of it, or by another run than the one
// shown): the exam is then never called normal. sides is what CoronaryModel read, asked for
// only when CoronarySidesDecide.
func HeadlineOf(models []string, facts []Fact, sides CoronarySides, complete bool) Headline {
	known, sidesNotStated := headlineFacts{}, map[string]bool{}
	for _, fact := range facts {
		if fact.Sentence == nil {
			fact.Sentence = &Text{} // an abnormal value without words is still a finding
		}
		// Every element repeats it: it is taken out here, and said once for the exam.
		sentence := Text{FR: strings.ReplaceAll(fact.Sentence.FR, sidesNotStatedNote.FR, ""), EN: strings.ReplaceAll(fact.Sentence.EN, sidesNotStatedNote.EN, "")}
		sidesNotStated[fact.ID] = sentence != *fact.Sentence || fact.Reason != nil && fact.Reason.Code == "sides_not_stated"
		fact.Sentence = &sentence
		known[fact.ID] = fact
	}
	headline := Headline{Level: LevelNone, Lines: []HeadlineLine{}}
	var nothing *statement
	echo, nothingModel, undecided := false, "", !complete || !known.readWhole(models, sides)
	for _, model := range headlineModels {
		if !slices.Contains(models, model.name) {
			continue
		}
		echo = echo || model.echo
		read := model.read
		if model.name == CoronaryModel {
			read = sides.readCoronaries
		}
		lines, says := read(known)
		source := known.source(model.elements)
		for _, line := range lines {
			if line.Text == notDetected && model.coronary && !(sides.checked && sides.missing == "") {
				continue
			}
			if line.Level == LevelAbnormal && blank(line.Text) {
				line.Text = Text{FR: "Anomalie détectée", EN: "Abnormality detected"}
				line.alone = Text{FR: line.Topic.FR + " : anomalie détectée", EN: line.Topic.EN + ": abnormality detected"}
			}
			line.Source, line.lead = source, model.lead
			headline.Lines = append(headline.Lines, line)
		}
		if slices.ContainsFunc(model.elements, func(element headlineElement) bool { return sidesNotStated[element.id] }) {
			undecided = true
			if !slices.ContainsFunc(headline.Lines, func(line HeadlineLine) bool { return line.Text == sidesUnknown }) {
				headline.Lines = append(headline.Lines, HeadlineLine{Topic: coronaryTopic, Text: sidesUnknown, Level: LevelNone, Source: source})
			}
		}
		if says == nil {
			undecided = undecided || model.decides
		} else if nothing == nil {
			nothing, nothingModel = says, source.ModelName
		}
	}
	apart, disagree := known.lvefsApart()
	lvef := headline.lvefFinding(apart, disagree, echo)
	// The one order of the findings: those of the models that lead, then the rank, then the
	// order of the lines. All that is said of the LVEF competes once, in the place of its first line.
	var worst *HeadlineLine
	compete := func(line *HeadlineLine) {
		if worst == nil || line.lead && !worst.lead || line.lead == worst.lead && line.rank > worst.rank {
			worst = line
		}
	}
	for index := range headline.Lines {
		if line := &headline.Lines[index]; line.reducesLV() {
			compete(lvef)
		} else if line.Level == LevelAbnormal {
			compete(line)
		}
	}
	if lvef != nil {
		compete(lvef) // two values, and no model calls its own reduced
	}
	switch {
	case worst != nil:
		headline.Text, headline.Level, headline.ModelName = &worst.alone, LevelAbnormal, worst.Source.ModelName
	case disagree && nothing != nil && nothing.lvef && !undecided:
		headline.Text, headline.Level, headline.ModelName = &apart.text, LevelNone, apart.model
	case nothing != nil && !undecided:
		headline.Text, headline.Level, headline.ModelName = &nothing.text, nothing.level, nothingModel
	}
	return headline
}

// reducesLV tells whether a line says that the LVEF, or the systolic function of the LV, is reduced.
func (line HeadlineLine) reducesLV() bool { return line.lvef || line.function }

// lvefFinding is all that the lines of an exam say of a reduced LVEF, as one finding; nil when
// they say nothing. echo: a model read an echocardiogram. Its place among the findings
// (lvefSeverity) and its words (lvefWords) are found apart, and the words change nothing of the place.
func (headline Headline) lvefFinding(apart lvefs, disagree, echo bool) *HeadlineLine {
	finding := headline.lvefWords(apart, disagree)
	if finding == nil {
		return nil
	}
	said := *finding
	said.rank, said.lead = headline.lvefSeverity(apart.measured, echo)
	return &said
}

// lvefSeverity is the rank of the LVEF of an exam, and whether it competes with the findings of
// the models that lead. measured is the measured LVEF, if any. The rank is that of the measured
// lines when one is reduced; or else the most severe degree that a model gives, an LVEF that is
// reduced without a degree being ranked as a moderate one.
func (headline Headline) lvefSeverity(measured Text, echo bool) (rank int, lead bool) {
	const mild, noDegree = "mild LVEF", "LVEF"
	rank = -1 // no model calls it reduced: after any finding
	isMeasured := slices.ContainsFunc(headline.Lines, func(line HeadlineLine) bool { return line.lvef && line.measured != Text{} })
	for _, line := range headline.Lines {
		if !line.reducesLV() {
			continue
		}
		lead = lead || line.lead
		if isMeasured && line.measured == (Text{}) || headline.gradedElsewhere(line) {
			continue
		}
		rank = max(rank, line.rank)
	}
	switch {
	case rank < 0:
		return rank, false
	case isMeasured:
		return rank, lead || echo
	case !lead && echo:
		// Reduced for the angiogram only, not for the echo: before a mild finding of the echo,
		// after a moderate one.
		return echoRank(mild, leftVentricleTopic.EN), true
	case measured != Text{}:
		return min(rank, echoRank(noDegree, leftVentricleTopic.EN)), lead // the measured value is normal
	}
	return rank, lead
}

// lvefWords is the line with the words of the headline on a reduced LVEF: the values that
// disagree, or else the leading line, or else the function without a number.
func (headline Headline) lvefWords(apart lvefs, disagree bool) *HeadlineLine {
	var lvef, function *HeadlineLine
	for index := range headline.Lines {
		line := &headline.Lines[index]
		if line.lvef && (line.measured == Text{} || !headline.gradedElsewhere(*line)) && (lvef == nil || line.before(*lvef)) {
			lvef = line
		}
		if line.function && (function == nil || line.rank > function.rank) {
			function = line
		}
	}
	isMeasured := lvef != nil && lvef.measured != Text{}
	switch {
	case disagree && apart.reduced && (lvef != nil || function == nil) &&
		!(isMeasured && !sameLVEF(lvef.measured, apart.measured)): // a measured value that only a report has goes before the others
		both := abnormal(leftVentricleTopic, apart.text, apart.text, 0)
		both.Source.ModelName = apart.model
		return &both
	case function != nil && !isMeasured && (lvef == nil || function.rank > lvef.rank):
		return function
	}
	return lvef
}

// gradedElsewhere tells whether another line gives the degree of an LVEF that has none: the
// same measured number in the report of a model, or the estimate of the same model.
func (headline Headline) gradedElsewhere(line HeadlineLine) bool {
	return line.lvef && !line.graded && slices.ContainsFunc(headline.Lines, func(other HeadlineLine) bool {
		return other.graded && sameLVEF(other.measured, line.measured) && (line.measured != Text{} || other.Source.ModelName == line.Source.ModelName)
	})
}

// before compares two lines of a reduced LVEF, line being the later one: a measured one goes
// before an estimate, and the first model of the lines before the next, but an echo before the
// angiogram. Among measured lines, or lines of one model, it is the more severe, then the lower.
func (line HeadlineLine) before(best HeadlineLine) bool {
	measured := line.measured != Text{}
	switch {
	case measured != (best.measured != Text{}):
		return measured
	case line.rank != best.rank && (measured || line.Source.ModelName == best.Source.ModelName):
		return line.rank > best.rank
	case measured:
		value, _ := lvefValue(line.measured)
		lowest, _ := lvefValue(best.measured)
		if value != lowest {
			return value < lowest
		}
	}
	return line.lead && !best.lead
}

// source is the run of these elements, which are of one model.
func (facts headlineFacts) source(elements []headlineElement) FactSource {
	for _, element := range elements {
		if source := facts[element.id].Source; source != nil {
			return *source
		}
	}
	return FactSource{}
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
	if text == "" {
		return ""
	}
	first, size := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(first)) + text[size:]
}

func uncapitalized(text string) string {
	if text == "" {
		return ""
	}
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
	// How the sentence of an element says it.
	sidesNotStatedNote = Text{FR: " (coronaires filmées non précisées)", EN: " (imaged coronary arteries not stated)"}
	sidesUnknown       = Text{FR: "Coronaires filmées non précisées", EN: "Imaged coronary arteries not stated"}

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
	// physiology: the result holds a predicted physiology, a number or a call.
	physiology bool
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
			Physiology map[string]any `json:"lad_physiology"`
			Reading    struct {
				Physiology any `json:"physiology"`
			} `json:"final_reading"`
		} `json:"predictions"`
	}
	if json.Unmarshal(result, &stored) != nil || !stored.Predictions.SideCheck.Available {
		return CoronarySides{}
	}
	check := stored.Predictions.SideCheck
	sides := CoronarySides{checked: true, segments: check.Segments}
	sides.physiology = stored.Predictions.Reading.Physiology != nil
	for _, output := range []string{"ffr", "ifr", "ffr_abnormal", "ifr_abnormal"} {
		sides.physiology = sides.physiology || stored.Predictions.Physiology[output] != nil
	}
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
			nothing = &statement{text: noStenosis, level: LevelNormal}
		case "right":
			nothing = &statement{level: LevelNone, text: Text{FR: notRead.FR + ", pas de sténose significative à gauche", EN: notRead.EN + ", no significant stenosis on the left"}}
		case "left":
			nothing = &statement{level: LevelNone, text: Text{FR: notRead.FR + ", pas de sténose significative à droite", EN: notRead.EN + ", no significant stenosis on the right"}}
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
	} else if read {
		lines = append(lines, HeadlineLine{Topic: occlusionTopic, Text: notDetected, Level: LevelNone})
	}
	if names, flagged, _ := facts.flaggedSegments("deepcoro-jepa.thrombus-segments"); flagged {
		lines = append(lines, abnormal(thrombusTopic, capital(names), Text{FR: "Thrombus : " + names.FR, EN: "Thrombus: " + names.EN}, 2))
	}
	var call string
	if facts.value(physiologyElement, &call) && call == "abnormal" {
		_, text := splitLabel(facts[physiologyElement].Sentence.Filled())
		text = capital(withoutDetails(text))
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

func flagElements(flags []headlineFlag) []headlineElement {
	elements := []headlineElement{}
	for _, flag := range flags {
		elements = append(elements, headlineElement{id: flag.element, known: knownFlag})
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
	maceTopic           = Text{FR: "MACE à 1 an", EN: "MACE at 1 year"}
	aorticValveTopic    = Text{FR: "Valve aortique", EN: "Aortic valve"}

	// The brackets that only say how a value was found. Any other one stays: it may limit the
	// finding or contradict it ("mesurée, discordante").
	detailBrackets = regexp.MustCompile(`\s*\((?:gauche \+ droite|left \+ right|gauche [\d,]+ \+ droite [\d,]+|left [\d.]+ \+ right [\d.]+|` +
		`mesurée?|measured|IVA proximale et moyenne|prox and mid LAD|[^()]*(?:probabilité anormale|probability abnormal) [^()]*)\)`)
	// "(valeur mesurée à l'échographie : 55 %)", beside the LVEF that a model estimates.
	besideFR = regexp.MustCompile(`\(valeur mesurée à l'échographie : ([^()]*)\)`)
	besideEN = regexp.MustCompile(`\(measured by echo: ([^()]*)\)`)
	percent  = regexp.MustCompile(`^[~<]?(\d+(?:[.,]\d+)?) ?%$`)
	// The LVEF that a conclusion line gives itself: "(mesuré : FEVG 35 %)", "(estimation IA : 38 % ± 9,7)".
	// "(estimation IA, 36 %)" is the probability of a class.
	ownLVEF = regexp.MustCompile(`\((mesuré|measured|estimation IA|AI estimate) ?: (?:(?:[^()]*[; ])?(?:FEVG|LVEF) )?(\d+(?:[.,]\d+)?)(?: ?%| ±)`)
	// The number of "FEVG à l'échographie, estimation par IA : ~58 %."
	printedNumber = map[string]*regexp.Regexp{"fr": regexp.MustCompile(`^[^:]+ : ([~<]?[\d,]+ %)`), "en": regexp.MustCompile(`^[^:]+: ([~<]?[\d.]+%)`)}
	// Where a line of an echo report says how it knows: "(estimation IA, 38 %)".
	howKnown = regexp.MustCompile(` \((?:estimation IA|mesuré|AI estimate|measured).*$`)
)

func withoutDetails(text Text) Text {
	return Text{FR: detailBrackets.ReplaceAllString(text.FR, ""), EN: detailBrackets.ReplaceAllString(text.EN, "")}
}

// readSyntax shortens "Score SYNTAX inférieur à 23. Score estimé : 12,3 (gauche ...)." The
// value is the class: 2 for 23 or more, 3 for 33 or more. A low score is not a normal exam.
func readSyntax(facts headlineFacts) ([]HeadlineLine, *statement) {
	var class int
	if !facts.value("deepcoro-syntax.band", &class) {
		return nil, nil
	}
	sentence := withoutDetails(facts["deepcoro-syntax.band"].Sentence.Filled())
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

// number is the LVEF of an element as the registry prints it: "~58 %". One that is not possible is not read.
func (facts headlineFacts) number(id string) (Text, bool) {
	fact := facts[id]
	if !fact.assessed() || fact.Source == nil {
		return Text{}, false
	}
	fr, en := printedNumber["fr"].FindStringSubmatch(fact.Sentence.FR), printedNumber["en"].FindStringSubmatch(fact.Sentence.EN)
	if fr == nil || en == nil {
		return Text{}, false
	}
	number := Text{FR: fr[1], EN: en[1]}
	if !possibleLVEF(number) {
		return Text{}, false
	}
	return number, true
}

// normalLVEF: under it, a measured LVEF is reduced, and an AI estimate too. It is the first cut
// of the reports of PanEcho and EchoAlign: echo_report_thresholds.json (inference-models/*/data),
// measuredRules, id "lvef", compare "lt", cuts 50, 40, 30. Their aiRules name the same rule for
// the estimate. As there, the number is compared as it is printed.
const normalLVEF = 50

var reducedWord = Text{FR: "réduite", EN: "reduced"}

func reducedLVEF(number Text) bool {
	value, read := lvefValue(number)
	return read && value < normalLVEF
}

func lvefValue(number Text) (float64, bool) {
	digits := percent.FindStringSubmatch(number.EN)
	if digits == nil {
		return 0, false
	}
	value, err := strconv.ParseFloat(digits[1], 64)
	return value, err == nil
}

// possibleLVEF tells whether a number can be an LVEF, and is the same in the two languages.
func possibleLVEF(number Text) bool {
	value, read := lvefValue(number)
	digits := percent.FindStringSubmatch(number.FR)
	return read && value > 0 && value <= 100 && digits != nil && strings.ReplaceAll(digits[1], ",", ".") == percent.FindStringSubmatch(number.EN)[1]
}

// measuredNumber is the LVEF of echo-sr-measurements.
func (facts headlineFacts) measuredNumber() (Text, bool) { return facts.number(measuredLVEF) }

// sameLVEF tells whether two measured numbers are one measurement: the report of a model prints
// it without decimals (echo_report.py, digits 0), the record with its own. A half can go either
// way, as the report rounds the value and not its print.
func sameLVEF(a, b Text) bool {
	first, readFirst := lvefValue(a)
	second, readSecond := lvefValue(b)
	if !readFirst || !readSecond {
		return a == b
	}
	whole := first == math.Trunc(first) || second == math.Trunc(second)
	return first == second || whole && math.Abs(first-second) <= 0.5
}

// measuredBeside is the measured LVEF that study-service adds to the sentence of an estimate.
func (facts headlineFacts) measuredBeside(id string) (number Text, unreadable bool) {
	fact := facts[id]
	if !fact.assessed() {
		return Text{}, false
	}
	fr, en := besideFR.FindStringSubmatch(fact.Sentence.FR), besideEN.FindStringSubmatch(fact.Sentence.EN)
	if fr == nil && en == nil {
		return Text{}, false
	}
	if fr == nil || en == nil || !possibleLVEF(Text{FR: fr[1], EN: en[1]}) {
		return Text{}, true
	}
	return Text{FR: fr[1], EN: en[1]}, false
}

// measured is the measured LVEF of the exam, for a model that estimates it, and its line when
// echo-sr-measurements does not give it.
func (facts headlineFacts) measured(id string) (number Text, found bool, lines []HeadlineLine) {
	if number, found = facts.measuredNumber(); found {
		return number, true, nil
	}
	number, unreadable := facts.measuredBeside(id)
	switch {
	case unreadable:
		return Text{}, false, []HeadlineLine{{Topic: leftVentricleTopic, Text: Text{FR: "FEVG mesurée illisible", EN: "Measured LVEF unreadable"}, Level: LevelNone}}
	case number == Text{}:
		return Text{}, false, nil
	}
	return number, true, []HeadlineLine{measuredLine(number)}
}

func measuredText(number Text) Text {
	return Text{FR: "FEVG mesurée : " + number.FR, EN: "Measured LVEF: " + number.EN}
}

func measuredLine(number Text) HeadlineLine {
	text := measuredText(number)
	if !reducedLVEF(number) {
		return HeadlineLine{Topic: leftVentricleTopic, Text: text, Level: LevelNone}
	}
	line := reducedLine(text, reducedWord)
	line.measured = number
	return line
}

// reducedLine is an LVEF with the word for it, which orders it.
func reducedLine(lvef, word Text) HeadlineLine {
	text := Text{FR: lvef.FR + ", " + word.FR, EN: lvef.EN + ", " + word.EN}
	line := abnormal(leftVentricleTopic, text, text, echoRank(word.EN+" LVEF", leftVentricleTopic.EN))
	line.lvef = true
	return line
}

// lvefSources are the elements that estimate an LVEF, in the order in which a report takes them,
// after the measured one: concept "lvef" of report_elements.json in study-service.
var lvefSources = []string{"panecho.lvef", "echoalign.lvef", "cathef-clip.lvef"}

// lvefsFarApart is the difference, in points, from which the headline gives both values.
const lvefsFarApart = 10

// lvefs are the LVEF values of an exam that do not say the same.
type lvefs struct {
	text    Text
	reduced bool   // one of them at least
	model   string // the one that a report takes
	// measured is the measured one, given also when the values say the same.
	measured Text
}

// lvefsApart is the headline of an exam on which two values, as they are printed, are far apart
// or on two sides of normalLVEF: all of them, the measured one first, then the lowest.
func (facts headlineFacts) lvefsApart() (apart lvefs, found bool) {
	type estimate struct {
		number Text
		value  float64
	}
	var estimates []estimate
	measured, hasMeasured := facts.measuredNumber()
	if hasMeasured {
		apart.model = facts[measuredLVEF].Source.ModelName
	}
	for _, id := range lvefSources {
		if beside, _ := facts.measuredBeside(id); !hasMeasured && beside != (Text{}) && facts[id].Source != nil {
			measured, hasMeasured, apart.model = beside, true, facts[id].Source.ModelName
		}
		number, printed := facts.number(id)
		if !printed {
			continue
		}
		value, _ := lvefValue(number)
		if apart.model == "" {
			apart.model = facts[id].Source.ModelName
		}
		if !slices.ContainsFunc(estimates, func(other estimate) bool { return other.value == value }) {
			estimates = append(estimates, estimate{number, value})
		}
	}
	apart.measured = measured
	if len(estimates) == 0 {
		return apart, false
	}
	slices.SortFunc(estimates, func(a, b estimate) int { return cmp.Compare(a.value, b.value) })
	low, high := estimates[0].value, estimates[len(estimates)-1].value
	if value, read := lvefValue(measured); hasMeasured && read {
		low, high = min(low, value), max(high, value)
	}
	if math.Round((high-low)*10) < lvefsFarApart*10 && (low < normalLVEF) == (high < normalLVEF) {
		return apart, false
	}
	numbers := estimates[0].number
	for index, other := range estimates[1:] {
		before := Text{FR: ", ", EN: ", "}
		if index == len(estimates)-2 {
			before = Text{FR: " ou ", EN: " or "}
		}
		numbers = numbers.with(before).with(other.number)
	}
	switch {
	case !hasMeasured:
		apart.text = Text{FR: "FEVG " + numbers.FR + " selon le modèle", EN: "LVEF " + numbers.EN + " depending on the model"}
	case len(estimates) == 1:
		apart.text = measuredText(measured).with(Text{FR: ", estimation IA : ", EN: ", AI estimate: "}).with(numbers)
	default:
		apart.text = measuredText(measured).with(Text{FR: ", estimations IA : ", EN: ", AI estimates: "}).with(numbers)
	}
	if apart.reduced = low < normalLVEF; high < normalLVEF {
		apart.text = apart.text.with(Text{FR: ", " + reducedWord.FR, EN: ", " + reducedWord.EN})
	}
	return apart, true
}

// readAngiogramLVEF: the call is "below 40%" or not, so a value that is not flagged gets no
// word: it is not said to be preserved.
func readAngiogramLVEF(facts headlineFacts) ([]HeadlineLine, *statement) {
	const lvef, reducedCall = "cathef-clip.lvef", "cathef-clip.reduced-ef"
	_, _, lines := facts.measured(lvef)
	number, found := facts.number(lvef)
	text := Text{FR: "FEVG", EN: "LVEF"}
	if found {
		text = Text{FR: "FEVG " + number.FR, EN: "LVEF " + number.EN}
	}
	var call string
	reduced := facts.value(reducedCall, &call) && call == "reduced"
	contradicts := facts.contradicts(lvef) || facts.contradicts(reducedCall)
	switch {
	case contradicts:
		// The number and the call disagree: one of the two says that the LVEF is reduced.
		if !found && reduced {
			text = Text{FR: "FEVG réduite", EN: "Reduced LVEF"}
		}
		text = Text{FR: text.FR + ", le modèle se contredit", EN: text.EN + ", the model disagrees with itself"}
	case reduced && found:
		text = Text{FR: text.FR + ", réduite", EN: text.EN + ", reduced"}
	case reduced:
		text = Text{FR: "FEVG réduite", EN: "Reduced LVEF"}
	case found:
		return append(lines, HeadlineLine{Topic: leftVentricleTopic, Text: text, Level: LevelNone}), nil
	default:
		return lines, nil
	}
	line := abnormal(leftVentricleTopic, text, text, 0)
	line.lvef, line.function = found && !contradicts, !found && !contradicts
	return append(lines, line), nil
}

// contradicts tells whether the sentence of an element says that the model disagrees with itself.
func (facts headlineFacts) contradicts(id string) bool {
	fact := facts[id]
	return fact.assessed() && fact.Source != nil &&
		(strings.Contains(fact.Sentence.FR, "Discordance") || strings.Contains(fact.Sentence.EN, "disagrees with itself"))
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
		return []HeadlineLine{{Topic: rightVentricleTopic, Level: LevelNone, // of its function only, estimated from the coronary runs
			Text: Text{FR: "Fonction systolique : pas d'anomalie détectée", EN: "Systolic function: no abnormality detected"}}}, nil
	}
	return nil, nil
}

func readMACE(facts headlineFacts) ([]HeadlineLine, *statement) { return readRiskGroup(facts), nil }

// readRiskGroup gives the group and its score: "Risque élevé (score combiné 0,71)". Both are
// written from the score that study-service computes from the three probabilities of the result:
// a group or a sentence that disagrees with it is not shown. It is a research score of what may
// happen within a year: whatever the group, it is not a finding of the exam.
func readRiskGroup(facts headlineFacts) []HeadlineLine {
	fact := facts[maceRiskElement]
	if !fact.assessed() || fact.Source == nil {
		return nil
	}
	var details struct {
		Score *float64 `json:"score"`
	}
	if json.Unmarshal(fact.Details, &details) != nil || details.Score == nil || *details.Score < 0 || *details.Score > 1 {
		return nil
	}
	score := *details.Score
	group, shown := riskGroup(score), strconv.FormatFloat(score, 'f', 2, 64)
	if rounded, _ := strconv.ParseFloat(shown, 64); riskGroup(rounded) != group {
		shown = strconv.FormatFloat(score, 'f', 3, 64) // 0.519 is never 0.52, which is of the next group
	}
	return []HeadlineLine{{Topic: maceTopic, Level: LevelNone, Text: Text{
		FR: group.FR + " (score combiné " + strings.Replace(shown, ".", ",", 1) + ")",
		EN: group.EN + " (combined score " + shown + ")"}}}
}

func riskGroup(score float64) Text {
	switch {
	case score < 0.22:
		return Text{FR: "Risque faible", EN: "Low risk"}
	case score < 0.52:
		return Text{FR: "Risque intermédiaire", EN: "Intermediate risk"}
	}
	return Text{FR: "Risque élevé", EN: "High risk"}
}

// Echocardiography.

var (
	echoTopic = Text{FR: "Échocardiographie", EN: "Echocardiography"}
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

// readMeasuredEcho: without a finding, the headline is the measured LVEF alone.
func readMeasuredEcho(facts headlineFacts) (lines []HeadlineLine, lvef *statement) {
	if number, found := facts.measuredNumber(); found {
		lines = append(lines, measuredLine(number))
		lvef = &statement{measuredText(number), LevelNone, true}
	}
	var grade string
	fact := facts["echo-sr.as-grade"]
	if reason := fact.Reason; reason != nil && fact.Source != nil && discordant(reason.Text) {
		// Not graded: the values contradict each other, and one of them is that of a stenosis.
		before := func(text, advice string) string { found, _, _ := strings.Cut(text, advice); return capitalized(found) }
		words := reason.Text.Filled()
		text := Text{FR: before(words.FR, ", à vérifier"), EN: before(words.EN, ", check the")}
		alone := Text{FR: "Valve aortique, " + uncapitalized(text.FR), EN: "Aortic valve, " + uncapitalized(text.EN)}
		lines = append(lines, abnormal(aorticValveTopic, text, alone, echoRank("", aorticValveTopic.EN)))
	} else if facts.value("echo-sr.as-grade", &grade) {
		text := withoutDetails(fact.Sentence.Filled())
		text = Text{FR: withoutFinalStop(text.FR), EN: withoutFinalStop(text.EN)}
		if discordant(*fact.Sentence) { // a valve area under 1.0 cm² with low velocities
			lines = append(lines, abnormal(aorticValveTopic, text, text, max(echoRank(grade, aorticValveTopic.EN), echoRank("", aorticValveTopic.EN))))
		} else if grade == "mild" || grade == "moderate" || grade == "severe" {
			lines = append(lines, abnormal(aorticValveTopic, text, text, echoRank(grade, aorticValveTopic.EN)))
		} else {
			lines = append(lines, HeadlineLine{Topic: aorticValveTopic, Text: text, Level: LevelNone})
		}
	}
	return lines, lvef
}

// discordant tells whether a text says that measurements contradict each other.
func discordant(text Text) bool {
	return strings.Contains(strings.ToLower(text.FR), "discordan") || strings.Contains(strings.ToLower(text.EN), "discordan")
}

// discordance is what stays of the end of a line of an echo report that says how it knows.
func discordance(full, finding Text) Text {
	how := Text{FR: strings.TrimPrefix(full.FR, finding.FR), EN: strings.TrimPrefix(full.EN, finding.EN)}
	switch {
	case !discordant(how):
		return Text{}
	case strings.Contains(how.EN, "not flagged by the AI") || strings.Contains(how.FR, "l'estimation IA"):
		return Text{FR: " (discordant avec l'estimation IA)", EN: " (discordant with the AI estimate)"}
	}
	return Text{FR: " (mesures discordantes)", EN: " (discordant measurements)"}
}

func (text Text) with(more Text) Text { return Text{FR: text.FR + more.FR, EN: text.EN + more.EN} }

// readEcho reads the LVEF of a model and the findings of its own report. An echo is never said
// to have none: the headline is then the LVEF alone, the measured one before the estimate.
func readEcho(model string) func(headlineFacts) ([]HeadlineLine, *statement) {
	return func(facts headlineFacts) ([]HeadlineLine, *statement) {
		measured, hasMeasured, lines := facts.measured(model + ".lvef")
		// estimated is an estimate that is called reduced. The measured value leads.
		estimated := func(number, word Text) HeadlineLine {
			if hasMeasured && !reducedLVEF(measured) {
				lvef := measuredText(measured)
				return reducedLine(Text{FR: lvef.FR + ", estimation IA : " + number.FR, EN: lvef.EN + ", AI estimate: " + number.EN}, word)
			}
			return reducedLine(Text{FR: "FEVG " + number.FR, EN: "LVEF " + number.EN}, word)
		}
		var conclusion []Text
		var notes struct {
			NotListed  json.RawMessage `json:"notListed"`
			Incomplete json.RawMessage `json:"incomplete"`
		}
		read := facts.value(model+".conclusion", &conclusion)
		if details := facts[model+".conclusion"].Details; read && len(details) > 0 && json.Unmarshal(details, &notes) != nil {
			read = false
		}
		findings, functionSaid, estimateSaid := []HeadlineLine{}, false, false
		for _, line := range conclusion {
			topicFR, textFR, okFR := strings.Cut(line.FR, " — ")
			topicEN, textEN, okEN := strings.Cut(line.EN, " — ")
			if !okFR || !okEN {
				continue // the note that points to rows of the report; the conclusion is then not empty
			}
			topic, finding := Text{FR: topicFR, EN: topicEN}, Text{FR: howKnown.ReplaceAllString(textFR, ""), EN: howKnown.ReplaceAllString(textEN, "")}
			limit := discordance(Text{FR: textFR, EN: textEN}, finding)
			wordFR, namedFR := strings.CutPrefix(finding.FR, "FEVG ")
			wordEN, namedEN := strings.CutSuffix(finding.EN, " LVEF")
			ofFunction := namedEN || strings.HasSuffix(finding.EN, "reduced LV systolic function")
			functionSaid = functionSaid || ofFunction
			if namedFR && namedEN {
				word := Text{FR: wordFR, EN: uncapitalized(wordEN)}
				if number, isEstimate, found := lineLVEF(textFR, textEN); found && isEstimate {
					estimateSaid = true
					said := estimated(number, word.with(limit))
					said.graded = true
					findings = append(findings, said)
					continue
				} else if found {
					said := reducedLine(measuredText(number), word.with(limit))
					said.measured, said.graded = number, true
					findings = append(findings, said)
					continue
				}
			}
			finding = finding.with(limit)
			said := abnormal(topic, finding, finding, echoRank(finding.EN, topic.EN))
			said.function, said.graded = ofFunction, ofFunction
			findings = append(findings, said)
		}
		number, hasNumber := facts.number(model + ".lvef")
		lvef := Text{FR: "FEVG " + number.FR, EN: "LVEF " + number.EN}
		if hasNumber && !estimateSaid {
			if reducedLVEF(number) {
				lines = append(lines, estimated(number, reducedWord))
			} else {
				lines = append(lines, HeadlineLine{Topic: leftVentricleTopic, Text: lvef, Level: LevelNone})
			}
		}
		// The class the model gives LV systolic function, when its report does not name it.
		var class string
		if !functionSaid && facts.value(model+".lv-systolic-function", &class) {
			if word, reduced := reducedFunction[class]; reduced {
				text := Text{FR: "Fonction systolique VG " + word.FR, EN: capitalized(word.EN) + " LV systolic function"}
				said := abnormal(leftVentricleTopic, text, text, echoRank(text.EN, leftVentricleTopic.EN))
				said.function, said.graded = true, true
				lines = append(lines, said)
			}
		}
		lines = append(lines, findings...)
		if !read || len(conclusion) > 0 || len(notes.NotListed) > 0 || len(notes.Incomplete) > 0 || hasMeasured && reducedLVEF(measured) ||
			slices.ContainsFunc(lines, func(line HeadlineLine) bool { return line.Level == LevelAbnormal }) {
			return lines, nil
		}
		// "Aucune anomalie signalée (IA seule) ; n'en exclut pas", in the words of the registry.
		said := facts[model+".conclusion"].Sentence.Filled()
		lines = append(lines, HeadlineLine{Topic: echoTopic, Text: Text{FR: withoutFinalStop(said.FR), EN: withoutFinalStop(said.EN)}, Level: LevelNone})
		switch {
		case hasMeasured:
			return lines, &statement{measuredText(measured), LevelNone, true}
		case hasNumber:
			return lines, &statement{lvef, LevelNone, true}
		}
		return lines, nil
	}
}

// lineLVEF is the LVEF that a conclusion line gives itself; not found when its two languages differ.
func lineLVEF(textFR, textEN string) (number Text, isEstimate, found bool) {
	fr, en := ownLVEF.FindStringSubmatch(textFR), ownLVEF.FindStringSubmatch(textEN)
	if fr == nil || en == nil || (fr[1] == "mesuré") != (en[1] == "measured") {
		return Text{}, false, false
	}
	number = Text{FR: fr[2] + " %", EN: en[2] + "%"}
	if !possibleLVEF(number) {
		return Text{}, false, false
	}
	if fr[1] == "mesuré" {
		return number, false, true
	}
	return Text{FR: "~" + number.FR, EN: "~" + number.EN}, true, true
}
