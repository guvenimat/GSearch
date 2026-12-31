package search

import "unicode"

type Analyzer interface {
	Analyze(text string) []string
}

type StandardAnalyzer struct{}

func (StandardAnalyzer) Analyze(text string) []string {
	var tokens []string
	var token []rune
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || (len(token) > 0 && unicode.IsMark(r)) {
			token = append(token, unicode.ToLower(r))
			continue
		}
		if len(token) > 0 {
			tokens = append(tokens, string(token))
			token = token[:0]
		}
	}
	if len(token) > 0 {
		tokens = append(tokens, string(token))
	}
	return tokens
}
