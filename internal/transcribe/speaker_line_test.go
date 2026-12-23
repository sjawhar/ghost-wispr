package transcribe

import "testing"

// TestASpeakerLineNamesItsSpeaker fails if a segment, as a transcript a
// model reads writes it, does not begin with its speaker's label, the id the
// session stores a speaker's name under; or if a segment Deepgram gave no
// speaker (-1) is labelled as a speaker the model could name.
func TestASpeakerLineNamesItsSpeaker(t *testing.T) {
	for _, tc := range []struct {
		speaker int
		want    string
	}{
		{0, "Speaker 0: We ship Friday."},
		{3, "Speaker 3: We ship Friday."},
		{-1, "Unknown speaker: We ship Friday."},
	} {
		seg := Segment{Speaker: tc.speaker, Text: "  We ship Friday. "}
		if got := seg.SpeakerLine(); got != tc.want {
			t.Errorf("speaker %d: SpeakerLine() = %q, want %q", tc.speaker, got, tc.want)
		}
	}
}

// TestASpeakerLineNamesItsSpeakerByNameFirst fails if SpeakerLine labels a
// segment that carries a speaker's name by its number instead, writes a
// proposed name as if it were confirmed, or writes a name a label cannot
// hold (a colon or a line break, which would end the label early): once its
// speaker number is erased (-1), the label is the only record of who spoke.
func TestASpeakerLineNamesItsSpeakerByNameFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		seg  Segment
		want string
	}{
		{"confirmed name", Segment{Speaker: 3, SpeakerName: "Sami", Text: " We ship Friday. "}, "Sami: We ship Friday."},
		{"proposed name", Segment{Speaker: -1, SpeakerName: "Sami", SpeakerNameProposed: true, Text: "We ship Friday."}, "Sami (proposed): We ship Friday."},
		{"number with no name", Segment{Speaker: 2, Text: "We ship Friday."}, "Speaker 2: We ship Friday."},
		{"no number and no name", Segment{Speaker: -1, Text: "We ship Friday."}, "Unknown speaker: We ship Friday."},
		{"proposed flag with no name", Segment{Speaker: -1, SpeakerNameProposed: true, Text: "We ship Friday."}, "Unknown speaker: We ship Friday."},
		{"blank name", Segment{Speaker: 1, SpeakerName: " \t", Text: "We ship Friday."}, "Speaker 1: We ship Friday."},
		{"name with a colon and a line break", Segment{Speaker: -1, SpeakerName: "Dr.\nSmith: CTO", SpeakerNameProposed: true, Text: "We ship Friday."}, "Dr. Smith CTO (proposed): We ship Friday."},
	} {
		if got := tc.seg.SpeakerLine(); got != tc.want {
			t.Errorf("%s: SpeakerLine() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestWithoutSpeakerLabelsLeavesTheWords fails if WithoutSpeakerLabels
// leaves a label SpeakerLine wrote at the start of a line, or takes away a
// word that is not one: "Speaker" inside a line, or a line with no label.
func TestWithoutSpeakerLabelsLeavesTheWords(t *testing.T) {
	labeled := "Speaker 0: We ship Friday.\nSpeaker 12: The speaker 1 said no.\nUnknown speaker: Fine.\nNo label here.\n"
	want := "We ship Friday.\nThe speaker 1 said no.\nFine.\nNo label here.\n"
	if got := WithoutSpeakerLabels(labeled); got != want {
		t.Errorf("WithoutSpeakerLabels = %q, want %q", got, want)
	}
}

// TestWithoutSpeakerLabelsStripsEveryLabelSpeakerLineWrites fails if a
// label SpeakerLine writes is left at the start of a line of a transcript
// made of its lines: a confirmed name, a proposed name, a number, no speaker,
// and a name that held a colon. It also fails if a proposed name's label is
// left beside a line with no label, or if the words of a transcript with no
// labels, a colon in one of them, change.
func TestWithoutSpeakerLabelsStripsEveryLabelSpeakerLineWrites(t *testing.T) {
	segments := []Segment{
		{Speaker: 3, SpeakerName: "Sami", Text: "We ship Friday."},
		{Speaker: -1, SpeakerName: "Aditya Shah", SpeakerNameProposed: true, Text: "Agreed: Friday."},
		{Speaker: 2, Text: "The speaker 1 said no."},
		{Speaker: -1, Text: "Fine."},
		{Speaker: -1, SpeakerName: "Dr. Smith: CTO", SpeakerNameProposed: true, Text: "Noted."},
	}
	var labeled string
	for i := range segments {
		labeled += segments[i].SpeakerLine() + "\n"
	}
	want := "We ship Friday.\nAgreed: Friday.\nThe speaker 1 said no.\nFine.\nNoted.\n"
	if got := WithoutSpeakerLabels(labeled); got != want {
		t.Errorf("WithoutSpeakerLabels(%q) = %q, want %q", labeled, got, want)
	}

	mixed := "Aditya Shah (proposed): We ship.\nNo label here.\n"
	if got, want := WithoutSpeakerLabels(mixed), "We ship.\nNo label here.\n"; got != want {
		t.Errorf("WithoutSpeakerLabels(%q) = %q, want %q", mixed, got, want)
	}

	plain := "We met at 12:30 and decided: ship Friday.\nNo label here.\n"
	if got := WithoutSpeakerLabels(plain); got != plain {
		t.Errorf("WithoutSpeakerLabels(%q) = %q, want it unchanged", plain, got)
	}
}
