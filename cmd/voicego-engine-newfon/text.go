package main

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

const (
	// extraLetters are the pre-reform Cyrillic letters Newfon supports in
	// addition to the basic а-яё alphabet, in both cases.
	extraLetters = "іѣѳѵўґІѢѲѴЎҐ"

	combiningAcute = '́'

	brailleFirstLabel   = "первая"
	brailleSecondLabel  = "вторая"
	brailleThirdLabel   = "третья"
	brailleFourthLabel  = "четвёртая"
	brailleFifthLabel   = "пятая"
	brailleSixthLabel   = "шестая"
	brailleSeventhLabel = "седьмая"
	brailleEighthLabel  = "восьмая"
)

var brailleDotLabels = [...]string{
	brailleFirstLabel,
	brailleSecondLabel,
	brailleThirdLabel,
	brailleFourthLabel,
	brailleFifthLabel,
	brailleSixthLabel,
	brailleSeventhLabel,
	brailleEighthLabel,
}

var extraLetterSet = func() map[rune]bool {
	table := make(map[rune]bool, len(extraLetters))
	for _, r := range extraLetters {
		table[r] = true
	}
	return table
}()

// unreadableBase is UNREADABLE_CHARACTERS from upstream Newfon: the KOI8-R
// bytes 0x80..0xBF minus ё and Ё. Words may override some entries through the
// [characters] and [single_characters] tables.
var unreadableBase = func() map[rune]bool {
	table := make(map[rune]bool)
	decoder := charmap.KOI8R.NewDecoder()
	for b := 0x80; b < 0xC0; b++ {
		decoded, err := decoder.String(string([]byte{byte(b)}))
		if err != nil {
			continue
		}
		runes := []rune(decoded)
		if len(runes) != 1 {
			continue
		}
		r := runes[0]
		if r == 'ё' || r == 'Ё' {
			continue
		}
		table[r] = true
	}
	return table
}()

// processText mirrors upstream Newfon's _processText for Russian. The caller
// strips the input first, as _speakTask does.
func processText(text string, cfg config) string {
	if utf8.RuneCountInString(text) == 1 {
		lower := strings.ToLower(text)
		if name, ok := cfg.SingleCharacters[lower]; ok {
			return name
		}
		return text
	}
	text = splitCamelCase(text)
	text = replaceSingleLatin(text, cfg)
	text = spellUppercaseAbbreviations(text, cfg)
	text = spellAbbreviations(text, cfg)
	text = splitLetterAfterNumber(text)
	return text
}

func isLowerBasic(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || r == 'ё'
}

func isUpperBasic(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'А' && r <= 'Я') || r == 'Ё'
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isCyrillicBasic(r rune) bool {
	lower := unicode.ToLower(r)
	return (lower >= 'а' && lower <= 'я') || lower == 'ё'
}

// isBoundaryLetter matches [а-яёА-ЯЁa-zA-Z EXTRA_LETTERS] used in abbreviation
// and single-Latin lookaround boundaries.
func isBoundaryLetter(r rune) bool {
	return isCyrillicBasic(r) || isASCIILetter(r) || extraLetterSet[r]
}

// splitCamelCase mirrors
// (?<=[a-zа-яё])(?=[A-ZА-ЯЁ]) | (?<=[A-ZА-ЯЁ])(?=[A-ZА-ЯЁ][a-zа-яё]).
func splitCamelCase(text string) string {
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text) + 4)
	for i, r := range runes {
		if i > 0 {
			prev := runes[i-1]
			if (isLowerBasic(prev) && isUpperBasic(r)) ||
				(isUpperBasic(prev) && isUpperBasic(r) && i+1 < len(runes) && isLowerBasic(runes[i+1])) {
				out.WriteByte(' ')
			}
		}
		out.WriteRune(r)
	}
	return out.String()
}

