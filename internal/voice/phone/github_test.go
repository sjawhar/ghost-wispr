package phone

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestEachGitHubRequestTakesItsAccountsToken fails if a request goes out
// with another account's token, one read earlier, or none, or if the
// refusal holds a token.
func TestEachGitHubRequestTakesItsAccountsToken(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path[:len("/repos/one")]+" "+r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("one line"))
	}))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "tokens.json")
	g := NewGitHub(srv.URL, TokenFile(path), nil, srv.Client())
	read := func(file, repo, refusal string) {
		t.Helper()
		if file != "" {
			if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := g.File(t.Context(), repo, "README.md", "", 100)
		switch {
		case refusal == "" && err != nil:
			t.Errorf("%s with %s: %v", repo, file, err)
		case refusal != "" && (err == nil || !strings.Contains(err.Error(), refusal) || strings.Contains(err.Error(), "secret")):
			t.Errorf("%s with %s: %v, want %q and no token", repo, file, err, refusal)
		}
	}
	read("", "one/name", "no GitHub token for the account one")
	read(`{"one":"secret-1\n","Two":"secret-2"}`, "one/name", "")
	read("", "two/name", "")
	read(`{"one":"secret-3","two":" "}`, "one/name", "")
	read("", "two/name", "for the account two: it is empty")
	read("", "six/name", "for the account six: the token file has none")
	read(`secret-4`, "one/name", "not a JSON object")
	if want := []string{"/repos/one Bearer secret-1", "/repos/two Bearer secret-2", "/repos/one Bearer secret-3"}; !slices.Equal(got, want) {
		t.Errorf("GitHub got %q, want %q", got, want)
	}
}
