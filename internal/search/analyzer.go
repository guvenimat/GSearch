package search

import "unicode"

type Token struct {
	Term       string
	Start, End int
}

type Analyzer interface {
	Analyze(text string) []Token
}

type StandardAnalyzer struct{}

func (StandardAnalyzer) Analyze(text string) []Token {
	return tokenize(text, unicode.ToLower)
}

func tokenize(text string, lower func(rune) rune) []Token {
	var tokens []Token
	var token []rune
	start := 0
	for i, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || (len(token) > 0 && unicode.IsMark(r)) {
			if len(token) == 0 {
				start = i
			}
			token = append(token, lower(r))
			continue
		}
		if len(token) > 0 {
			tokens = append(tokens, Token{Term: string(token), Start: start, End: i})
			token = token[:0]
		}
	}
	if len(token) > 0 {
		tokens = append(tokens, Token{Term: string(token), Start: start, End: len(text)})
	}
	return tokens
}
