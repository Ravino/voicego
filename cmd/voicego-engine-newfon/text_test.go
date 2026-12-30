//go:build !linux || !newfon_real || !cgo

package main

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"
)

func decodeNewfonKOI8R(t *testing.T, data []byte) string {
	t.Helper()
	decoded, err := charmap.KOI8R.NewDecoder().String(string(data))
	if err != nil {
		t.Fatalf("decode KOI8-R %x: %v", data, err)
	}
	return decoded
}

func encodeNewfonChunkForTest(t *testing.T, text string, cfg config, lookup func(context.Context, string) (string, bool, error)) ([]byte, string) {
	t.Helper()
	data, err := encodeChunk(text, cfg, lookup)
	if err != nil {
		t.Fatalf("encodeChunk(%q): %v", text, err)
	}
	return data, decodeNewfonKOI8R(t, data)
}

func TestProcessTextCases(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		input string
		want  string
	}{
		// Single characters use their spoken name, preserving unknown runes.
		{"б", "бэ"},
		{"Б", "бэ"},
		{"a", "эй"},
		{"A", "эй"},
		{"?", "?"},
		{"ё", "ё"},
		// camelCase boundaries.
		{"chatGPT", "chat джи пи ти"},
		{"RuTTS", "Ru ти ти эс"},
		{"TTSEngine", "ти ти эс Engine"},
		{"приветМир", "привет Мир"},
		{"АБВГд", "АБВ гэ дэ"},
		// Single Latin letters only when not adjacent to а-яё/a-z.
		{"а b в", "а би в"},
		{" a ", " эй "},
		{"ab", "ab"},
		{"aб", "aб"},
		{"aі", "эйі"},
		{"aѣ", "эйѣ"},
		// Uppercase consonant abbreviations of 3-4 letters.
		{"xHTML", "экс эйчь ти эм эл"},
		{"HTML", "эйчь ти эм эл"},
		{"SCSI", "эс си эс ай"},
		{"ВСНХ", "вэ эс эн ха"},
		{"МВД", "эм вэ дэ"},
		{"PNG", "пи эн джи"},
		{"BCDA", "би си ди эй"},
		{"BCDF", "би си ди эф"},
		{"ОЗОН", "ОЗОН"},
		{"GIF", "GIF"},
		{"НАТО", "НАТО"},
		{"ABCD", "ABCD"},
		{"ЁЖК", "ЁЖК"},
		// Lowercase/mixed consonant abbreviations.
		{"ттс", "тэ тэ эс"},
		{"фсб", "эф эс бэ"},
		{"ТтС", "тэ тэ С"},
		{"кот", "кот"},
		// Letter after a digit.
		{"1а", "1 а"},
		{"2b", "2 би"},
		{"2б", "2 б"},
		{"12б", "12 б"},
		{"3я", "3 я"},
		{"1а2б", "1 а2 б"},
		{"1і", "1і"},
	}
	for _, tc := range cases {
		if got := processText(tc.input, cfg); got != tc.want {
			t.Errorf("processText(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestProcessTextSingleCharacterOverride(t *testing.T) {
	cfg := defaultConfig()
	cfg.SingleCharacters["q"] = "ку"
	if got := processText("q", cfg); got != "ку" {
		t.Fatalf("single override = %q, want %q", got, "ку")
	}
	if got := processText("Q", cfg); got != "ку" {
		t.Fatalf("uppercase single override = %q, want %q", got, "ку")
	}
}

func TestSourceSegments(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"empty", "", nil},
		{"short", "привет", []string{"привет"}},
		{
			"punctuation at 100 with skipped space",
			strings.Repeat("a", 99) + ". " + strings.Repeat("b", 199),
			[]string{strings.Repeat("a", 99) + ". ", strings.Repeat("b", 199)},
		},
		{
			"punctuation before softStart ignored",
			strings.Repeat("a", 79) + "." + strings.Repeat("b", 220),
			[]string{strings.Repeat("a", 79) + "." + strings.Repeat("b", 80), strings.Repeat("b", 140)},
		},
		{
			"punctuation preferred over earlier whitespace",
			strings.Repeat("a", 90) + "! " + strings.Repeat("a", 208),
			[]string{strings.Repeat("a", 90) + "! ", strings.Repeat("a", 208)},
		},
		{
			"whitespace fallback",
			strings.Repeat("a", 100) + " " + strings.Repeat("a", 199),
			[]string{strings.Repeat("a", 100) + " ", strings.Repeat("a", 199)},
		},
		{
			"all 300 splits at hard limit",
			strings.Repeat("a", 300),
			[]string{strings.Repeat("a", 160), strings.Repeat("a", 140)},
		},
		{
			"digits extend past hard limit",
			strings.Repeat("a", 155) + "1234567890" + strings.Repeat("b", 135),
			[]string{strings.Repeat("a", 155) + "1234567890", strings.Repeat("b", 135)},
		},
		{
			"trailing spaces included in previous segment",
			strings.Repeat("a", 100) + ".   " + strings.Repeat("b", 200),
			[]string{strings.Repeat("a", 100) + ".   ", strings.Repeat("b", 200)},
		},
		{
			"long 1000",
			strings.Repeat("a", 1000),
			[]string{strings.Repeat("a", 160), strings.Repeat("a", 700), strings.Repeat("a", 140)},
		},
		{
			"rune based Cyrillic",
			strings.Repeat("а", 100) + "." + strings.Repeat("б", 100),
			[]string{strings.Repeat("а", 100) + ".", strings.Repeat("б", 100)},
		},
		{
			"newline is punctuation",
			strings.Repeat("a", 100) + "\n" + strings.Repeat("b", 200),
			[]string{strings.Repeat("a", 100) + "\n", strings.Repeat("b", 200)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sourceSegments(tc.text)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sourceSegments lengths = %v, want %v", segmentLengths(got), segmentLengths(tc.want))
			}
		})
	}
}