// replaceSingleLatin mirrors (?<![а-яёa-z])[a-z](?![а-яёa-z]) with
// re.IGNORECASE and the SingleCharacters mapping.
func replaceSingleLatin(text string, cfg config) string {
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(runes); {
		r := runes[i]
		if isASCIILetter(r) {
			// The upstream regex class is [а-яёa-z] re.I, which does not
			// include EXTRA_LETTERS.
			prevOK := i == 0 || !isSingleLatinNeighbour(runes[i-1])
			nextOK := i+1 == len(runes) || !isSingleLatinNeighbour(runes[i+1])
			if prevOK && nextOK {
				lower := strings.ToLower(string(r))
				if replacement, ok := cfg.SingleCharacters[lower]; ok {
					out.WriteString(replacement)
				} else {
					out.WriteString(lower)
				}
				i++
				continue
			}
		}
		out.WriteRune(r)
		i++
	}
	return out.String()
}

func isSingleLatinNeighbour(r rune) bool {
	return isCyrillicBasic(r) || isASCIILetter(r)
}

func isUppercaseLetterForAbbreviation(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'А' && r <= 'Я') || r == 'Ё'
}

var upperAbbreviationConsonants = func() map[rune]bool {
	table := make(map[rune]bool)
	for _, r := range "BCDFGHJKLMNPQRSTVWXZБВГДЖЗКЛМНПРСТФХЦЧШЩ" {
		table[r] = true
	}
	return table
}()

// spellUppercaseAbbreviations mirrors
// (?<![а-яёА-ЯЁa-zA-Z EXTRA])(?=[consonants]{3})[A-ZА-ЯЁ]{3,4}(?![...]).
func spellUppercaseAbbreviations(text string, cfg config) string {
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(runes); {
		if isUppercaseLetterForAbbreviation(runes[i]) && (i == 0 || !isBoundaryLetter(runes[i-1])) {
			j := i
			for j < len(runes) && isUppercaseLetterForAbbreviation(runes[j]) {
				j++
			}
			runLength := j - i
			length := 0
			if runLength == 3 || runLength == 4 {
				length = runLength
			}
			if length > 0 {
				afterOK := i+length == len(runes) || !isBoundaryLetter(runes[i+length])
				startsWithThreeConsonants := length >= 3 &&
					upperAbbreviationConsonants[runes[i]] &&
					upperAbbreviationConsonants[runes[i+1]] &&
					upperAbbreviationConsonants[runes[i+2]]
				if afterOK && startsWithThreeConsonants {
					word := strings.ToLower(string(runes[i : i+length]))
					out.WriteString(spellAbbreviation(word, cfg))
					i += length
					continue
				}
			}
		}
		out.WriteRune(runes[i])
		i++
	}
	return out.String()
}

var lowercaseAbbreviationConsonants = func() map[rune]bool {
	table := make(map[rune]bool)
	for _, r := range "bcdfghjklmnpqrstvwxzбвгджзклмнпрстфхцчшщ" {
		table[r] = true
	}
	return table
}()

func isAbbreviationConsonant(r rune) bool {
	return lowercaseAbbreviationConsonants[unicode.ToLower(r)]
}

// spellAbbreviations mirrors
// (?<![а-яёА-ЯЁa-zA-Z EXTRA])(?i:[consonants]{2,})(?![...]).
func spellAbbreviations(text string, cfg config) string {
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(runes); {
		if isAbbreviationConsonant(runes[i]) && (i == 0 || !isBoundaryLetter(runes[i-1])) {
			j := i
			for j < len(runes) && isAbbreviationConsonant(runes[j]) {
				j++
			}
			if j-i >= 2 && (j == len(runes) || !isBoundaryLetter(runes[j])) {
				word := strings.ToLower(string(runes[i:j]))
				out.WriteString(spellAbbreviation(word, cfg))
				i = j
				continue
			}
		}
		out.WriteRune(runes[i])
		i++
	}
	return out.String()
}

func spellAbbreviation(word string, cfg config) string {
	runes := []rune(word)
	parts := make([]string, 0, len(runes))
	for _, r := range runes {
		lower := strings.ToLower(string(r))
		if name, ok := cfg.SingleCharacters[lower]; ok {
			parts = append(parts, name)
		} else {
			parts = append(parts, lower)
		}
	}
	return strings.Join(parts, " ")
}

