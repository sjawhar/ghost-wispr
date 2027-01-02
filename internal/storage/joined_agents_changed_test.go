package storage

import (
	"slices"
	"testing"
	"time"
)

// TestEachWriteAPageListsTellsThePagesThatListIt pins SetJoinedAgentsChanged:
// each write that changes what a page of agents lists tells the notification
// the page's session once it commits, and a write that changes no row, or a
// row no page lists, tells it nothing. The unit turns each notice into the
// /ws event joined_agents_updated, by which an open page reads its list
// again, so a write that tells nothing leaves an open page showing a join, a
// leave or a meeting end that is no longer true.
func TestEachWriteAPageListsTellsThePagesThatListIt(t *testing.T) {
	store := newTestSQLiteStore(t)
	var told []string
	store.SetJoinedAgentsChanged(func(sessionID string) { told = append(told, sessionID) })
	at := joinStarted
	step := func(what string, want []string, write func() error) {
		t.Helper()
		told = nil
		if err := write(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !slices.Equal(told, want) {
			t.Errorf("%s told the pages %q, want %q", what, told, want)
		}
	}
	ok := func(changed bool, err error) error {
		if err == nil && !changed {
			t.Fatal("the write changed no row, so the step tests nothing")
		}
		return err
	}
	none := func(changed bool, err error) error {
		if err == nil && changed {
			t.Fatal("the write changed a row, which the step says it cannot")
		}
		return err
	}

	// agent-1 joins meeting m1, is named, and leaves by its LEAVE.
	step("agent-1's join of m1", []string{"m1"}, func() error {
		return ok(store.AddJoinedAgent("agent-1", "", "m1", at, MessageOrder{}))
	})
	one := openJoin(t, store, "agent-1").ID
	step("a second JOIN of agent-1, which adds no row", nil, func() error {
		return none(store.AddJoinedAgent("agent-1", "", "m1", at, MessageOrder{}))
	})
	step("agent-1's title", []string{"m1"}, func() error { return store.SetJoinedAgentTitle(one, "Title of agent-1") })
	step("agent-1's same title again", nil, func() error { return store.SetJoinedAgentTitle(one, "Title of agent-1") })
	step("a title of no join", nil, func() error { return store.SetJoinedAgentTitle(one+1000, "nobody") })
	step("a flight, its landing, a check and a cleared flight", nil, func() error {
		flight := PointerFlight{SinceMs: 0, ToMs: 10, Lines: 1}
		if err := ok(store.StoreJoinedAgentFlight(one, "m1", flight)); err != nil {
			return err
		}
		if err := ok(store.LandJoinedAgentPointer(one, "m1", 0, 10)); err != nil {
			return err
		}
		if err := store.CheckJoinedAgent(one, "m1"); err != nil {
			return err
		}
		return store.ClearJoinedAgentFlight(one)
	})
	step("agent-1's LEAVE", []string{"m1"}, func() error {
		return ok(store.LeaveJoinedAgent("agent-1", at.Add(time.Minute), MessageOrder{}))
	})
	step("a LEAVE of agent-1 with no open join", nil, func() error {
		return none(store.LeaveJoinedAgent("agent-1", at.Add(time.Minute), MessageOrder{}))
	})

	// agent-2 waits for the next meeting, is bound to m2, and its join ends
	// with the meeting; ending it again changes nothing.
	step("agent-2's waiting join", nil, func() error {
		return ok(store.AddJoinedAgent("agent-2", "", "", at, MessageOrder{}))
	})
	two := openJoin(t, store, "agent-2").ID
	step("agent-2's binding to m2", []string{"m2"}, func() error { return ok(store.BindJoinedAgent(two, "m2")) })
	step("the end of agent-2's join with m2", []string{"m2"}, func() error {
		return store.EndJoinedAgent(two, at.Add(2*time.Minute), LeaveMeetingEnded, &OwedPointer{})
	})
	step("a second end of agent-2's join", nil, func() error {
		return store.EndJoinedAgent(two, at.Add(3*time.Minute), LeaveSessionGone, nil)
	})
	step("the owed pointer forgotten", nil, func() error { return store.ForgetOwedPointer(two) })

	// agent-3 is bound to m3, which began after it went away: the unbind
	// takes it off m3's page.
	step("agent-3's waiting join beside m1", nil, func() error {
		return ok(store.AddJoinedAgentBeside("agent-3", "", "m1", at, MessageOrder{}))
	})
	three := openJoin(t, store, "agent-3").ID
	step("agent-3's binding to m3", []string{"m3"}, func() error { return ok(store.BindJoinedAgent(three, "m3")) })
	step("agent-3's unbind from m3", []string{"m3"}, func() error {
		return ok(store.UnbindJoinedAgent(three, "m3", at.Add(time.Minute)))
	})
	step("a second unbind of agent-3", nil, func() error {
		return none(store.UnbindJoinedAgent(three, "m3", at.Add(time.Minute)))
	})

	// A merged meeting's joins are listed on the page of the meeting it was
	// merged into, so a write to one tells both pages.
	for _, id := range []string{"source", "target"} {
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET status = ?, merged_into = 'target' WHERE id = 'source'`, SessionMerged); err != nil {
		t.Fatal(err)
	}
	step("agent-4's join of the merged source", []string{"source", "target"}, func() error {
		return ok(store.AddJoinedAgent("agent-4", "", "source", at, MessageOrder{}))
	})
	step("agent-4's title", []string{"source", "target"}, func() error {
		return store.SetJoinedAgentTitle(openJoin(t, store, "agent-4").ID, "Title of agent-4")
	})
}
