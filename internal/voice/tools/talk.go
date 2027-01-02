package tools

// Speaker is who said a Line.
type Speaker int

const (
	// SpeakerRoom is the people in the room.
	SpeakerRoom Speaker = iota
	// SpeakerWispr is the voice itself.
	SpeakerWispr
	// SpeakerEcho is what came from the room but is mostly words that Wispr said
	// just then: the room's answer, or Wispr's own voice heard back.
	SpeakerEcho
)

// Line is what one speaker said before another one spoke, or one result of the
// recorder.
type Line struct {
	// Seq grows from line to line in a meeting. What the recorder makes of the
	// same speech later changes Words, not Seq.
	Seq      int
	Exchange int
	Speaker  Speaker
	Words    string
}

// Talk is what was said in a meeting's exchanges, in order.
type Talk struct {
	Lines []Line
	// Erased counts how often words of the meeting were deleted.
	Erased int
}
