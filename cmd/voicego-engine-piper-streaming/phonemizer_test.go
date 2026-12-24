package main

import (
	"errors"
	"reflect"
	"testing"

	"golang.org/x/text/unicode/norm"
)

func TestNewClause_EndOfSentenceFromTypeBits(t *testing.T) {
	cases := []struct {
		term int
		want bool
	}{
		{clausePeriod, true},
		{clauseQuestion, true},
		{clauseExclamation, true},
		{clauseComma, false},
		{clauseColon, false},
		{clauseSemicolon, false},
		{clauseTypeSentence, true},
		{clauseTypeClause, false},
		{0, false},
	}
	for _, c := range cases {
		got := newClause("x", c.term)
		if got.endOfSentence != c.want {
			t.Errorf("newClause(term=%#x).endOfSentence = %v, want %v", c.term, got.endOfSentence, c.want)
		}
		if got.terminator != c.term {
			t.Errorf("terminator field = %#x, want %#x", got.terminator, c.term)
		}
	}
}

func TestTerminatorString(t *testing.T) {
	cases := []struct {
		term int
		want string
	}{
		{clausePeriod, "."},
		{clauseQuestion, "?"},
		{clauseExclamation, "!"},
		{clauseComma, ","},
		{clauseColon, ":"},
		{clauseSemicolon, ";"},
		{0, ""},
		{clauseTypeSentence, ""},
		{clauseIntonationQuestion, ""},
	}
	for _, c := range cases {
		if got := terminatorString(c.term); got != c.want {
			t.Errorf("terminatorString(%#x) = %q, want %q", c.term, got, c.want)
		}
	}
}

