package types

import "strings"

// NotifyMask is the per-message notification subscription snapshot taken from
// the session's SET NOTIFICATION state when a message is admitted.
type NotifyMask uint8

// Notification event bits. The zero value (default) subscribes to nothing,
// matching upstream speech-dispatcher's GlobalFDSet.notification default.
const (
	NotifyBegin NotifyMask = 1 << iota
	NotifyEnd
	NotifyIndexMarks
	NotifyPause
	NotifyResume
	NotifyCancel

	NotifyAll = NotifyBegin | NotifyEnd | NotifyIndexMarks | NotifyPause | NotifyResume | NotifyCancel
)

// ParseNotifyEvent maps a SET NOTIFICATION event token (case-insensitive) to
// its mask bit. "all" returns every bit.
func ParseNotifyEvent(event string) (NotifyMask, bool) {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "begin":
		return NotifyBegin, true
	case "end":
		return NotifyEnd, true
	case "index_marks":
		return NotifyIndexMarks, true
	case "pause":
		return NotifyPause, true
	case "resume":
		return NotifyResume, true
	case "cancel":
		return NotifyCancel, true
	case "all":
		return NotifyAll, true
	}
	return 0, false
}