// splitLetterAfterNumber mirrors \d[а-яёa-z] with re.IGNORECASE, replacing the
// pair with digit, space, letter (non-overlapping, left to right).
func splitLetterAfterNumber(text string) string {
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text) + 4)
	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.IsDigit(r) && i+1 < len(runes) && isSingleLatinNeighbour(runes[i+1]) {
			out.WriteRune(r)
			out.WriteByte(' ')
			out.WriteRune(runes[i+1])
			i += 2
			continue
		}
		out.WriteRune(r)
		i++
	}
	return out.String()
}

const (
	minFirstSourceSegmentChars = 80
	firstSourceSegmentChars    = 160
	minSourceSegmentChars      = 240
	maxSourceSegmentChars      = 700
)

// sourceSegments mirrors upstream _sourceSegments: the first segment is
// shortened to 80..160 source characters for startup latency, later segments
// are 240..700, and boundaries prefer sentence punctuation then whitespace.
func sourceSegments(text string) []string {
	runes := []rune(text)
	length := len(runes)
	if length == 0 {
		return nil
	}
	var segments []string
	for start := 0; start < length; {
		minChars := minSourceSegmentChars
		maxChars := maxSourceSegmentChars
		if start == 0 {
			minChars = minFirstSourceSegmentChars
			maxChars = firstSourceSegmentChars
		}
		hardLimit := start + maxChars
		if hardLimit > length {
			hardLimit = length
		}
		end := 0
		if hardLimit >= length {
			end = length
		} else {
			softStart := start + minChars
			if softStart > hardLimit {
				softStart = hardLimit
			}
			for index := hardLimit - 1; index >= softStart; index-- {
				switch runes[index] {
				case '.', '!', '?', ';', '\n':
					end = index + 1
				}
				if end != 0 {
					break
				}
			}
			if end == 0 {
				for index := hardLimit - 1; index >= softStart; index-- {
					if unicode.IsSpace(runes[index]) {
						end = index + 1
						break
					}
				}
			}
			if end == 0 {
				end = hardLimit
			}
		}
		for end > 0 && end < length && isASCIIDigit(runes[end-1]) && isASCIIDigit(runes[end]) {
			end++
		}
		for end < length && unicode.IsSpace(runes[end]) {
			end++
		}
		if end > start {
			segments = append(segments, string(runes[start:end]))
		}
		start = end
	}
	return segments
}

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

// isRussianWord reports whether word is a non-empty Russian word using basic
// Cyrillic letters, matching dictionary key validation.
func isRussianWord(word string) bool {
	if word == "" {
		return false
	}
	for _, r := range word {
		r = unicode.ToLower(r)
		if (r < 'а' || r > 'я') && r != 'ё' {
			return false
		}
	}
	return true
}