func TestStripParenAnnotations(t *testing.T) {
	cases := []struct{ in, want string }{
		{"hə(lə)lo", "həlo"},
		{"(en)həlo", "həlo"},
		{"həlo(world)", "həlo"},
		{"a(b)c(d)e", "ace"},
		{"()empty", "()empty"}, // regex requires at least one char inside
		{"no parens", "no parens"},
		{"unclosed (annotation", "unclosed (annotation"},
		{"nested (a(b)c) out", "nested c) out"}, // regex stops at first ')'
	}
	for _, c := range cases {
		if got := stripParenAnnotations(c.in); got != c.want {
			t.Errorf("stripParenAnnotations(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClausesToSentences_JoinRule(t *testing.T) {
	// Comma clause is non-EOS: punctuation appended AND a space inserted.
	// Period clause ends the sentence. NFD applied to the joined sentence.
	clauses := []clause{
		newClause("həlo", clauseComma),
		newClause("wɜld", clausePeriod),
		newClause("nɛkst", clauseQuestion),
		newClause("tail", clauseTypeClause),
	}
	got := clausesToSentences(clauses)
	want := []string{
		norm.NFD.String("həlo, wɜld."),
		norm.NFD.String("nɛkst?"),
		norm.NFD.String("tail"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("clausesToSentences = %#v, want %#v", got, want)
	}
}

func TestClausesToSentences_PunctuationUnknownAndEOS(t *testing.T) {
	// Unknown terminator yields no punctuation and no separator space.
	got := clausesToSentences([]clause{
		newClause("a", clauseTypeClause),
		newClause("b", clauseTypeClause),
		newClause("c", clausePeriod),
	})
	want := []string{norm.NFD.String("abc.")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unknown terminator join = %#v, want %#v", got, want)
	}
	// EOS with unknown terminator: no space, sentence flushes.
	got = clausesToSentences([]clause{
		newClause("one", clauseTypeSentence),
		newClause("two", clausePeriod),
	})
	want = []string{norm.NFD.String("one"), norm.NFD.String("two.")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EOS unknown terminator = %#v, want %#v", got, want)
	}
}

func TestClausesToSentences_NFDDiacritic(t *testing.T) {
	// "ç" (U+00E7) must decompose to "c" + U+0327 combining cedilla.
	got := clausesToSentences([]clause{newClause("ç", clausePeriod)})
	if len(got) != 1 {
		t.Fatalf("sentences len = %d", len(got))
	}
	want := "ç."
	if got[0] != want {
		t.Fatalf("NFD sentence = %q (% x), want %q (% x)", got[0], []byte(got[0]), want, []byte(want))
	}
}

func TestClausesToSentences_Empty(t *testing.T) {
	if got := clausesToSentences(nil); got != nil {
		t.Fatalf("empty clauses => %#v, want nil", got)
	}
	if got := clausesToSentences([]clause{}); len(got) != 0 {
		t.Fatalf("empty slice clauses => %#v, want empty", got)
	}
}

func testPhonemeMap() map[string][]int64 {
	return map[string][]int64{
		"_": {0},
		"^": {1},
		"$": {2},
		" ": {3},
		"h": {4},
		"ə": {5},
		"c": {6},
		",": {7},
		".": {8},
	}
}

func TestSentenceIDs_TokenLayout(t *testing.T) {
	ids, err := sentenceIDs("həc", testPhonemeMap())
	if err != nil {
		t.Fatalf("sentenceIDs: %v", err)
	}
	// BOS then (symbol, PAD) pairs then EOS — no PAD after BOS.
	want := []int64{1, 4, 0, 5, 0, 6, 0, 2}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
}

func TestSentenceIDs_SkipsUnknownAndCombiningRunes(t *testing.T) {
	m := testPhonemeMap()
	// NFD "ç" = "c" + combining cedilla (U+0327, absent from map).
	ids, err := sentenceIDs(norm.NFD.String("ç"), m)
	if err != nil {
		t.Fatalf("sentenceIDs: %v", err)
	}
	want := []int64{1, 6, 0, 2}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	// Unknown symbol "z" is skipped, PAD only after known symbols.
	ids, err = sentenceIDs("hzo", m)
	if err != nil {
		t.Fatalf("sentenceIDs: %v", err)
	}
	want = []int64{1, 4, 0, 2}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
}

func TestSentenceIDs_MissingRequiredSymbolsFail(t *testing.T) {
	for _, key := range []string{"^", "_", "$"} {
		m := testPhonemeMap()
		delete(m, key)
		if _, err := sentenceIDs("h", m); !errors.Is(err, ErrModelLoad) {
			t.Errorf("missing %q: err = %v, want ErrModelLoad", key, err)
		}
		// Empty ID list counts as missing too.
		m2 := testPhonemeMap()
		m2[key] = nil
		if _, err := sentenceIDs("h", m2); !errors.Is(err, ErrModelLoad) {
			t.Errorf("empty %q IDs: err = %v, want ErrModelLoad", key, err)
		}
	}
}

func TestPhonemizeSentences(t *testing.T) {
	clauses := []clause{
		newClause("hə", clauseComma),
		newClause("c", clausePeriod),
		newClause("h", clauseQuestion),
	}
	got, err := phonemizeSentences(clauses, testPhonemeMap())
	if err != nil {
		t.Fatalf("phonemizeSentences: %v", err)
	}
	// Sentence 1: "hə, c." (comma clause adds space) -> BOS h PAD ə PAD , PAD
	// space PAD c PAD . PAD EOS. Sentence 2: "h?" -> BOS h PAD ? is absent from map
	// so skipped; PAD then EOS.
	want := [][]int64{
		{1, 4, 0, 5, 0, 7, 0, 3, 0, 6, 0, 8, 0, 2},
		{1, 4, 0, 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("phonemizeSentences = %v, want %v", got, want)
	}
}

func TestPhonemizeSentences_PropagatesMapError(t *testing.T) {
	m := testPhonemeMap()
	delete(m, "^")
	if _, err := phonemizeSentences([]clause{newClause("h", clausePeriod)}, m); !errors.Is(err, ErrModelLoad) {
		t.Fatalf("err = %v, want ErrModelLoad", err)
	}
}
