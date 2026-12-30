package entity

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// What the request and the label of an AI field must not hold: they are stored, shown to every
// reader of a shared template and sent to the chat model at each use. A text is first
// written in one way: lower case (how a word is typed is remembered), no accents, words and signs
// apart, no hyphens or full stops ("J.-P." is two initials). Then a few rules: a name after a
// title or an initial, a word with a digit after the name of a record, a number of five
// digits or more; and the forms of an address, a telephone number, a date. It is a safety net, and
// refuses too much rather than too little. The chat backend has the same rules (outbound.py), the same
// words and the same examples in its tests.

// aiIdentifierPatterns are read in the text without accents, in lower case.
var aiIdentifierPatterns = []*regexp.Regexp{
	regexp.MustCompile(`[^\s@]+@[^\s@]+\.[^\s@]+`),
	regexp.MustCompile(`(?:\+?1[ .-]?)?\(?\b\d{3}\)?[ .-]\d{3}[ .-]\d{4}\b`),
	regexp.MustCompile(`\(\d{3}\) ?\d{3}[ .-]?\d{4}\b`),
	regexp.MustCompile(`\b\d{3}[ -]\d{3}[ -]\d{3}\b`),
	regexp.MustCompile(`\b[a-z]\d[a-z][ -]?\d[a-z]\d\b`),
	regexp.MustCompile(`\b(?:prenoms?|surnames?|(?:nom|name)s?(?: (?:de famille|de jeune fille|du patient|de la patiente|of (?:the )?patient))?|patiente?(?:\(e\))?)\s*[:=]\s*\p{L}`),
	regexp.MustCompile(`\b\d{1,2}(?:er)? (?:janvier|fevrier|mars|avril|mai|juin|juillet|aout|septembre|octobre|novembre|decembre|january|february|march|april|may|june|july|august|september|october|november|december)\b`),
	regexp.MustCompile(`\b(?:january|february|march|april|may|june|july|august|september|october|november|december) \d{1,2}(?:st|nd|rd|th)?,? (?:19|20)\d{2}\b`),
	regexp.MustCompile(`\b(?:0?[1-9]|[12]\d|3[01])[-/. ]+(?:0?[1-9]|1[0-2])[-/. ]+(?:19|20)\d{2}\b`),
	regexp.MustCompile(`\b(?:0?[1-9]|1[0-2])[-/. ]+(?:0?[1-9]|[12]\d|3[01])[-/. ]+(?:19|20)\d{2}\b`),
	regexp.MustCompile(`\b(?:19|20)\d{2}[-/. ]+(?:0?[1-9]|1[0-2])[-/. ]+(?:0?[1-9]|[12]\d|3[01])\b`),
}

var (
	aiStrongTitles = foldedWords(`mme mmes mlle mlles monsieur messieurs madame mesdames mademoiselle docteur docteure docteurs docteures doctor prof
		professeur professeure professeurs professeures professor dre dres`)
	// Also a unit, a regurgitation, an interval: before a name only, or as a title is written.
	aiWeakTitles      = foldedWords("m mm mr mrs ms miss dr drs pr prs")
	aiWrittenAsTitles = set("Dr Drs Mr Ms Mrs Miss Pr Prs")
	aiBeforeAName     = foldedWords("pour for de of patient patiente")
	aiParticles       = foldedWords("de la le du des da di van von der den el al ben mac mc st saint sainte")
	aiBeforeANumber   = foldedWords("id identifiant identifier no num numero number du de of the on le la patient patiente date")
	aiRecords         = foldedWords("dossier mrn nam ramq nas nip icm sin accession record chart id identifiant identifier dob ddn naissance birth birthdate born nee")

	aiGlued      = regexp.MustCompile(`^(?:dossier|mrn|nam|ramq|nas|nip|icm|sin|accession|record|chart|identifiant|identifier|id|dob|ddn|naissance|birthdate|birth|born|nee|patiente?)\d`)
	aiLongNumber = regexp.MustCompile(`\d{5,}`)
	aiDigit      = regexp.MustCompile(`\d`)
	// A measured number with many decimals, "0.0312345678": its digits are not a record number.
	aiDecimal     = regexp.MustCompile(`((?:0|[1-9]\d{0,4})[.,]\d{2})\d{3,}`)
	aiPhoneNumber = regexp.MustCompile(`^\d{3}\.\d{7}$`)

	aiToken      = regexp.MustCompile(`([\p{L}\d]+)(\.?)|([^\p{L}\d\s.'-])`)
	aiPatientE   = regexp.MustCompile(`(?i)patient\(e\)`)
	aiNumberSign = regexp.MustCompile(`(?i)\bn[°º]`)
	aiPossessive = regexp.MustCompile(`(?i)([\p{L}\d])'s\b`)
	aiElision    = regexp.MustCompile(`(?i)\b([ld])'`)
)

