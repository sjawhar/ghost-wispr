package server

import (
	"cmp"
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
// into it.
func registerJoinedAgentsRoute(mux routeMux, store SessionStore, controls *ControlHooks) {
	mux.HandleFunc("GET /api/sessions/{id}/joined-agents", func(w http.ResponseWriter, r *http.Request) {
		sessions, ok := pageSessionIDs(w, r, store)
		if !ok {
			return
		}
		agents := []JoinedAgent{}
		if controls.JoinedAgents != nil {
			for _, id := range sessions {
				agents = append(agents, controls.JoinedAgents(id)...)
			}
		}
		slices.SortStableFunc(agents, func(a, b JoinedAgent) int {
			return cmp.Or(a.JoinedAt.Compare(b.JoinedAt), cmp.Compare(a.Agent, b.Agent))
		})
		writeJSON(w, http.StatusOK, agents)
	})
}
