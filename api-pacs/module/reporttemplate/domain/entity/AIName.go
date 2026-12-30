package entity

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// The request of an AI field is stored, shown to every reader of a shared template and
// sent to the language model. No list knows every name of a person, so the rule is the
// other way round: a word with a capital letter that does not start a sentence is taken
// for a name unless it is one of the words below; so is a word of four letters or more
// written in capitals, anywhere. The author writes it in lower case when it is not a name.
//
// It misses a name in lower case, a name alone at the start of a sentence, a name of one
// or two letters, one in capitals of three, and a person who bears one of these words.
var aiKnownWords = foldedWords(`
	conclusion conclusions recommendation recommendations resume sommaire synthese impression avis opinion summary findings resultat resultats result results
	constatation constatations observation observations description descriptions indication indications recommandation recommandations recommendation recommendations
	intervention interventions percutanee percutaneous abord access voie complication complications contraste contrast realisee
	technique procedure examen examens exam study etude rapport report section sections titre title phrase phrases sentence sentences
	mot mots word words ligne lignes line lines texte text champ field modele model template
	nombre nombres number numbers valeur valeurs value values categorie categories category bande band score scores severite severity gravite
	degre grade etendue extent type types unite unit moyenne mean minimum maximum pourcentage percent percentage probabilite probability risque risk
	normal normale normaux normales abnormal anormal anormale leger legere legers legeres mild modere moderee moderes moderees moderate severe severes
	un une deux trois quatre cinq one two three four five le la les des du de et ou en au aux dans pour par sur avec sans si puis ensuite enfin aussi
	the a an of and or in on for from with without if then also only seulement premier premiere first dernier last second
	dire donner ecrire resumer nommer indiquer preciser inclure mentionner enumerer lister citer commencer terminer utiliser presenter combien
	say give write summarise summarize name state list include mention cite start end use present how which quel quelle quels quelles
	francais francaise anglais anglaise french english
	coeur heart cardiaque cardiac coronaire coronaires coronary coronaries coronarien coronarienne coronariens coronariennes arteriel arterielle
	artere arteres artery arteries vaisseau vaisseaux vessel vessels tronc commun left right gauche droit droite main anterior anterieur anterieure
	posterior posterieur posterieure descending descendante interventriculaire circumflex circonflexe marginal marginale diagonal diagonale septal septale
	ramus proximal proximale mid moyen distal distale ostial ostiale segment segments bifurcation dominance codominance codominant codominante
	stenose stenoses stenosis stenoses lesion lesions occlusion occlusions calcification calcifications thrombus stent stents stenting angioplastie angioplasty pontage
	pontages bypass graft greffon revascularisation revascularization angiographie angiography angiogram coronarographie catheterisme ventriculographie
	ventricule ventricules ventriculaire ventricular ventricle ventricles oreillette oreillettes atrium atrial auriculaire atria valve valves valvulaire valvular
	valvulopathie valvulopathies aortique aortic aorte aorta mitral mitrale tricuspid tricuspide tricuspidienne pulmonary pulmonaire pericarde pericardium pericardial
	pericardique epanchement effusion insuffisance regurgitation fuite failure fonction function systolique systolic diastolique diastolic ejection fraction
	gradient gradients vitesse velocity pression pressure masse mass volume volumes diametre diameter paroi wall motion cinetique strain remplissage filling
	echocardiographie echocardiogram echocardiography echographie echo doppler electrocardiogramme electrocardiogram electrocardiography ecg rythme rhythm sinusal sinus
	fibrillation flutter tachycardie tachycardia bradycardie bradycardia bloc block branche branch axe axis intervalle interval onde onde wave repolarisation repolarization
	infarctus infarction ischemie ischemia hypertrophie hypertrophy dilatation dilation cardiomyopathie cardiomyopathy amylose amyloidosis dissection physiologie physiology
	phase diagnostique diagnostic mesure mesures measurement measurements mesuree measured prediction predictions predit predite predicted patient patiente patients
	bazett fridericia framingham hodges mobitz wenckebach brugada wellens osborn killip forrester simpson teichholz bernoulli carpentier wilkins medina rentrop ellis
	gensini duke fontan ross rastelli mustard senning glenn fallot ebstein marfan takotsubo barlow kerley chiari eustache lown sokolow lyon cornell
	qtc qtcb qtcf hfref hfpef hfmref lvef fevg fevd rvef rvsp paps psap pasp papm tapse vmax vmoy gmoy gmax stemi nstemi nste nstemi scad taps aico acco rwma lvot lvedp
	lvidd lvids lvgls iva ivus cabg pci icp tavi tavr teer savr saos pfo civ cia dtdvg dtsvg ddvg dsvg syntax jcto vasc chads mace majeur majeurs major timi canada
	ccta bnp ntprobnp lbbb rbbb bbgc bbdc bbg bbd hbag hbpg lafb lpfb wpw vtach
	deepcoro jepa clip panecho echoalign echoprime cathef deeprv deepecg dino dinov cardiosyntax medgemma ventric generic
	acc aha esc ase eacvi sts
	lcx lmca lima rima svg nyha lavi lvmi lvedv lvesv lvedd lvesd rvot rvfac rvgls vtdvg vtsvg avai mpap afib nsvt vfib svt avrt avnrt lqts arvc hocm minoca inoca
	dapt doac noac has bled rads euroscore mitraclip lvad ecmo iabp crtd aicd dicom pacs ffrct ffr ifr estimated estimate estime estimee estimer occluded occlus occluse
	decrire describe rapporter report signaler mettre brief bref breve short court courte concise concis focus highlight note provide specify only
	disease diseased maladie maladies atteinte atteintes atteint atteints involvement involved significative significatives significatif significant non pas no not
	physiologie predicted dominant dominante flow flux perfusion culprit coupable collaterale collaterales collateral collaterals territoire territory
`)

