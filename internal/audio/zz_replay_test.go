package audio

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestZZReplay replays a CCT trace from $CCREPLAY on one clock and prints
// each Stamp as "STAMP i ns"; it reports the first Stamp that differs from
// the trace's.
func TestZZReplay(t *testing.T) {
	path := os.Getenv("CCREPLAY")
	if path == "" {
		t.Skip("no CCREPLAY")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := NewCaptureClock(16000)
	at := func(ns int64) time.Time { return time.Unix(0, ns) }
	sc := bufio.NewScanner(f)
	i, bad := 0, 0
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "CCT ") {
			continue
		}
		var a, b, d int64
		switch fs := strings.Fields(line); fs[1] {
		case "Start":
			fmt.Sscan(fs[2], &a)
			c.Start(at(a))
		case "Started":
			fmt.Sscan(fs[2], &a)
			c.Started(at(a))
		case "Look":
			fmt.Sscan(fs[2], &a)
			fmt.Sscan(fs[3], &b)
			fmt.Sscan(fs[4], &d)
			c.Look(at(a), int(b), at(d))
		case "Took":
			fmt.Sscan(fs[2], &a)
			c.Took(int(a))
		case "Stamp":
			fmt.Sscan(fs[2], &a)
			got := c.Stamp().UnixNano()
			fmt.Printf("STAMP %d %d\n", i, got)
			if got != a && bad < 5 {
				bad++
				t.Errorf("stamp %d: %d, trace %d (%+dns)", i, got, a, got-a)
			}
			i++
		}
	}
}
