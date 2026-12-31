package phone

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The sessions that wrote the made-up asks of consentStandIn.
const (
	exporterSession = "0000aaaa-1111-2222-3333-444455556666"
	paletteSession  = "0000bbbb-1111-2222-3333-444455556666"
)

// consentStandIn is a stand-in Dispatch whose asks have issue titles, all
// made up: two questions that share the word "billing", each by its own
// session (refs a1 and a2), and an approval of two documents (a3).
func consentStandIn() *standIn {
	return &standIn{asks: []Ask{
		{ID: "ask-exporter", IssueKey: "BILL-7", Issue: &IssueRef{Key: "BILL-7", Title: "Rollout of the billing exporter"}, Kind: "question",
			Question: "Ship the billing exporter this week, or wait for the audit?", WaitingOn: "human", State: "open",
			EditedAt: new("2026-12-30T10:00:00Z"), Author: &Author{Kind: "session", ID: exporterSession},
			Options: []Option{{ID: "o1", Label: "Ship it this week"}, {ID: "o2", Label: "Wait for the audit"}}},
		{ID: "ask-palette", IssueKey: "BILL-9", Issue: &IssueRef{Key: "BILL-9", Title: "Billing dashboard theme"}, Kind: "question",
			Question: "Use the blue or the green palette on the billing dashboard?", WaitingOn: "human", State: "open",
			EditedAt: new("2026-12-30T11:00:00Z"), Author: &Author{Kind: "session", ID: paletteSession},
			Options: []Option{{ID: "o3", Label: "Blue"}, {ID: "o4", Label: "Green"}}},
		{ID: "ask-checklist", IssueKey: "APP-3", Issue: &IssueRef{Key: "APP-3", Title: "Release checklist for the mobile app"}, Kind: "approval",
			Question: "Approve the release checklist and its rollback plan?", WaitingOn: "human", State: "open",
			EditedAt: new("2026-12-30T09:00:00Z"),
			Approval: &Approval{ArtifactID: "doc-checklist", Name: "checklist.md", Version: 4, RequestedVersion: 4, Approved: &ApprovedVersion{Version: 3},
				Documents: []ApprovalDoc{
					{ArtifactID: "doc-checklist", Name: "checklist.md", Version: 4, RequestedVersion: 4},
					{ArtifactID: "doc-rollback", Name: "rollback.md", Version: 2, RequestedVersion: 2},
				}}},
	}}
}

// versionStandIn is a standIn that also serves documents' versions: texts
// by "artifact/version". A version it does not hold is 404.
type versionStandIn struct {
	*standIn
	texts map[string]string
}

func (v *versionStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/") {
		doc, version, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v1/artifacts/"), "/versions/")
		text, ok := v.texts[doc+"/"+version]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"markdown": text})
		return
	}
	v.standIn.ServeHTTP(w, r)
}

// consentFunctions is the functions on Dispatch h, the queue's wait 5 s.
func consentFunctions(t *testing.T, h http.Handler) *Functions {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 5 * time.Second, Outcomes: testOutcomes(), Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// TestReadAskTellsWhatChangedInEachDocument fails if read_ask tells what
// changed in the primary document alone, or leaves out that what changed
// in a document cannot be told (the finding on 08400d3). The control: the
// primary document's change since the version Sami approved is told.
func TestReadAskTellsWhatChangedInEachDocument(t *testing.T) {
	v := &versionStandIn{standIn: consentStandIn(), texts: map[string]string{
		"doc-checklist/3": "# Checklist\n\nRun the smoke test.\n",
		"doc-checklist/4": "# Checklist\n\nRun the smoke test.\nPage the on-call lead before the rollout.\n",
		// rollback.md version 1 cannot be read: what changed in it is unknown.
		"doc-rollback/2": "# Rollback\n\nTurn the flag off.\n",
	}}
	f := consentFunctions(t, v)
	run(t, f, "c1", "inbox", `{}`)
	r := run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	var out struct {
		Approval struct {
			Say       string `json:"say"`
			Documents []struct {
				Name        string `json:"name"`
				Version     int    `json:"version"`
				Changes     string `json:"changes"`
				Unavailable string `json:"changes_unavailable"`
			} `json:"documents"`
		} `json:"approval"`
	}
	if err := json.Unmarshal([]byte(r.Output), &out); err != nil {
		t.Fatalf("read_ask = %+v: %v", r, err)
	}
	docs := out.Approval.Documents
	if len(docs) != 2 {
		t.Fatalf("read_ask names %d documents, want 2: %s", len(docs), r.Output)
	}
	if docs[0].Version != 4 || !strings.Contains(docs[0].Changes, "Page the on-call lead") || docs[0].Unavailable != "" {
		t.Errorf("control: checklist.md = %+v; want version 4 and the line it added", docs[0])
	}
	if docs[1].Version != 2 || docs[1].Changes != "" || docs[1].Unavailable == "" {
		t.Errorf("rollback.md = %+v; want version 2, and that what changed cannot be told", docs[1])
	}
	if !strings.Contains(out.Approval.Say, "changes_unavailable") {
		t.Errorf("read_ask tells the voice %q; want it to say when what changed cannot be told", out.Approval.Say)
	}
}
