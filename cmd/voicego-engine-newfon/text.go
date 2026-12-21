//go:build linux && newfon && cgo

package main

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var wordPattern = regexp.MustCompile(`[\p{L}\p{M}][\p{L}\p{M}+]*`)

func (e *newfon) prepare(ctx context.Context, text string, spell bool) (string, error) {
	trimmed := strings.TrimSpace(text)
	if spell || utf8.RuneCountInString(trimmed) == 1 {
		var spoken []string
		for _, r := range trimmed {
			if unicode.IsSpace(r) {
				spoken = append(spoken, "пробел")
			} else if name, ok := e.cfg.SingleCharacters[string(unicode.ToLower(r))]; ok {
				spoken = append(spoken, name)
			} else {
				spoken = append(spoken, e.replaceCharacters(string(r)))
			}
		}
		if trimmed == "" && text != "" && spell {
			return "пробел", ctx.Err()
		}
		return strings.Join(spoken, " "), ctx.Err()
	}
	var result strings.Builder
	start := 0
	for _, loc := range wordPattern.FindAllStringIndex(text, -1) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		result.WriteString(e.replaceCharacters(text[start:loc[0]]))
		word := text[loc[0]:loc[1]]
		if isLatinLetter(word) {
			result.WriteString(e.cfg.SingleCharacters[strings.ToLower(word)])
		} else {
			spoken, err := e.pronounce(ctx, word)
			if err != nil {
				return "", err
			}
			result.WriteString(spoken)
		}
		start = loc[1]
	}
	result.WriteString(e.replaceCharacters(text[start:]))
	return result.String(), ctx.Err()
}

func (e *newfon) pronounce(ctx context.Context, word string) (string, error) {
	word = e.replaceCharacters(word)
	if strings.ContainsAny(word, "+\u0301") {
		return strings.ReplaceAll(word, "\u0301", "+"), nil
	}
	if isRussianWord(word) {
		key := strings.ToLower(word)
		if pronunciation, ok := e.cfg.Dictionary[key]; ok {
			return strings.ReplaceAll(pronunciation, "\u0301", "+"), nil
		}
		if e.rulex != nil {
			return e.rulex.search(ctx, key)
		}
	}
	return word, nil
}

func (e *newfon) replaceCharacters(text string) string {
	var result strings.Builder
	for _, r := range text {
		if replace, ok := e.cfg.Characters[string(unicode.ToLower(r))]; ok {
			result.WriteString(replace)
		} else {
			result.WriteRune(r)
		}
	}
	return result.String()
}

func isLatinLetter(word string) bool {
	return len(word) == 1 && ((word[0] >= 'a' && word[0] <= 'z') || (word[0] >= 'A' && word[0] <= 'Z'))
}

func isRussianWord(word string) bool {
	for _, r := range word {
		r = unicode.ToLower(r)
		if (r < 'а' || r > 'я') && r != 'ё' {
			return false
		}
	}
	return word != ""
}
