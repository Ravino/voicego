package ssip

import (
	"bufio"
	"errors"
	"strings"
	"testing"
)

func TestReaderLimitedWithMaxData_ExactBoundaryMultiLine(t *testing.T) {
	t.Parallel()
	// "ab\ncd" == 5 decoded bytes.
	r := NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader("ab\r\ncd\r\n.\r\n")), 1024, 5)
	got, err := r.ReadData()
	if err != nil {
		t.Fatalf("exact boundary ReadData: %v", err)
	}
	if got != "ab\ncd" {
		t.Fatalf("body = %q, want %q", got, "ab\ncd")
	}

	// One byte over the total cap: the third line pushes total to 6.
	r = NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader("ab\r\ncde\r\n.\r\n")), 1024, 5)
	if _, err := r.ReadData(); !errors.Is(err, ErrDataTooLarge) {
		t.Fatalf("over-by-one err = %v, want ErrDataTooLarge", err)
	}
}

func TestReaderLimitedWithMaxData_MultiLineBounded(t *testing.T) {
	t.Parallel()
	// 100 ten-byte lines joined by 99 newlines = 1099 decoded bytes.
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		sb.WriteString("0123456789\r\n")
	}
	sb.WriteString(".\r\n")
	input := sb.String()

	r := NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader(input)), 64, 1099)
	got, err := r.ReadData()
	if err != nil {
		t.Fatalf("exact 1099-byte multi-line body: %v", err)
	}
	if len(got) != 1099 {
		t.Fatalf("decoded length = %d, want 1099", len(got))
	}

	r = NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader(input)), 64, 1098)
	if _, err := r.ReadData(); !errors.Is(err, ErrDataTooLarge) {
		t.Fatalf("1099-byte body with cap 1098: err = %v, want ErrDataTooLarge", err)
	}
}

func TestReaderLimitedWithMaxData_DotStuffingCountsUnstuffed(t *testing.T) {
	t.Parallel()
	// "..abc" decodes to ".abc" = 4 bytes.
	r := NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader("..abc\r\n.\r\n")), 1024, 4)
	got, err := r.ReadData()
	if err != nil {
		t.Fatalf("dot-stuffed exact body: %v", err)
	}
	if got != ".abc" {
		t.Fatalf("body = %q, want .abc", got)
	}

	r = NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader("..abcd\r\n.\r\n")), 1024, 4)
	if _, err := r.ReadData(); !errors.Is(err, ErrDataTooLarge) {
		t.Fatalf("dot-stuffed over body: err = %v, want ErrDataTooLarge", err)
	}
}

func TestReaderLimitedWithMaxData_SingleLineOverDataCap(t *testing.T) {
	t.Parallel()
	// Line fits maxLine (16 MiB) but exceeds the total data cap.
	r := NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader(strings.Repeat("z", 200)+"\r\n.\r\n")), 1<<20, 100)
	if _, err := r.ReadData(); !errors.Is(err, ErrDataTooLarge) {
		t.Fatalf("single line over data cap: err = %v, want ErrDataTooLarge", err)
	}
}

func TestReaderLimitedWithMaxData_NewlinesCountTowardCap(t *testing.T) {
	t.Parallel()
	// Three empty lines decode to "\n\n" (2 bytes), not 0.
	input := "\r\n\r\n\r\n.\r\n"
	r := NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader(input)), 64, 2)
	got, err := r.ReadData()
	if err != nil {
		t.Fatalf("empty-lines exact: %v", err)
	}
	if got != "\n\n" {
		t.Fatalf("body = %q, want two newlines", got)
	}
	r = NewReaderLimitedWithMaxData(bufio.NewReader(strings.NewReader(input)), 64, 1)
	if _, err := r.ReadData(); !errors.Is(err, ErrDataTooLarge) {
		t.Fatalf("empty-lines over: err = %v, want ErrDataTooLarge", err)
	}
}
