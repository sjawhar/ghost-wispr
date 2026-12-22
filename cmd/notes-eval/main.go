// notes-eval is the quality check of Ghost Wispr's meeting notes: it scores
// the notes of a set of meetings against the lists their attendees wrote,
// with a model judge, and exits 0 only when every bar passes.
//
//	go run ./cmd/notes-eval --judge PROVIDER/MODEL --case NOTES=LIST [--case NOTES=LIST ...]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

// The exit status: every bar passed; a bar failed or the check is UNKNOWN;
// or the check could not start.
const (
	exitPass  = 0
	exitFail  = 1
	exitUsage = 2
)

const usage = `usage: notes-eval --judge PROVIDER/MODEL --case NOTES=LIST [--case NOTES=LIST ...] [--config FILE]
  Scores Ghost Wispr's notes of a set of meetings against the lists their attendees wrote, together.
  Each --case is one meeting, split at its first "=" (after the host when NOTES is a URL): NOTES
  is the notes, a URL read with GET, as Ghost Wispr's GET /api/meetings/{id} answers, or a file
  holding such a body or bare notes; LIST is the file of the list an attendee wrote,
  {"decisions": [{"text": ..., "status": ...}], "action_items": [{"text": ..., "owner": ...}]},
  each status one of decided, agreed direction, proposed, disputed, set aside and open, and an
  owner "" for an item nobody took. A list is refused for any other field, for a missing or null
  decisions or action_items ([] is none), and for no entry at all. Notes are refused when the
  meeting has none yet (null), or when they lack C2's decisions or action_items. A URL with a
  query or a fragment, one that does not parse, or one that answers with a redirect is refused,
  and no URL's password or query is printed. Cases that give the same notes, list or meeting, by
  any path or link, are refused. --judge is a model judge, a provider/model of the unit's config resolved
  as summarization.model is, built as ghost-wispr voice replay --judge builds its judge: at
  temperature 0 where its provider takes one; a model that refuses temperature 0 gives no
  verdict. It is given the words of one listed entry and one notes entry of the same meeting,
  and says whether they name the same decision, or the same deliverable: a listed decision
  against each notes decision and open question, a listed action item against each notes action
  item and open question. Owners and statuses are compared without it. Owners are the same name
  when they have the same words but for letter case and punctuation, or when one is the leading
  words (a first name) of the other, unless those words also begin another listed owner's full
  name in the meeting; a notes item that holds several listed action items must name the owner
  of each. An open question's status is open. Over every meeting, it reports and must meet:
  listed action items the notes hold at least 90 %, listed decisions at least 85 %, notes
  decisions, action items and open questions that match no listed one at most 10 %, matched
  notes action items and open questions that name the listed owner at least 90 %, and no matched
  decision whose status in the notes is stronger than the list allows (for agreed direction, not
  decided; for proposed, neither decided nor agreed direction; disputed, open and set aside
  kept). A measure with nothing to count, or a pair the judge gave no verdict on (one call ends
  after 5 minutes), makes the check UNKNOWN. It exits 0 when every bar passes, 1 when one fails
  or the check is UNKNOWN, and 2 when it cannot start.
`

// fetchTimeout bounds each GET of a meeting's notes.
const fetchTimeout = time.Minute

// connectFunc builds the judge's client on ref from cfg, and says how it
// asks; a test passes a fake.
type connectFunc func(cfg *config.Config, ref string) (llm.Client, string, error)

// connectJudge builds the judge as ghost-wispr voice replay --judge does.
func connectJudge(cfg *config.Config, ref string) (llm.Client, string, error) {
	return llm.NewJudge(cfg, providers.New(cfg, providers.Options{}), ref)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, connectJudge)
	stop()
	os.Exit(code)
}

// caseFlags are the --case values, in order.
type caseFlags []string

func (c *caseFlags) String() string { return strings.Join(*c, " ") }

func (c *caseFlags) Set(value string) error {
	*c = append(*c, value)
	return nil
}

// run is the check, with its judge's client from connect.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, connect connectFunc) int {
	flags := flag.NewFlagSet("notes-eval", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = io.WriteString(stderr, usage) }
	configPath := flags.String("config", config.PathFromEnvironment(), "")
	judgeRef := flags.String("judge", "", "")
	var cases caseFlags
	flags.Var(&cases, "case", "")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitPass
		}
		return exitUsage
	}
	switch {
	case flags.NArg() > 0:
		return complain(stderr, "unexpected argument %s", printable(flags.Arg(0)))
	case *judgeRef == "":
		return complain(stderr, "give --judge PROVIDER/MODEL")
	case len(cases) == 0:
		return complain(stderr, "give at least one --case NOTES=LIST")
	}
	client := &http.Client{Timeout: fetchTimeout}
	var meetings []meeting
	var seen []given
	for i, c := range cases {
		from, listPath, err := parseCase(c)
		if err != nil {
			return complain(stderr, "%v", err)
		}
		listed, err := readList(listPath)
		if err != nil {
			return complain(stderr, "%v", err)
		}
		notes, origin, err := readNotes(ctx, client, from)
		if err != nil {
			return complain(stderr, "%v", err)
		}
		gave := []given{givenSource("notes", from), givenSource("list", listPath)}
		if origin.meeting != "" {
			gave = append(gave, given{what: "meeting", name: origin.meeting})
		}
		for _, g := range gave {
			g.by = fmt.Sprintf("--case %d", i+1)
			for _, earlier := range seen {
				if g.same(earlier) {
					return complain(stderr, "%s and %s give the same %s, %s: each meeting is scored once, with its own list", g.by, earlier.by, g.what, printable(g.name))
				}
			}
			seen = append(seen, g)
		}
		meetings = append(meetings, meeting{from: from, list: listPath, origin: origin, listed: listed, notes: notes})
	}
	store, _, err := config.NewStoreWithEnv(*configPath, filepath.Join(filepath.Dir(*configPath), ".env"))
	if err != nil {
		return complain(stderr, "config: %v", err)
	}
	cfg := store.Get()
	model, asks, err := connect(&cfg, *judgeRef)
	if err != nil {
		return complain(stderr, "--judge %s: %v", *judgeRef, err)
	}
	r := score(ctx, &judge{client: model}, meetings)
	_, _ = fmt.Fprintf(stdout, "judge: %s, %s, asked each pair of a listed and a notes entry of one kind in one meeting\n%s", *judgeRef, asks, r.report())
	if r.passed() {
		return exitPass
	}
	return exitFail
}

func complain(w io.Writer, format string, args ...any) int {
	_, _ = fmt.Fprintf(w, "notes-eval: "+format+"\n", args...)
	return exitUsage
}

// given is a case's notes, list or meeting id, by the case that gave it.
// A file is known by the file itself, so that two paths or a link to it
// are one file.
type given struct {
	what, name, by string
	file           os.FileInfo
}

func givenSource(what, source string) given {
	g := given{what: what, name: source}
	if !isURL(source) {
		g.file, _ = os.Stat(source)
	}
	return g
}

func (g given) same(o given) bool {
	switch {
	case g.what != o.what:
		return false
	case g.file != nil && o.file != nil:
		return os.SameFile(g.file, o.file)
	}
	return g.file == nil && o.file == nil && g.name == o.name
}