// An initial and a name with nothing before them, "J. Tremblay", "J.-P. tremblay", after a space or an opening mark:
// "E/A. LVEF" and "34 ng/L. Lire" have none. The letter of a grade, a lead or a mode that ends a sentence is none
// either: "Mobitz I. Sinus rhythm", "mode M. Sténose aortique".
var (
	aiInitialName = regexp.MustCompile(`(?:([\p{L}\d]+)[ .,:]+|^|[\s(\[«"',;:])(\p{Lu})\.(?:[ -]*\p{L}\.)*[ -]*(\p{L}[\p{L}'-]+)`)
	aiLettered    = foldedWords(`grade grades classe class type mode stade stage killip nyha onde wave groupe group vitamine vitamin niveau level catégorie category
		mobitz troponin troponins troponine troponines apo lead leads derivation derivations bav avb bloc block ccs forrester rentrop stanford
		debakey hepatite hepatitis regurgitation insuffisance fuite mitrale aortique tricuspide avl avr avf ii iii v1 v2 v3 v4 v5 v6`)
	aiNoName = foldedWords("le la un il en du au et ou on si in is it of or no we")
	// Words in lower case that may follow a letter and its full stop.
	aiNoSmallName = foldedWords(`le la un il en du au et ou on si in is it of or no we
		les une des elle de sans avec puis non pas est sont the and with without then not are was for to coli aureus epidermidis`)
)

func aiInitialAndName(text string) bool {
	for _, found := range aiInitialName.FindAllStringSubmatch(text, -1) {
		before, initial, name := found[1], found[2], aiFoldedWord(found[3])
		small := unicode.IsLower([]rune(found[3])[0])
		switch {
		case aiLettered[aiFoldedWord(before)]:
		case small && !aiNoSmallName[name], !small && (initial == "M" || !aiNoName[name]):
			return true
		}
	}
	return false
}

// aiWord is a word or a sign of a text: in lower case without accents, as it is typed, and whether a full stop follows it.
type aiWord struct {
	word, written string
	dotted        bool
}

func (one aiWord) letters() bool {
	return one.word != "" && strings.IndexFunc(one.word, func(r rune) bool { return !unicode.IsLetter(r) }) < 0
}

func (one aiWord) initial() bool { return one.letters() && len([]rune(one.word)) == 1 }

func aiWords(text string) []aiWord {
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(aiPlain(text)))
	text = aiNumberSign.ReplaceAllString(aiPatientE.ReplaceAllString(text, "patiente"), "no ")
	// "l'état" is "le état", "d'OM1" is "de OM1"; "the patient's" is "the patient".
	text = aiElision.ReplaceAllString(aiPossessive.ReplaceAllString(text, "$1"), "${1}e ")
	words := []aiWord{}
	for _, found := range aiToken.FindAllStringSubmatch(text, -1) {
		words = append(words, aiWord{word: aiFoldedWord(found[1] + found[3]), written: found[1] + found[3], dotted: found[2] != ""})
	}
	return words
}

