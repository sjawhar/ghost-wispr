package phone

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// TestEachGitHubRequestTakesTheTokenAnew fails if a request goes out with a
// token read earlier, or with none.
func TestEachGitHubRequestTakesTheTokenAnew(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("one line"))
	}))
	t.Cleanup(srv.Close)
	token, tokenErr := "first\n", error(nil)
	g := NewGitHub(srv.URL, func() (string, error) { return token, tokenErr }, nil, srv.Client())
	read := func() error {
		_, err := g.File(t.Context(), "owner/name", "README.md", "", 100)
		return err
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	token = "second"
	if err := read(); err != nil {
		t.Fatal(err)
	}
	token = " "
	if err := read(); err == nil || !strings.Contains(err.Error(), "no GitHub token") {
		t.Errorf("with an empty token: %v, want it refused", err)
	}
	tokenErr = errors.New("no such file")
	if err := read(); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("with no token: %v, want the reason", err)
	}
	if want := []string{"Bearer first", "Bearer second"}; !slices.Equal(got, want) {
		t.Errorf("GitHub got %q, want %q", got, want)
	}
}
