package types_test

import (
	"testing"

	"voicego/internal/types"
)

func TestPriorityString(t *testing.T) {
	t.Parallel()
	cases := []struct {
		p    types.Priority
		want string
	}{
		{types.PriorityImportant, "important"},
		{types.PriorityMessage, "message"},
		{types.PriorityText, "text"},
		{types.PriorityNotification, "notification"},
		{types.PriorityProgress, "progress"},
		{types.Priority(0), "unknown"},
		{types.Priority(99), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.p.String(); got != tc.want {
			t.Errorf("Priority(%d).String()=%q want %q", tc.p, got, tc.want)
		}
	}
}

func TestParsePriority(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   types.Priority
		wantOK bool
	}{
		{"important", types.PriorityImportant, true},
		{"message", types.PriorityMessage, true},
		{"text", types.PriorityText, true},
		{"notification", types.PriorityNotification, true},
		{"progress", types.PriorityProgress, true},
		{"", 0, false},
		{"Important", 0, false}, // ParsePriority is case-sensitive; the SSIP handler lowercases first
		{"garbage", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := types.ParsePriority(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Fatalf("priority=%d want %d", got, tc.want)
			}
		})
	}
}

// TestPreempts tests the priority preemption rules per the upstream
// speech-dispatcher resolve_priorities() table.
func TestPreempts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		pushed, current types.Priority
		want            bool
	}{
		// IMPORTANT pre-empts everything except itself.
		{"imp-vs-imp", types.PriorityImportant, types.PriorityImportant, false},
		{"imp-vs-msg", types.PriorityImportant, types.PriorityMessage, true},
		{"imp-vs-text", types.PriorityImportant, types.PriorityText, true},
		{"imp-vs-notif", types.PriorityImportant, types.PriorityNotification, true},
		{"imp-vs-prog", types.PriorityImportant, types.PriorityProgress, true},

		// MESSAGE pre-empts NOTIFICATION + PROGRESS only.
		{"msg-vs-imp", types.PriorityMessage, types.PriorityImportant, false},
		{"msg-vs-msg", types.PriorityMessage, types.PriorityMessage, false},
		{"msg-vs-text", types.PriorityMessage, types.PriorityText, false},
		{"msg-vs-notif", types.PriorityMessage, types.PriorityNotification, true},
		{"msg-vs-prog", types.PriorityMessage, types.PriorityProgress, true},

		// TEXT pre-empts TEXT (self), NOTIFICATION, PROGRESS.
		{"text-vs-imp", types.PriorityText, types.PriorityImportant, false},
		{"text-vs-msg", types.PriorityText, types.PriorityMessage, false},
		{"text-vs-text", types.PriorityText, types.PriorityText, true},
		{"text-vs-notif", types.PriorityText, types.PriorityNotification, true},
		{"text-vs-prog", types.PriorityText, types.PriorityProgress, true},

		// NOTIFICATION pre-empts NOTIFICATION only.
		{"notif-vs-imp", types.PriorityNotification, types.PriorityImportant, false},
		{"notif-vs-msg", types.PriorityNotification, types.PriorityMessage, false},
		{"notif-vs-text", types.PriorityNotification, types.PriorityText, false},
		{"notif-vs-notif", types.PriorityNotification, types.PriorityNotification, true},
		{"notif-vs-prog", types.PriorityNotification, types.PriorityProgress, false},

		// PROGRESS pre-empts nothing.
		{"prog-vs-imp", types.PriorityProgress, types.PriorityImportant, false},
		{"prog-vs-msg", types.PriorityProgress, types.PriorityMessage, false},
		{"prog-vs-text", types.PriorityProgress, types.PriorityText, false},
		{"prog-vs-notif", types.PriorityProgress, types.PriorityNotification, false},
		{"prog-vs-prog", types.PriorityProgress, types.PriorityProgress, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := types.Preempts(tc.pushed, tc.current); got != tc.want {
				t.Fatalf("Preempts(%v, %v)=%v want %v", tc.pushed, tc.current, got, tc.want)
			}
		})
	}
}

func TestPunctuationString(t *testing.T) {
	t.Parallel()
	cases := []struct {
		p    types.Punctuation
		want string
	}{
		{types.PunctNone, "none"},
		{types.PunctSome, "some"},
		{types.PunctMost, "most"},
		{types.PunctAll, "all"},
		{types.Punctuation(99), "none"},
	}
	for _, tc := range cases {
		if got := tc.p.String(); got != tc.want {
			t.Errorf("Punctuation(%d).String()=%q want %q", tc.p, got, tc.want)
		}
	}
}

func TestParsePunctuation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   types.Punctuation
		wantOK bool
	}{
		{"none", types.PunctNone, true},
		{"some", types.PunctSome, true},
		{"most", types.PunctMost, true},
		{"all", types.PunctAll, true},
		{"", 0, false},
		{"NONE", 0, false},
		{"garbage", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := types.ParsePunctuation(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Fatalf("got=%d want %d", got, tc.want)
			}
		})
	}
}
