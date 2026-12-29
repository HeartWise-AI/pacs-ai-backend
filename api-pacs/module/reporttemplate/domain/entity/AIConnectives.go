package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// The only words an AI field may hold beside its facts, by language. They are the lists
// of the chat backend (cardio-agent backend/src/template_fields/connectives_fr.py and
// connectives_en.py), kept here word for word: api-pacs checks every field again with
// its own copy and writes the text itself. AIContractDigest is pinned to the same value
// in the tests of both repositories: a word added on one side only fails both.
//
//   - an opener frames the field: it may stand before the first fact of the first
//     sentence, and nowhere else;
//   - a link stands between two facts of a sentence;
//   - a fact whose line holds a negation is the only fact of its sentence.
var (
	aiOpeners = map[string][]string{
		"fr": {"conclusion", "en conclusion", "en résumé", "au total", "synthèse", "résumé", "à l'examen", "à cet examen", "sur cet examen", "on note", "on retrouve"},
		"en": {"conclusion", "in conclusion", "in summary", "summary", "overall", "on this exam", "at this exam", "findings"},
	}
	aiLinks = map[string][]string{
		"fr": {"et", "ainsi que", "de plus", "par ailleurs", "en outre", "enfin"},
		"en": {"and", "as well as", "in addition", "additionally", "also", "finally"},
	}
	aiNegations = map[string][]string{
		"fr": {"pas", "aucun", "aucune", "sans", "absence", "absent", "absente", "non", "ni", "jamais", "négatif", "négative", "improbable", "peu", "exclu", "exclue"},
		"en": {"no", "not", "none", "without", "absent", "absence", "negative", "unlikely", "neither", "nor", "never", "excluded"},
	}
)

func aiListed(list []string, words string) bool {
	for _, known := range list {
		if known == words {
			return true
		}
	}
	return false
}

// AIContractDigest is the SHA-256 of the three lists of both languages, as compact JSON
// with sorted keys and sorted lists: compose.contract_digest() of the chat backend.
func AIContractDigest() string {
	lists := map[string]map[string][]string{}
	for _, language := range []string{"en", "fr"} {
		lists[language] = map[string][]string{}
		for name, list := range map[string][]string{"links": aiLinks[language], "negations": aiNegations[language], "openers": aiOpeners[language]} {
			sorted := append([]string{}, list...)
			sort.Strings(sorted)
			lists[language][name] = sorted
		}
	}
	encoded, _ := json.Marshal(lists)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
