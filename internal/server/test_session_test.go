package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// resumeRig is the unit's API with its resumes counted: plain ones (Resume)
// and test spans (ResumeTestSession), which answers testErr, with the call
// delay of each test span in delays.
type resumeRig struct {
	handler        http.Handler
	plain, testing int
	delays         []time.Duration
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
		ResumeTestSession: func(callDelay time.Duration) error {
			rig.testing++
			rig.delays = append(rig.delays, callDelay)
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

// TestATestSpansCallDelayIsTakenOnlyWithATestSpan fails unless
// test_call_delay, a whole number of seconds from 1 to 600, reaches
// ResumeTestSession as that delay, a test span that names none gets 0, and
// every other value, or the delay on a resume that is no test span, is
// refused 400 with no resume at all: no resume a person makes may hold the
// voice's calls. It breaks if the route drops the delay, reads it in another
// unit, takes it on a plain resume, or checks its bound after a conversion
// that wraps a huge number into the range.
func TestATestSpansCallDelayIsTakenOnlyWithATestSpan(t *testing.T) {
	for _, c := range []struct {
		target string
		want   time.Duration
	}{
		{"/api/resume?test_session=true", 0},
		{"/api/resume?test_session=true&test_call_delay=1", time.Second},
		{"/api/resume?test_session=true&test_call_delay=120", 120 * time.Second},
		{"/api/resume?test_call_delay=600&test_session=true", 600 * time.Second},
	} {
		rig := newResumeRig(t)
		if got := rig.resume(c.target, loopbackConn, ""); got != http.StatusNoContent {
			t.Errorf("POST %s = %d, want 204", c.target, got)
		}
		if !slices.Equal(rig.delays, []time.Duration{c.want}) || rig.plain != 0 {
			t.Errorf("POST %s: test spans with delays %v and %d plain resumes, want one test span with %v", c.target, rig.delays, rig.plain, c.want)
		}
	}
	for _, target := range []string{
		"/api/resume?test_call_delay=120",
		"/api/resume?test_session=true&test_call_delay=0",
		"/api/resume?test_session=true&test_call_delay=601",
		"/api/resume?test_session=true&test_call_delay=-5",
		"/api/resume?test_session=true&test_call_delay=1.5",
		"/api/resume?test_session=true&test_call_delay=2m",
		"/api/resume?test_session=true&test_call_delay=",
		"/api/resume?test_session=true&test_call_delay=%2B120",
		"/api/resume?test_session=true&test_call_delay=36028797018964088",
		"/api/resume?test_session=true&test_call_delay=36028797018963968",
		"/api/resume?test_session=true&test_call_delay=18446744073709551736",
		"/api/resume?test_session=true&test_call_delay=30&test_call_delay=30",
		"/api/resume?test_session=false&test_call_delay=30",
	} {
		rig := newResumeRig(t)
		if got := rig.resume(target, loopbackConn, ""); got != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", target, got)
		}
		if rig.testing+rig.plain != 0 {
			t.Errorf("POST %s: %d test and %d plain resumes ran, want none", target, rig.testing, rig.plain)
		}
	}
}