func segmentLengths(segments []string) []int {
	lengths := make([]int, 0, len(segments))
	for _, segment := range segments {
		lengths = append(lengths, len([]rune(segment)))
	}
	return lengths
}

func TestEncodeChunkWhitespaceAndKOI8R(t *testing.T) {
	cfg := defaultConfig()
	for _, input := range []string{"", "   ", " \t\n\r "} {
		data, err := encodeChunk(input, cfg, nil)
		if err != nil || data != nil {
			t.Errorf("encodeChunk(%q) = %x, %v, want nil", input, data, err)
		}
	}

	_, decoded := encodeNewfonChunkForTest(t, "  привет   мир \n", cfg, nil)
	if decoded != "привет мир" {
		t.Fatalf("collapsed text = %q", decoded)
	}

	_, decoded = encodeNewfonChunkForTest(t, "Ёлка🌲растёт — да\x00нет…", cfg, nil)
	if decoded != "Ёлка растёт   да нет " {
		t.Fatalf("unusual characters = %q", decoded)
	}

	_, decoded = encodeNewfonChunkForTest(t, "да — нет… «так» №1", cfg, nil)
	if decoded != "да   нет   так   1" {
		t.Fatalf("non-KOI8-R punctuation = %q", decoded)
	}

	// Parentheses are translated to spaces.
	_, decoded = encodeNewfonChunkForTest(t, "да (нет)", cfg, nil)
	if decoded != "да  нет " {
		t.Fatalf("parentheses = %q", decoded)
	}

	// NUL is never forwarded to the C core.
	data, decoded := encodeNewfonChunkForTest(t, "а\x00б", cfg, nil)
	if decoded != "а б" {
		t.Fatalf("NUL text = %q", decoded)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		t.Fatalf("encoded chunk contains NUL: %x", data)
	}
}

