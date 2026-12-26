package server

import "net/http"

// registerJoinedAgentsRoute serves GET /api/sessions/{id}/joined-agents: the
// agents that listen or listened to the session and to the sessions merged
// into it, whose page it now is, each with its Envoy session title and the
// times it joined and left. A merged source keeps its own joins, so leaving
// it out would list its agents on no page at all.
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
		writeJSON(w, http.StatusOK, agents)
	})
}
