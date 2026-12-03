package server

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// voiceTaskView is one question the voice sent an agent as the session's
// page shows it: the issue, the agent that holds it, where the question
// stands, when it was asked and its answer spoken, and the agent's answer as
// written.
type voiceTaskView struct {
	ID            string     `json:"id"`
	IssueKey      string     `json:"issue_key"`
	Holder        string     `json:"holder"`
	State         string     `json:"state"`
	AskedAt       time.Time  `json:"asked_at"`
	SpokenAt      *time.Time `json:"spoken_at,omitempty"`
	AnswerWritten string     `json:"answer_written"`
}

// registerVoiceTasksRoute serves GET /api/sessions/{id}/voice-tasks: the
// questions the voice sent agents in the session and in the sessions merged
// into it, whose page it now is, oldest first.
func registerVoiceTasksRoute(mux routeMux, store SessionStore) {
	mux.HandleFunc("GET /api/sessions/{id}/voice-tasks", func(w http.ResponseWriter, r *http.Request) {
		sessions, ok := pageSessionIDs(w, r, store)
		if !ok {
			return
		}

		var tasks []storage.VoiceTask
		for _, id := range sessions {
			of, err := store.VoiceTasks(id)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list voice tasks: %v", err))
				return
			}
			tasks = append(tasks, of...)
		}
		slices.SortFunc(tasks, func(a, b storage.VoiceTask) int {
			return cmp.Or(a.AskedAt.Compare(b.AskedAt), cmp.Compare(a.ID, b.ID))
		})

		views := make([]voiceTaskView, 0, len(tasks))
		for i := range tasks {
			views = append(views, voiceTaskView{
				ID:            tasks[i].ID,
				IssueKey:      tasks[i].IssueKey,
				Holder:        tasks[i].Holder,
				State:         string(tasks[i].State),
				AskedAt:       tasks[i].AskedAt,
				SpokenAt:      tasks[i].SpokenAt,
				AnswerWritten: tasks[i].AnswerWritten,
			})
		}
		writeJSON(w, http.StatusOK, views)
	})
}
