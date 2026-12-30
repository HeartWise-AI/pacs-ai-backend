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

// Words of a request in lower case, for aiNameAfterFor alone: one with a capital inside a sentence is still taken for a name.
// The chat backend has the same words (template_fields/words.py).
var aiMoreWords = foldedWords(`
	abnormalities abnormality about absence absent absente absentes absents absolu acces actuel actuelle add adult adulte afficher after ai aigu
	aigue ainsi ajoute ajouter algorithm algorithme all am analyse analysis angina angine anomalie anomalies any apex apical apicale apres are
	arrhythmia arythmie aspect assessed assessment aucun aucune aureus automatique autre autres avant avoid background basal basale base be
	beaucoup been before below besoin between bilan both but cadence calcifie calcified calcifiee calcium calibre can car cardiologie
	cardiologist cardiologists cardiologue cardiologues cardiology care cas case cause ce ces cet cette ceux chacun chacune chaque chirurgie
	chirurgien chronic chronique clair claire class classe clear clearly clinical clinician clinicians clinicien cliniciens clinique coli comme
	comment comparaison compare comparer comparison complet complete comprehensive concerned confiance confidence consultation context contexte
	control controle copie copy correspondant courbe cto data date dates debit decision default defaut degree degrees deja depistage depistages
	deroulement detail details detection did discharge discussion do doctor document does donc donnees dont down draft duration duree each
	eccentric ecris effort element elements elevation elle elles emergency encore ensemble entire entre epidermidis equipe essential essentiel
	est etait etat ete etre eux every eviter diffuse dilated dilatee evolution provisional provisoire septum sinusale waves ex excellent excentrique existing expert explanation explication facon famille family fields
	fin final finale flags follow following fond format forme found free frequence frequency future garde general generale generalist
	generaliste global globale grande grands great gros group groupe groupes growth had haut haute have he health high hopital hospital
	hyperemia hyperemie hypokinesia hypokinesie i il ils image imagerie images imaging importance important importante incidence incidences
	infirmier infirmiere information informations injection injections insertion intensite intensity interest interet internal interne
	interpretation interventional interventionnel interventionniste inversee inversion inverted is isolated it its jamais je jour jours keep key
	l langage language langue laquelle large lead leads lecteur lecture length lequel lesquelles lesquels leur leurs level levels like lire
	liste long longue longueur lorsque low lower lui mais majeure make maniere manquant manquants many may me medecin medecins medical medicale
	medicaments medication meme method methode mets mise missing mode moins monitoring more most multiple muscle must myocarde myocardial
	myocardium nature ne ni niveau niveaux nos notre nous nouveau nouvelle nurse nurses objectif old omettre omit ones ont operateur operator
	order ordre organe other others our out over overall paragraph paragraphe paragraphes parle parler part partie parties parts passage
	pathologie pathology periode petit petite peu physician physicians plain plaque plaques plus point points position possible possibles
	presence presentation presente previous prise probable problem probleme procedures professional professionnel prognosis prolapse prolapsus
	prolonge prolonged prolongee pronostic prose qualite quality quand que quelques question questions qui rapide ras rate ray rays read reader
	readers reading recent recente redige rediger reduced reduction reference references referent referring relevant remarque reperfusion
	reserve resident residents resistance rest reste retour retrecissement rupture sa sain salle same se secondaire sed selon sensibilite serie
	series ses several sexe she shortest should sign signal signe signes signs simple simples single situation size small so soin soins son sont
	sous speak specialist specialiste specialty spectre statement statements status statut style subject such suite suivant suivi sujet
	summaries support suppression surface surgeon surgeons surgery surveillance surveiller survie symptom symptome symptomes symptoms synthesis
	system systeme table tableau taille team technician technologist tell temps terme termes terms test tests than that their them themes these
	they third this those time tissu ton tone too tool total totale totales toujours tous tout toute toutes trace traces traitant traitement
	traitements treating treatment tres triage trop trouble troubles tubes under unknown up urgence urgences usage usual utile utilise vague
	valvulopathy very view views vigilance vos votre vous vue vues ward was we were what who whole width will within would y you young your zone
	zones
`)

// Known words that are also the name of a person: after a title they are one.
var aiSurnames = foldedWords(`
	bazett fridericia framingham hodges mobitz wenckebach brugada wellens osborn killip forrester simpson teichholz bernoulli carpentier wilkins
	medina rentrop ellis gensini duke fontan ross rastelli mustard senning glenn fallot ebstein marfan takotsubo barlow kerley chiari eustache
	lown sokolow lyon cornell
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
	_, afterFor := aiNameAfterFor(prompt)
	return named || afterFor || AIUnprinted(prompt) || aiHoldsIdentifier(prompt, true)
}
