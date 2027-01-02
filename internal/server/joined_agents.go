package server

import (
	"fmt"
	"net/http"
	"slices"
)

// registerJoinedAgentsRoute serves GET /api/sessions/{id}/joined-agents: the
// agents that listen or listened to the session and to the sessions merged
// into it, whose page it now is, each with its Envoy session title and the
// times it joined and left. A merged source keeps its own joins, so leaving
// it out would list its agents on no page at all.
//
// A page's agents come in the order they joined, across its sessions, as its
// exchanges come in the order they happened (voiceExchanges): a reader of a
// merged meeting reads one meeting, not one list for each session merged
// into it. Two joins of one instant keep the order the page's sessions give
// them: the page's own session first, then each session merged into it.
func registerJoinedAgentsRoute(mux routeMux, store SessionStore, controls *ControlHooks) {
	mux.HandleFunc("GET /api/sessions/{id}/joined-agents", func(w http.ResponseWriter, r *http.Request) {
		sessions, ok := pageSessionIDs(w, r, store)
		if !ok {
			return
		}
		agents := []JoinedAgent{}
		if controls.JoinedAgents == nil {
			// A page with no hook lists nobody, which reads as a meeting
			// nobody listened to; the unit always sets the hook, so no hook
			// is a fault, as a read the store could not make is.
			writeJSONError(w, http.StatusInternalServerError, "list the agents of the meeting: this unit keeps no roster of the agents that joined")
			return
		}
		for _, id := range sessions {
			of, err := controls.JoinedAgents(r.Context(), id)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list the agents of the meeting: %v", err))
				return
			}
			agents = append(agents, of...)
		}
		slices.SortStableFunc(agents, func(a, b JoinedAgent) int {
			return a.JoinedAt.Compare(b.JoinedAt)
		})
		writeJSON(w, http.StatusOK, agents)
	})
}
