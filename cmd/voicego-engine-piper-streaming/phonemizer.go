package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// eSpeak NG clause terminator constants (internal translate.h values from
// espeak-ng 1.52.0; the patched speak_lib.h only exposes the function). The
// low 20 bits carry the clause type, punctuation and pause information; we
// only need the sentence boundary bit and the punctuation/type combination
// used by the piper phoneme joiner.
const (
	clauseIntonationFullStop = 0x00000000
	clauseIntonationComma    = 0x00001000
	clauseIntonationQuestion = 0x00002000
	clauseIntonationExclam   = 0x00003000
	clauseTypeClause         = 0x00040000
	clauseTypeSentence       = 0x00080000
	clauseTermMask           = 0x000FFFFF
	clausePeriod             = 40 | clauseIntonationFullStop | clauseTypeSentence
	clauseComma              = 20 | clauseIntonationComma | clauseTypeClause
	clauseQuestion           = 40 | clauseIntonationQuestion | clauseTypeSentence
	clauseExclamation        = 45 | clauseIntonationExclam | clauseTypeSentence
	clauseColon              = 30 | clauseIntonationFullStop | clauseTypeClause
	clauseSemicolon          = 30 | clauseIntonationComma | clauseTypeClause
	phonemeIDPad             = "_"
	phonemeIDBOS             = "^"
	phonemeIDEOS             = "$"
	espeakPhonemeModeIPA     = 0x02
	espeakTextModeAutodetect = 0
)

// clause is one espeak_TextToPhonemesWithTerminator result: its raw IPA
// phoneme string and terminator bitmask. endOfSentence is derived from the
// clause type bits, matching the piper/phonemize join rule.
type clause struct {
	phonemes      string
	terminator    int
	endOfSentence bool
}

func newClause(phonemes string, terminator int) clause {
	t := terminator & clauseTermMask
	return clause{
		phonemes:      phonemes,
		terminator:    terminator,
		endOfSentence: (t & clauseTypeSentence) == clauseTypeSentence,
	}
}

// terminatorString maps a clause terminator to the punctuation string piper
// appends to phonetic output. Unknown terminators yield "".
func terminatorString(terminator int) string {
	switch terminator & clauseTermMask {
	case clausePeriod:
		return "."
	case clauseQuestion:
		return "?"
	case clauseExclamation:
		return "!"
	case clauseComma:
		return ","
	case clauseColon:
		return ":"
	case clauseSemicolon:
		return ";"
	default:
		return ""
	}
}

// parenAnnotation matches parenthesized annotations emitted in espeak IPA
// output (e.g. language switches). piper strips them before the token join:
// re.sub(r"\([^)]+\)", "", phonemes_str).
var parenAnnotation = regexp.MustCompile(`\([^)]+\)`)

// stripParenAnnotations removes all non-nested (...) spans with at least one
// character inside, mirroring Python's re.sub(r"\([^)]+\)", "", s).
func stripParenAnnotations(s string) string {
	if !strings.ContainsRune(s, '(') {
		return s
	}
	return parenAnnotation.ReplaceAllString(s, "")
}

// clausesToSentences implements the Phase 0 sherpa-compatible join rule. Each
// returned byte string is one sentence's NFD-normalized IPA, ready to map to
// phoneme IDs with IDsForSentence.
func clausesToSentences(clauses []clause) []string {
	var out []string
	var b strings.Builder
	for _, c := range clauses {
		ph := stripParenAnnotations(c.phonemes)
		term := terminatorString(c.terminator)
		b.WriteString(ph)
		b.WriteString(term)
		if !c.endOfSentence && term != "" {
			b.WriteByte(' ')
		}
		if c.endOfSentence {
			out = append(out, norm.NFD.String(b.String()))
			b.Reset()
		}
	}
	if b.Len() > 0 {
		out = append(out, norm.NFD.String(b.String()))
	}
	return out
}

// sentenceIDs maps one NFD-normalized IPA sentence into the sherpa-compatible
// token layout [BOS, phoneme, PAD, ..., phoneme, PAD, EOS] with NO PAD after
// BOS. Phoneme map keys are single runes; unknown runes are skipped, matching
// piper's token map lookup behavior. It fails closed when the map lacks the
// required BOS/PAD/EOS symbols or has malformed entries.
func sentenceIDs(sentence string, phonemeIDMap map[string][]int64) ([]int64, error) {
	bos, ok := firstID(phonemeIDMap, phonemeIDBOS)
	if !ok {
		return nil, fmt.Errorf("%w: phoneme_id_map missing BOS %q", ErrModelLoad, phonemeIDBOS)
	}
	pad, ok := firstID(phonemeIDMap, phonemeIDPad)
	if !ok {
		return nil, fmt.Errorf("%w: phoneme_id_map missing PAD %q", ErrModelLoad, phonemeIDPad)
	}
	eos, ok := firstID(phonemeIDMap, phonemeIDEOS)
	if !ok {
		return nil, fmt.Errorf("%w: phoneme_id_map missing EOS %q", ErrModelLoad, phonemeIDEOS)
	}
	ids := make([]int64, 0, utf8.RuneCountInString(sentence)*2+2)
	ids = append(ids, bos)
	for _, r := range sentence {
		v, ok := phonemeIDMap[string(r)]
		if !ok || len(v) == 0 {
			continue
		}
		ids = append(ids, v[0], pad)
	}
	ids = append(ids, eos)
	return ids, nil
}

func firstID(m map[string][]int64, key string) (int64, bool) {
	v, ok := m[key]
	if !ok || len(v) == 0 {
		return 0, false
	}
	return v[0], true
}

// phonemizeSentences converts clauses into per-sentence token ID slices. It
// is pure so tests can verify the join rule without native eSpeak loaded.
func phonemizeSentences(clauses []clause, phonemeIDMap map[string][]int64) ([][]int64, error) {
	sentences := clausesToSentences(clauses)
	out := make([][]int64, 0, len(sentences))
	for _, s := range sentences {
		ids, err := sentenceIDs(s, phonemeIDMap)
		if err != nil {
			return nil, err
		}
		out = append(out, ids)
	}
	return out, nil
}
