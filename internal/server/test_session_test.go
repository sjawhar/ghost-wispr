package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// resumeRig is the unit's API with its resumes counted: plain ones (Resume)
// and test spans (ResumeTestSession), which answers testErr.
type resumeRig struct {
	handler        http.Handler
	plain, testing int
	testErr        error
}

func newResumeRig(t *testing.T) *resumeRig {
	t.Helper()
	rig := &resumeRig{}
	store := &apiStoreStub{
		sessionsByDate: map[string][]storage.Session{},
		sessions:       map[string]storage.Session{},
		segments:       map[string][]transcribe.Segment{},
	}
	handler, err := Handler(testStaticFS(t), NewHub(), store, &ControlHooks{
		Resume: func() error {
			rig.plain++
			return nil
		},
		ResumeTestSession: func() error {
			rig.testing++
			return rig.testErr
		},
	}, "", nil)
	if err != nil {
		t.Fatalf("build handler: %v", err)
	}
	rig.handler = handler
	return rig
}

// resume sends POST target from remote, with X-Forwarded-For forwarded
// unless "", and returns the status.
func (rig *resumeRig) resume(target, remote, forwarded string) int {
	r := httptest.NewRequest(http.MethodPost, target, nil)
	r.RemoteAddr = remote
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	w := httptest.NewRecorder()
	rig.handler.ServeHTTP(w, r)
	return w.Code
}

// TestATestSpanStartsOnlyFromAProcessOnTheUnit fails if POST /api/resume
// with test_session=true from any caller but a process on the unit (a
// loopback connection with no X-Forwarded-For) reaches ResumeTestSession, or
// is answered anything but 403: a tailnet member through Serve, whose
// connection is the loopback too, and a tailnet device connecting directly.
// The unit admits both to the API (no table: the tailnet is admitted), so the
// 403 is the flag's own refusal; a plain resume from the same tailnet device
// is served, the control that the caller is admitted. It breaks if
// resumeTestSession decides by the connection's address alone, or not at all.
func TestATestSpanStartsOnlyFromAProcessOnTheUnit(t *testing.T) {
	const target = "/api/resume?test_session=true"
	for _, c := range []struct {
		name, remote, forwarded string
	}{
		{"a tailnet member through Serve", loopbackConn, tailnetAddr},
		{"a tailnet device connecting directly", tailnetAddr + ":52000", ""},
	} {
		rig := newResumeRig(t)
		if got := rig.resume(target, c.remote, c.forwarded); got != http.StatusForbidden {
			t.Errorf("%s: POST %s = %d, want 403", c.name, target, got)
		}
		if rig.testing != 0 || rig.plain != 0 {
			t.Errorf("%s: %d test and %d plain resumes ran, want none", c.name, rig.testing, rig.plain)
		}
	}

	rig := newResumeRig(t)
	if got := rig.resume("/api/resume", tailnetAddr+":52000", ""); got != http.StatusNoContent || rig.plain != 1 {
		t.Fatalf("control: a plain resume from a tailnet device = %d with %d resumes, want 204 and 1", got, rig.plain)
	}

	rig = newResumeRig(t)
	if got := rig.resume(target, loopbackConn, ""); got != http.StatusNoContent {
		t.Fatalf("a process on the unit: POST %s = %d, want 204", target, got)
	}
	if rig.testing != 1 || rig.plain != 0 {
		t.Fatalf("a process on the unit: %d test and %d plain resumes ran, want 1 test resume", rig.testing, rig.plain)
	}
}

// TestATestSpanRefusalsSayWhy fails if a test span asked with a value other
// than true, or while capture is not paused, or that the unit could not open,
// is answered as a resume that worked.
func TestATestSpanRefusalsSayWhy(t *testing.T) {
	rig := newResumeRig(t)
	if got := rig.resume("/api/resume?test_session=false", loopbackConn, ""); got != http.StatusBadRequest || rig.testing+rig.plain != 0 {
		t.Errorf("test_session=false = %d with %d resumes, want 400 and none", got, rig.testing+rig.plain)
	}
	rig = newResumeRig(t)
	rig.testErr = session.ErrCaptureNotPaused
	if got := rig.resume("/api/resume?test_session=true", loopbackConn, ""); got != http.StatusConflict {
		t.Errorf("test span while capture records = %d, want 409", got)
	}
	rig = newResumeRig(t)
	rig.testErr = fmt.Errorf("the resume did not open capture")
	if got := rig.resume("/api/resume?test_session=true", loopbackConn, ""); got != http.StatusInternalServerError {
		t.Errorf("test span the unit did not open = %d, want 500", got)
	}
}