// replaceCharacters mirrors upstream _replaceCharacters: keys are looked up
// lowercased and values replace the original rune.
func replaceCharacters(text string, cfg config) string {
	var out strings.Builder
	out.Grow(len(text))
	for _, r := range text {
		if replacement, ok := cfg.Characters[strings.ToLower(string(r))]; ok {
			out.WriteString(replacement)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func isWordRune(r rune) bool {
	return isCyrillicBasic(r) || extraLetterSet[r] || r == combiningAcute
}

func unreadableSet(cfg config) map[rune]bool {
	unreadable := make(map[rune]bool, len(unreadableBase))
	for r := range unreadableBase {
		lower := string(unicode.ToLower(r))
		if _, ok := cfg.Characters[lower]; ok {
			continue
		}
		if _, ok := cfg.SingleCharacters[lower]; ok {
			continue
		}
		unreadable[r] = true
	}
	return unreadable
}

func brailleExpansion(r rune) string {
	code := r - 0x2800
	labels := make([]string, 0, 9)
	for offset, label := range brailleDotLabels {
		if code&(1<<uint(offset)) != 0 {
			labels = append(labels, label)
		}
	}
	switch len(labels) {
	case 0:
		return " брайлевский пробел "
	case 8:
		return " брайлевское восьмиточие "
	case 1:
		labels = append(labels, "брайлевская точка")
	default:
		labels = append(labels, "брайлевские точки")
	}
	return " " + strings.Join(labels, " ") + " "
}

// encodeChunk mirrors upstream _encodeChunk with the plugin [dictionary]
// extension. The lookup callback is invoked with context.Background(); the
// engine's callback closes over the request context for cancellation.
func encodeChunk(chunk string, cfg config, lookup func(ctx context.Context, word string) (string, bool, error)) ([]byte, error) {
	chunk = strings.Join(strings.Fields(chunk), " ")
	if chunk == "" {
		return nil, nil
	}
	runes := []rune(chunk)
	var words strings.Builder
	start := 0
	for i := 0; i < len(runes); {
		if isWordRune(runes[i]) {
			j := i
			for j < len(runes) && isWordRune(runes[j]) {
				j++
			}
			words.WriteString(replaceCharacters(string(runes[start:i]), cfg))
			word := replaceCharacters(string(runes[i:j]), cfg)
			pronunciation, err := wordsSearch(word, cfg, lookup)
			if err != nil {
				return nil, err
			}
			words.WriteString(pronunciation)
			start = j
			i = j
			continue
		}
		i++
	}
	words.WriteString(replaceCharacters(string(runes[start:]), cfg))
	text := words.String()

	var translated strings.Builder
	translated.Grow(len(text) + 16)
	for _, r := range text {
		switch r {
		case '(', ')':
			translated.WriteByte(' ')
		default:
			if r >= 0x2800 && r <= 0x28FF {
				translated.WriteString(brailleExpansion(r))
			} else {
				translated.WriteRune(r)
			}
		}
	}

	unreadable := unreadableSet(cfg)
	encoded := make([]byte, 0, len(text))
	for _, r := range translated.String() {
		if unreadable[r] {
			encoded = append(encoded, ' ')
			continue
		}
		// Safety exception to upstream parity: the C core takes
		// NUL-terminated strings, so never emit a NUL byte.
		if r == 0 {
			encoded = append(encoded, ' ')
			continue
		}
		if b, ok := charmap.KOI8R.EncodeRune(r); ok {
			encoded = append(encoded, b)
		} else {
			// Python encodes each rune with errors="ignore"; an empty result
			// is replaced with a single space.
			encoded = append(encoded, ' ')
		}
	}
	return encoded, nil
}

func wordsSearch(word string, cfg config, lookup func(ctx context.Context, word string) (string, bool, error)) (string, error) {
	if strings.ContainsRune(word, combiningAcute) {
		return strings.Replace(word, string(combiningAcute), "+", 1), nil
	}
	key := strings.ToLower(word)
	if pronunciation, ok := cfg.Dictionary[key]; ok {
		// The configured pronunciation is used verbatim apart from stress
		// normalization; [characters] is applied to the input word before lookup.
		return strings.ReplaceAll(pronunciation, string(combiningAcute), "+"), nil
	}
	if lookup != nil {
		pronunciation, found, err := lookup(context.Background(), key)
		if err != nil {
			return "", err
		}
		if found {
			return pronunciation, nil
		}
	}
	return word, nil
}

// spellingText is the plugin spelling extension: it speaks each original raw
// rune as its SingleCharacters name (or Characters replacement), with a
// whitespace rune spoken as "пробел". The caller passes trimmed text and
// suppresses empty/whitespace-only input before calling.
func spellingText(text string, cfg config) string {
	var parts []string
	for _, r := range text {
		if unicode.IsSpace(r) {
			parts = append(parts, "пробел")
			continue
		}
		lower := strings.ToLower(string(r))
		if name, ok := cfg.SingleCharacters[lower]; ok {
			parts = append(parts, name)
			continue
		}
		if replacement, ok := cfg.Characters[lower]; ok {
			parts = append(parts, replacement)
			continue
		}
		parts = append(parts, string(r))
	}
	return strings.Join(parts, " ")
}