func TestEncodeChunkCharactersAndDictionary(t *testing.T) {
	cfg := defaultConfig()
	cfg.Characters["@"] = "собака"
	cfg.Dictionary = map[string]string{"молоко": "мо+локо"}

	_, decoded := encodeNewfonChunkForTest(t, "да@нет", cfg, nil)
	if decoded != "дасобаканет" {
		t.Fatalf("characters in gaps = %q", decoded)
	}

	// [characters] runs case-insensitively inside words and before [dictionary].
	var lookups []string
	lookup := func(_ context.Context, word string) (string, bool, error) {
		lookups = append(lookups, word)
		return "", false, nil
	}
	_, decoded = encodeNewfonChunkForTest(t, "ХЛѢБЪ", cfg, lookup)
	if !reflect.DeepEqual(lookups, []string{"хлебъ"}) {
		t.Fatalf("lookups = %v, want [хлебъ]", lookups)
	}
	if decoded != "ХЛеБЪ" {
		t.Fatalf("characters inside word = %q", decoded)
	}

	lookups = nil
	_, decoded = encodeNewfonChunkForTest(t, "Молоко", cfg, lookup)
	if decoded != "мо+локо" {
		t.Fatalf("dictionary pronunciation = %q", decoded)
	}
	if len(lookups) != 0 {
		t.Fatalf("lookup called for dictionary word: %v", lookups)
	}

	// Explicit stress in input takes precedence over dictionary and lookup.
	lookups = nil
	_, decoded = encodeNewfonChunkForTest(t, "мо́локо", cfg, lookup)
	if decoded != "мо+локо" {
		t.Fatalf("explicit stress = %q", decoded)
	}
	if len(lookups) != 0 {
		t.Fatalf("lookup called for explicitly stressed word: %v", lookups)
	}

	// Fallback lookup receives the lowercased key.
	cfgWithLookup := defaultConfig()
	lookup = func(_ context.Context, word string) (string, bool, error) {
		lookups = append(lookups, word)
		if word == "замок" {
			return "за+мок", true, nil
		}
		return "", false, nil
	}
	lookups = nil
	_, decoded = encodeNewfonChunkForTest(t, "Замок", cfgWithLookup, lookup)
	if decoded != "за+мок" {
		t.Fatalf("lookup pronunciation = %q", decoded)
	}
	if !reflect.DeepEqual(lookups, []string{"замок"}) {
		t.Fatalf("lookup keys = %v, want [замок]", lookups)
	}

	sentinel := errors.New("lookup failed")
	if _, err := encodeChunk("слово", cfg, func(context.Context, string) (string, bool, error) {
		return "", false, sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("lookup error = %v, want %v", err, sentinel)
	}
}

func TestWordsSearchAcuteHandling(t *testing.T) {
	cfg := defaultConfig()
	got, err := wordsSearch("мо́ло́ко", cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "мо+ло́ко" {
		t.Fatalf("wordsSearch acute = %q, want %q", got, "мо+ло́ко")
	}
	cfg.Dictionary = map[string]string{"молоко": "мо+локо"}
	got, err = wordsSearch("мо́локо", cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "мо+локо" {
		t.Fatalf("wordsSearch explicit stress = %q", got)
	}
}

func TestEncodeChunkBraille(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		input string
		want  string
	}{
		{"⠀", " брайлевский пробел "},
		{"⠁", " первая брайлевская точка "},
		{"⠈", " четвёртая брайлевская точка "},
		{"⢀", " восьмая брайлевская точка "},
		{"⠃", " первая вторая брайлевские точки "},
		{"⣿", " брайлевское восьмиточие "},
	}
	for _, tc := range cases {
		_, decoded := encodeNewfonChunkForTest(t, tc.input, cfg, nil)
		if decoded != tc.want {
			t.Errorf("braille %q = %q, want %q", tc.input, decoded, tc.want)
		}
	}
}

func TestUnreadableCharactersAndOverrides(t *testing.T) {
	if len(unreadableBase) != 62 {
		t.Fatalf("unreadableBase size = %d, want 62", len(unreadableBase))
	}
	if unreadableBase['ё'] || unreadableBase['Ё'] {
		t.Fatal("ё/Ё must not be unreadable")
	}
	if !unreadableBase['©'] || !unreadableBase['│'] {
		t.Fatal("© and │ must be unreadable by default")
	}

	cfg := defaultConfig()
	_, decoded := encodeNewfonChunkForTest(t, "©│°", cfg, nil)
	if decoded != "   " {
		t.Fatalf("default unreadable = %q", decoded)
	}

	cfgWithCharacters := defaultConfig()
	cfgWithCharacters.Characters["©"] = "копирайт"
	_, decoded = encodeNewfonChunkForTest(t, "©", cfgWithCharacters, nil)
	if decoded != "копирайт" {
		t.Fatalf("characters override = %q", decoded)
	}

	// A [single_characters] key removes the symbol from the unreadable set,
	// so the raw KOI8-R character is passed through _encodeChunk.
	cfgWithSingle := defaultConfig()
	cfgWithSingle.SingleCharacters["©"] = "копирайт"
	data, decoded := encodeNewfonChunkForTest(t, "©", cfgWithSingle, nil)
	if decoded != "©" || !bytes.Equal(data, []byte{0xbf}) {
		t.Fatalf("single_characters override = %q (%x), want raw © (bf)", decoded, data)
	}
}

func TestSpellingText(t *testing.T) {
	cfg := defaultConfig()
	cfg.Characters["@"] = "собака"
	cases := []struct {
		input string
		want  string
	}{
		{"", ""},
		{"да", "дэ а"},
		{"ab", "эй би"},
		{"a b", "эй пробел би"},
		{"a\tb", "эй пробел би"},
		{"a\nb", "эй пробел би"},
		{"e", "и"},
		{"@", "собака"},
		{"Я", "Я"},
	}
	for _, tc := range cases {
		if got := spellingText(tc.input, cfg); got != tc.want {
			t.Errorf("spellingText(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