func foldedWords(list string) map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields(list) {
		words[aiFoldedWord(word)] = true
	}
	return words
}

// aiFoldedWord is a word in lower case without its accents: "SEVERITE" is "sévérité".
func aiFoldedWord(word string) string {
	return aiLigatures.Replace(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(word)))
}

// Titles of two letters; "VG", "CD" or "Cx" may end a sentence.
var aiTitles = map[string]bool{"Dr": true, "Mr": true, "Ms": true, "Me": true}

var aiLigatures = strings.NewReplacer("œ", "oe", "æ", "ae")

// aiPossibleName returns the first word of the text that could be the name of a person.
func aiPossibleName(text string) (string, bool) {
	text = aiPlain(text)
	letters, elided, ended := []rune{}, false, -1
	start := true        // the next word starts a sentence
	abbreviated := false // the last word is an initial or a title: "J", "Dr"
	refused := func() bool {
		word := string(letters)
		if len(letters) < 3 || !unicode.IsUpper(letters[0]) || aiKnownWords[aiFoldedWord(word)] {
			return false
		}
		if word == strings.ToUpper(word) {
			return len(letters) >= 4
		}
		return !start
	}
	for offset := 0; offset <= len(text); {
		r, size := utf8.DecodeRuneInString(text[offset:])
		if size > 0 && unicode.IsLetter(r) {
			letters = append(letters, r)
			offset += size
			continue
		}
		if len(letters) > 0 {
			if refused() {
				return string(letters), true
			}
			// "L'étendue" starts a sentence with its second word.
			elided = r == '\'' && len(letters) <= 2 && !strings.EqualFold(string(letters), "o")
			start = start && elided
			abbreviated = unicode.IsUpper(letters[0]) && (len(letters) == 1 || aiTitles[string(letters)])
			letters = letters[:0]
			ended = offset
		}
		switch {
		case size == 0:
			return "", false
		case r == '.' && abbreviated && offset == ended:
			// The full stop of an initial or of a title does not end a sentence.
		case r == '.' || r == '!' || r == '?':
			start = true
		case unicode.IsDigit(r):
			start = false
		}
		offset += size
	}
	return "", false
}

// aiPlain is a text in one writing for the checks: full-width letters and digits, spaces
// that do not break, accents and dashes as the keyboard types them.
func aiPlain(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Pd, r) || r == '\u2212':
			return '-'
		case unicode.IsSpace(r):
			return ' '
		case r == '\u2019' || r == '\u02bc':
			return '\''
		}
		return r
	}, norm.NFKC.String(text))
}

// AIPromptRefused reports whether a request holds an identifier, a word that could be a
// name or a character that is not seen.
func AIPromptRefused(prompt string) bool {
	_, named := aiPossibleName(prompt)
	return named || AIUnprinted(prompt) || aiHoldsIdentifier(prompt)
}
