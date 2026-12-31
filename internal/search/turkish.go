package search

import (
	"slices"
	"strings"
	"unicode"
)

const (
	anyBefore = iota
	vowelBefore
	consonantBefore
)

type TurkishAnalyzer struct{}

type suffix struct {
	text   []rune
	before int
	vowels int
}

var (
	composeDottedI  = strings.NewReplacer("ı\u0307", "i", "i\u0307", "i")
	turkishSuffixes = buildSuffixes()
	keepLastLetter  = wordSet(`
		adres atlas domates elmas herkes hapis kampüs kaktüs meclis minibüs nefes ofis otobüs patates polis servis tenis virüs
		aday alay birey deney düzey güney kolay kuzey olay saray subay uzay yatay yüzey`)
)

func (TurkishAnalyzer) Analyze(text string) []Token {
	tokens := tokenize(text, unicode.TurkishCase.ToLower)
	kept := tokens[:0]
	end := -1
	for _, token := range tokens {
		separator := ""
		if end >= 0 {
			separator = text[end:token.Start]
		}
		end = token.End
		if separator == "'" || separator == "’" {
			continue
		}
		token.Term = stemTurkish(composeDottedI.Replace(token.Term))
		kept = append(kept, token)
	}
	return kept
}

func stemTurkish(word string) string {
	letters := []rune(word)
	for {
		cut := findSuffix(letters)
		if cut == 0 {
			break
		}
		letters = letters[:len(letters)-cut]
	}
	if last := len(letters) - 1; countVowels(letters) > 1 {
		switch letters[last] {
		case 'b':
			letters[last] = 'p'
		case 'c':
			letters[last] = 'ç'
		case 'd':
			letters[last] = 't'
		case 'ğ':
			letters[last] = 'k'
		}
	}
	return string(letters)
}

func findSuffix(word []rune) int {
	for _, s := range turkishSuffixes {
		at := len(word) - len(s.text)
		if at < 2 || !slices.Equal(word[at:], s.text) || countVowels(word[:at]) < s.vowels {
			continue
		}
		if s.before != anyBefore && isVowel(word[at-1]) != (s.before == vowelBefore) {
			continue
		}
		first := s.text[0]
		if s.before == vowelBefore && (first == 's' || first == 'y') && keepLastLetter[string(word[:at+1])] {
			continue
		}
		if (first == 'd' || first == 't') && isVoiceless(word[at-1]) != (first == 't') {
			continue
		}
		if len(s.text) == 1 && (first == 'a' || first == 'e') && strings.ContainsRune("bd", word[at-1]) {
			continue
		}
		return len(s.text)
	}
	return 0
}

func buildSuffixes() []suffix {
	var all []suffix
	for _, group := range []struct {
		patterns string
		before   int
		vowels   int
	}{
		{"lAr", anyBefore, 1},
		{"DA DAn DAki", anyBefore, 2},
		{"sI sIn yI yA ylA mIz nIz", vowelBefore, 2},
		{"I A In Im lA ImIz InIz", consonantBefore, 2},
	} {
		for _, pattern := range strings.Fields(group.patterns) {
			for _, text := range expandSuffix(pattern) {
				all = append(all, suffix{text: []rune(text), before: group.before, vowels: group.vowels})
			}
		}
	}
	slices.SortStableFunc(all, func(a, b suffix) int { return len(b.text) - len(a.text) })
	return all
}

func expandSuffix(pattern string) []string {
	forms := []string{""}
	for _, letter := range pattern {
		options := string(letter)
		switch letter {
		case 'A':
			options = "ae"
		case 'I':
			options = "ıiuü"
		case 'D':
			options = "dt"
		}
		var longer []string
		for _, form := range forms {
			for _, option := range options {
				longer = append(longer, form+string(option))
			}
		}
		forms = longer
	}
	return forms
}

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(words) {
		set[word] = true
	}
	return set
}

func countVowels(word []rune) int {
	count := 0
	for _, r := range word {
		if isVowel(r) {
			count++
		}
	}
	return count
}

func isVowel(r rune) bool {
	return strings.ContainsRune("aeıioöuü", r)
}

func isVoiceless(r rune) bool {
	return strings.ContainsRune("fstkçşhp", r)
}