// aiNamed finds a title or one of aiBeforeAName, then initials, a word that is not of a report, or both. After
// "for" or "de" a word without an initial is bare: it counts in a text that a person typed only, for a result has words that no list knows.
func aiNamed(words []aiWord) (named bool, bare string) {
	for at, one := range words {
		strong := aiStrongTitles[one.word]
		title := strong || aiWeakTitles[one.word]
		if before := at - 1; title && before >= 0 && unicode.IsDigit([]rune(words[before].word)[len([]rune(words[before].word))-1]) {
			title = false // "230 ms", "12 mm"
		}
		if !title && (!aiBeforeAName[one.word] || one.dotted) {
			continue
		}
		rest, initials, dotted := words[at+1:], 0, true
		for initials < len(rest) && rest[initials].initial() && (rest[initials].dotted || (rest[initials].word != "a" && rest[initials].word != "y")) {
			dotted = dotted && rest[initials].dotted
			initials++
		}
		after := initials
		for (title || initials > 0) && after < len(rest) && aiParticles[rest[after].word] {
			after++
		}
		name := aiWord{}
		if after < len(rest) && rest[after].letters() && !rest[after].initial() {
			name = rest[after]
		}
		known := aiKnownWords[name.word] || aiMoreWords[name.word]
		switch {
		case title || initials > 0:
			if name.word != "" && (!known || aiSurnames[name.word]) {
				return true, bare
			}
		case name.word != "" && !known && bare == "":
			bare = name.written
		}
		if title && (strong || aiWrittenAsTitles[one.written]) && (initials > 0 || name.word != "") || initials > 1 && dotted {
			return true, bare
		}
	}
	return false, bare
}

// aiNameAfterFor returns the word after "pour", "for", "de", "of" or "patient" that is not a word of a report.
func aiNameAfterFor(text string) (string, bool) {
	_, bare := aiNamed(aiWords(text))
	return bare, bare != ""
}

// aiNumbered finds a number of five digits or more, or the name of a record or a date of birth, then a word with a
// digit, glued to it or not: "MRN: M402", "dossier no A-402".
func aiNumbered(words []aiWord) bool {
	for at, one := range words {
		if aiLongNumber.MatchString(one.word) || aiGlued.MatchString(one.word) {
			return true
		}
		patient := one.word == "patient" || one.word == "patiente"
		if !aiRecords[one.word] && !patient && !(one.word == "ne" && at+1 < len(words) && words[at+1].word == "le") {
			continue
		}
		for _, next := range words[at+1:] {
			if aiBeforeANumber[next.word] || (len([]rune(next.word)) == 1 && !strings.Contains(`,;()<>%~"«»0123456789`, next.word)) {
				continue
			}
			// "Patient 100 % paced": a number of the patient has four digits or more.
			if digits := len(aiDigit.FindAllString(next.word, -1)); digits >= 4 || digits > 0 && !patient {
				return true
			}
			break
		}
	}
	return false
}

// aiShortDecimals keeps two decimals of a measured number that stands alone.
func aiShortDecimals(text string) string {
	out, from := strings.Builder{}, 0
	for _, found := range aiDecimal.FindAllStringSubmatchIndex(text, -1) {
		before, after := []rune(text[:found[0]]), []rune(text[found[1]:])
		part := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_/-", r) }
		if aiPhoneNumber.MatchString(text[found[0]:found[1]]) ||
			len(before) > 0 && (part(before[len(before)-1]) || strings.ContainsRune(".+", before[len(before)-1])) ||
			len(after) > 0 && part(after[0]) || len(after) > 1 && (after[0] == '.' || after[0] == ',') && part(after[1]) {
			continue
		}
		out.WriteString(text[from:found[3]])
		from = found[1]
	}
	return out.String() + text[from:]
}

func aiHoldsIdentifier(text string) bool {
	text = aiShortDecimals(aiPlain(text))
	words := aiWords(text)
	if named, _ := aiNamed(words); named || aiNumbered(words) || aiInitialAndName(text) {
		return true
	}
	folded := aiFoldedWord(text)
	for _, pattern := range append(append([]*regexp.Regexp{}, identifierPatterns...), aiIdentifierPatterns...) {
		if pattern.MatchString(folded) {
			return true
		}
	}
	return false
}
