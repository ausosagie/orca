package api

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// imageTokens is a generous allowance for one image. Vision models turn an image
// into a number of tokens that has little to do with its size in bytes.
const imageTokens = 4000

// estimatedTokens returns a deliberately high guess at a request's size. If it
// were too low, Ollama could cut a prompt short without saying so. The body must
// be valid JSON.
func estimatedTokens(body []byte) int {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber() // keeps every digit
	var request any
	if err := decoder.Decode(&request); err != nil {
		return len(body) // the worst case: one token for each byte
	}
	return valueTokens(request, true)
}

// valueTokens estimates a decoded JSON value, including the words and symbols
// that hold it together when it becomes part of a prompt. Images only count as
// such where mayHaveImages is true. Elsewhere they are ordinary text.
func valueTokens(value any, mayHaveImages bool) int {
	switch value := value.(type) {
	case string:
		return textTokens(value)
	case json.Number:
		return textTokens(value.String())
	case []any:
		tokens := 1
		for _, item := range value {
			tokens += 1 + valueTokens(item, mayHaveImages)
		}
		return tokens
	case map[string]any:
		isImage := mayHaveImages && (value["type"] == "image" || value["type"] == "image_url")
		tokens := 1
		for name, item := range value {
			switch {
			case isImage && (name == "source" || name == "image_url"), mayHaveImages && (name == "inlineData" || name == "inline_data"): // the last two are Gemini's
				tokens += imageTokens
			case name == "input" || name == "tools": // a tool's own data
				tokens += 2 + textTokens(name) + valueTokens(item, false)
			default:
				tokens += 2 + textTokens(name) + valueTokens(item, mayHaveImages)
			}
		}
		return tokens
	default: // true, false or null
		return 1
	}
}

// textTokens estimates how many tokens a text becomes. Tokenizers have a token
// for most common words, but split up numbers, symbols and rare scripts. The
// costs below were checked against llama3.1.
func textTokens(text string) int {
	tokens := 0
	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		switch {
		case isASCIILetter(r):
			size = wordLength(text)
			// Long words and capitals inside a word suggest an abbreviation or
			// random letters, which few tokens match.
			if size > 16 || strings.IndexFunc(text[1:size], unicode.IsUpper) >= 0 {
				tokens += (size + 1) / 2
			} else {
				tokens += (size + 3) / 4
			}
		case isDigit(r):
			size = prefixLength(text, isDigit)
			tokens += (size + 2) / 3
		case unicode.IsSpace(r):
			size = prefixLength(text, unicode.IsSpace)
			next, _ := utf8.DecodeRuneInString(text[size:])
			if size > 1 || r != ' ' || isDigit(next) {
				tokens += 1 + size/16
			} // else the space is part of the next word's token
		case unicode.In(r, commonScripts...):
			tokens++
		default:
			tokens += size
		}
		text = text[size:]
	}
	return tokens
}

// commonScripts are the scripts that need at most about one token for each
// character.
var commonScripts = []*unicode.RangeTable{
	unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Arabic, unicode.Hebrew,
	unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul,
}

// wordLength returns the length of the word that text starts with. A capital
// after a small letter starts a new word, as in "maxTokens".
func wordLength(text string) int {
	for i := 1; i < len(text); i++ {
		c, previous := rune(text[i]), rune(text[i-1])
		if !isASCIILetter(c) || (unicode.IsUpper(c) && unicode.IsLower(previous)) {
			return i
		}
	}
	return len(text)
}

// prefixLength returns the length in bytes of the longest start of text in which
// every character matches.
func prefixLength(text string, matches func(rune) bool) int {
	if i := strings.IndexFunc(text, func(r rune) bool { return !matches(r) }); i >= 0 {
		return i
	}
	return len(text)
}

func isASCIILetter(r rune) bool {
	return ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z')
}

func isDigit(r rune) bool {
	return '0' <= r && r <= '9'
}
