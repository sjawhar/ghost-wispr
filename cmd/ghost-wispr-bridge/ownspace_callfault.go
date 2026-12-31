//go:build callfault

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	calendarapi "google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// The run's own Meet space (spec v16, "The test pool"; the sign-in contract).
// The test bridge makes a meeting space as the bot user, by domain-wide
// delegation for BRIDGE_DELEGATION_SCOPE (meetings.space.created), so the
// bot user is its organizer and the signed-in bots of the run enter it with
// no person's click; it keeps the space's name in the instance's Redis under
// the run's id, so a restart of the test bridge joins the same space; and at
// the end time it removes the space's members and ends its call. The Meet
// REST API v2 serves each method used here, spaces.members too (its
// discovery document, https://meet.googleapis.com/$discovery/rest?version=v2,
// revision 20261117, lists spaces.members create, delete, get, list, patch
// and batchUpdate).
const (
	meetAPIBase      = "https://meet.googleapis.com"
	instanceRedis    = "127.0.0.1:6379" // the pool's redis container
	testSpaceKey     = "ghost-wispr:test-space:"
	meetTimeout      = 15 * time.Second
	redisTimeout     = 5 * time.Second
	redisValueLimit  = 1024
	spaceEndRead     = 5 * time.Second  // between the reads of the space after endActiveConference
	spaceEndWait     = 60 * time.Second // the reads' bound, from the end call
	delegationPrefix = "https://www.googleapis.com/auth/"
)

// googleReach is where the test bridge's own space reaches: the metadata
// server that names the instance's account, the delegated sign-in's client
// options (Application Default Credentials when none), the Meet API's base
// URL, and the instance's Redis and how to dial it (nil: a net.Dialer's).
type googleReach struct {
	md        *metadata.Client
	signIn    []option.ClientOption
	meetBase  string
	redis     string
	redisDial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// errNoMetadataURL is every read of metadataAt's client when the bridge has
// no metadata URL.
var errNoMetadataURL = errors.New("metadata: no metadata URL")

// metadataAt gives a metadata client that reads the server at base, the
// bridge's MetadataURL, in place of the host the library picks
// (GCE_METADATA_HOST, else 169.254.169.254), as instanceID and the link's ID
// tokens do. With no base, each read fails.
func metadataAt(base string) *metadata.Client {
	u, err := url.Parse(base)
	if base == "" || err != nil || u.Host == "" {
		return metadata.NewClient(&http.Client{Transport: metadataHost{}})
	}
	return metadata.NewClient(&http.Client{Timeout: callLimit, Transport: metadataHost{scheme: u.Scheme, host: u.Host}})
}

// metadataHost sends each request to its host; with none, it fails it.
type metadataHost struct{ scheme, host string }

func (m metadataHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if m.host == "" {
		return nil, errNoMetadataURL
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = m.scheme, m.host, m.host
	return http.DefaultTransport.RoundTrip(r)
}

// probeDelegation asks once, as the bot user, for a token of the bridge's
// scope and of each calendar scope, and logs each answer: issued, or
// refused with the token endpoint's OAuth error code, else its HTTP status,
// else the failure's kind (network, timeout, ...). The test pool's
// delegation entry names meetings.space.created alone, so both calendar
// tokens are refused with unauthorized_client (spec v16, "The test pool's
// Meet reach"); c-signin reads this line of the first run.
func probeDelegation(ctx context.Context, g googleReach, scope, botUser string, log *slog.Logger) {
	parts := make([]string, 0, 3)
	for _, sc := range []string{scope, calendarapi.CalendarEventsScope, calendarapi.CalendarReadonlyScope} {
		parts = append(parts, scopeName(sc)+"="+tokenAnswer(ctx, g, sc, botUser))
	}
	log.Info("DELEGATION-SCOPE " + strings.Join(parts, " "))
}

// scopeName is a scope as a log line names it: its name under
// https://www.googleapis.com/auth/, or "invalid".
func scopeName(scope string) string {
	name := strings.TrimPrefix(scope, delegationPrefix)
	if name == "" || len(name) > 64 || strings.IndexFunc(name, func(r rune) bool { return (r < 'a' || r > 'z') && r != '.' && r != '_' }) >= 0 {
		return "invalid"
	}
	return name
}

// tokenAnswer asks for one token of scope as botUser: "issued", or
// "refused:" and why.
func tokenAnswer(ctx context.Context, g googleReach, scope, botUser string) string {
	ts, err := delegatedTokenSource(ctx, g.md, scope, botUser, g.signIn)
	if err == nil {
		_, err = ts.Token()
	}
	if err == nil {
		return "issued"
	}
	var se *signInError
	switch {
	case errors.As(err, &se) && se.code != "":
		return "refused:" + se.code
	case errors.As(err, &se):
		return "refused:" + strconv.Itoa(se.status)
	default:
		return "refused:" + errorReason(err)
	}
}

// ownSpace is the run's own Meet space, as the test bridge holds it.
type ownSpace struct {
	meet *meetClient
	name string // spaces/{space}
	uri  string // its meetingUri
	log  *slog.Logger
}

// openOwnSpace gives the run's own space: the one whose name the instance's
// Redis holds under the run's id, or else a new one, RESTRICTED, whose name
// it writes there and to which it adds each member. It logs the space's
// name, meeting URI, where it came from and its config as spaces.create or
// spaces.get returned it. A failure to sign in, to read Redis, to make or
// read the space, or to write a new space's name to Redis gives false and an
// OWN-SPACE-FAILED line: the run then makes no bot, and a new space gets no
// member, since a restart could not find it to remove them. A failed member
// is logged, and the run goes on.
func openOwnSpace(ctx context.Context, s *settings, spec *runSpec, g googleReach, log *slog.Logger) (*ownSpace, bool) {
	failed := func(step string, err error) (*ownSpace, bool) {
		log.Error("OWN-SPACE-FAILED step="+step, "error", errorClass(err))
		return nil, false
	}
	ts, err := delegatedTokenSource(ctx, g.md, s.DelegationScope, s.CalendarUser, g.signIn)
	if err != nil {
		return failed("token", err)
	}
	meet := newMeetClient(g.meetBase, ts)
	redis := redisStore{addr: g.redis, dial: g.redisDial}
	key := testSpaceKey + spec.RunID
	name, found, err := redis.get(ctx, key)
	if err != nil {
		return failed("redis_read", err)
	}
	var sp meetSpace
	source := "redis"
	if found {
		if sp, err = meet.space(ctx, name); err != nil {
			return failed("get", err)
		}
	} else {
		source = "created"
		if sp, err = meet.createSpace(ctx); err != nil {
			return failed("create", err)
		}
	}
	log.Info("OWN-SPACE name=" + sp.Name + " meeting_uri=" + sp.MeetingURI + " source=" + source + " config=" + sp.config())
	if !found {
		if err := redis.set(ctx, key, sp.Name); err != nil {
			return failed("redis_write", err)
		}
		for i, email := range spec.Members {
			m, err := meet.addMember(ctx, sp.Name, email)
			if err != nil {
				log.Warn("OWN-SPACE-MEMBER-FAILED n="+strconv.Itoa(i+1), "error", errorClass(err))
				continue
			}
			log.Info("OWN-SPACE-MEMBER-ADDED name=" + m.Name)
		}
	}
	return &ownSpace{meet: meet, name: sp.Name, uri: sp.MeetingURI, log: log}, true
}

// endAt waits for the end time, then lists the space's members, deletes
// each, lists them again, ends the space's call, and reads the space at once
// and 5 s after each read returned, until it holds no active conference:
// "cleared", or UNKNOWN 60 s after the end call. The 60 s run on the clock
// from the end call, and bound each read by what is left of them, so a slow
// read, or one with no answer, moves neither the last read nor the UNKNOWN. A
// member not deleted keeps entering the space without knocking, and the list
// after names it.
func (o *ownSpace) endAt(ctx context.Context, clk clock, end time.Time) {
	if !sleepUntil(ctx, clk, end) {
		return
	}
	for _, name := range o.logMembers(ctx, "before") {
		if err := o.meet.deleteMember(ctx, name); err != nil {
			o.log.Warn("OWN-SPACE-MEMBER-DELETE-FAILED name="+name, "error", errorClass(err))
		}
	}
	o.logMembers(ctx, "after")
	if err := o.meet.endConference(ctx, o.name); err != nil {
		o.log.Warn("OWN-SPACE-END-FAILED", "error", errorClass(err))
	}
	ended := clk.Now()
	deadline := ended.Add(spaceEndWait)
	for read, at := 1, ended; at.Before(deadline); read++ {
		if !sleepUntil(ctx, clk, at) {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, deadline.Sub(clk.Now()))
		sp, err := o.meet.space(rctx, o.name)
		cancel()
		switch {
		case err != nil:
			o.log.Warn(fmt.Sprintf("OWN-SPACE-END read=%d active_conference=unread", read), "error", errorClass(err))
		case !sp.active():
			o.log.Info(fmt.Sprintf("OWN-SPACE-END read=%d active_conference=none", read))
			o.log.Info("OWN-SPACE-END cleared")
			return
		default:
			o.log.Info(fmt.Sprintf("OWN-SPACE-END read=%d active_conference=present", read))
		}
		at = clk.Now().Add(spaceEndRead)
	}
	if !sleepUntil(ctx, clk, deadline) {
		return
	}
	o.log.Warn("OWN-SPACE-END UNKNOWN active_conference after 60s")
}

// sleepUntil waits on clk until t, at once when t has passed; false when
// ctx ends first.
func sleepUntil(ctx context.Context, clk clock, t time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-clk.Until(t):
		return true
	}
}

// logMembers logs the space's members by their resource names, when (before
// or after their deletion), and gives the names; none when the list fails.
func (o *ownSpace) logMembers(ctx context.Context, when string) []string {
	names, err := o.meet.members(ctx, o.name)
	if err != nil {
		o.log.Warn("OWN-SPACE-MEMBERS-FAILED when="+when, "error", errorClass(err))
		return nil
	}
	o.log.Info(fmt.Sprintf("OWN-SPACE-MEMBERS when=%s count=%d names=%s", when, len(names), strings.Join(names, ",")))
	return names
}

// meetSpace is a meeting space as the Meet REST API v2 writes it
// (https://developers.google.com/workspace/meet/api/reference/rest/v2/spaces).
type meetSpace struct {
	Name             string          `json:"name"`
	MeetingURI       string          `json:"meetingUri"`
	Config           json.RawMessage `json:"config"`
	ActiveConference json.RawMessage `json:"activeConference"`
}

// config is the space's config compact, for the OWN-SPACE line: Meet's
// settings of the space, enums alone.
func (sp *meetSpace) config() string {
	var b bytes.Buffer
	if json.Compact(&b, sp.Config) != nil {
		return "none"
	}
	return b.String()
}

// active tells whether the space holds an active conference, a call.
func (sp *meetSpace) active() bool {
	a := bytes.TrimSpace(sp.ActiveConference)
	return len(a) > 0 && !bytes.Equal(a, []byte("null")) && !bytes.Equal(a, []byte("{}"))
}

// meetMember is a member of a space
// (https://developers.google.com/workspace/meet/api/reference/rest/v2/spaces.members).
type meetMember struct {
	Name string `json:"name"`
}

// errMeetMalformed is an answer of the Meet API, or a name in Redis, that is
// not the shape this client takes.
var errMeetMalformed = errors.New("meet: a space or member of another shape")

// meetClient calls the Meet REST API v2 with the bot user's delegated token.
type meetClient struct {
	base string // ".../v2/"
	http *http.Client
}

func newMeetClient(base string, ts oauth2.TokenSource) *meetClient {
	return &meetClient{
		base: strings.TrimRight(base, "/") + "/v2/",
		http: &http.Client{Timeout: meetTimeout, Transport: &oauth2.Transport{Source: ts}},
	}
}

// call sends one request to path below /v2/ with in as its JSON body (nil:
// none), and decodes a 2xx answer into out (nil: none). Another answer is a
// *googleapi.Error, which errorClass names by its status.
func (c *meetClient) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := googleapi.CheckResponse(resp); err != nil {
		return err
	}
	limited := io.LimitReader(resp.Body, 1<<20)
	if out == nil {
		_, _ = io.Copy(io.Discard, limited)
		return nil
	}
	return json.NewDecoder(limited).Decode(out)
}

// createSpace makes a space with access RESTRICTED and no other setting:
// "Only invitees can join without knocking" (AccessType); setting automatic
// artifacts needs meetings.space.settings, which the delegation does not
// hold (spec v16).
func (c *meetClient) createSpace(ctx context.Context) (meetSpace, error) {
	var sp meetSpace
	in := map[string]any{"config": map[string]string{"accessType": "RESTRICTED"}}
	if err := c.call(ctx, http.MethodPost, "spaces", in, &sp); err != nil {
		return meetSpace{}, err
	}
	if err := sp.check(); err != nil {
		return meetSpace{}, err
	}
	return sp, nil
}

// space reads the space of name (spaces.get).
func (c *meetClient) space(ctx context.Context, name string) (meetSpace, error) {
	if !isSpaceName(name) {
		return meetSpace{}, errMeetMalformed
	}
	var sp meetSpace
	if err := c.call(ctx, http.MethodGet, name, nil, &sp); err != nil {
		return meetSpace{}, err
	}
	if err := sp.check(); err != nil {
		return meetSpace{}, err
	}
	return sp, nil
}

// check refuses a space whose name or meeting URI is not Meet's.
func (sp *meetSpace) check() error {
	if !isSpaceName(sp.Name) || !isMeetLink(sp.MeetingURI) {
		return errMeetMalformed
	}
	return nil
}

// endConference ends the space's call, if it has one
// (spaces.endActiveConference).
func (c *meetClient) endConference(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodPost, name+":endActiveConference", nil, nil)
}

// addMember makes email a member of the space, which joins it without
// knocking (spaces.members.create, the email alone).
func (c *meetClient) addMember(ctx context.Context, space, email string) (meetMember, error) {
	var m meetMember
	if err := c.call(ctx, http.MethodPost, space+"/members", map[string]string{"email": email}, &m); err != nil {
		return meetMember{}, err
	}
	if !isMemberName(m.Name) {
		return meetMember{}, errMeetMalformed
	}
	return m, nil
}

// members gives the resource names of the space's members, every page
// (spaces.members.list).
func (c *meetClient) members(ctx context.Context, space string) ([]string, error) {
	var names []string
	token := ""
	for {
		path := space + "/members"
		if token != "" {
			path += "?pageToken=" + url.QueryEscape(token)
		}
		var page struct {
			Members       []meetMember `json:"members"`
			NextPageToken string       `json:"nextPageToken"`
		}
		if err := c.call(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Members {
			if !isMemberName(m.Name) {
				return nil, errMeetMalformed
			}
			names = append(names, m.Name)
		}
		if page.NextPageToken == "" || page.NextPageToken == token {
			return names, nil
		}
		token = page.NextPageToken
	}
}

// deleteMember deletes the member of name (spaces.members.delete).
func (c *meetClient) deleteMember(ctx context.Context, name string) error {
	if !isMemberName(name) {
		return errMeetMalformed
	}
	return c.call(ctx, http.MethodDelete, name, nil, nil)
}

// isSpaceName reports whether s is spaces/{space}, Meet's server-made id.
func isSpaceName(s string) bool {
	id, ok := strings.CutPrefix(s, "spaces/")
	return ok && isMeetID(id)
}

// isMemberName reports whether s is spaces/{space}/members/{member}.
func isMemberName(s string) bool {
	space, member, ok := strings.Cut(s, "/members/")
	return ok && isSpaceName(space) && isMeetID(member)
}

// isMeetID reports whether s is an id of Meet's: letters, digits, - and _,
// at most 128 (spaces#Space, name).
func isMeetID(s string) bool {
	return s != "" && len(s) <= 128 && strings.IndexFunc(s, notIDRune) < 0
}

// redisStore is the instance's Redis, spoken to in RESP (the Redis
// serialization protocol, https://redis.io/docs/latest/develop/reference/protocol-spec/),
// one connection a command.
type redisStore struct {
	addr string
	dial func(ctx context.Context, network, addr string) (net.Conn, error) // nil: a net.Dialer's
}

// errRedisAnswer is a Redis answer other than the one asked for: an error
// reply, whose text is not logged, or another shape.
var errRedisAnswer = errors.New("redis: unexpected answer")

// get gives the value of key, and false when Redis has none.
func (r redisStore) get(ctx context.Context, key string) (string, bool, error) {
	return r.do(ctx, "GET", key)
}

// set writes value to key.
func (r redisStore) set(ctx context.Context, key, value string) error {
	v, ok, err := r.do(ctx, "SET", key, value)
	if err == nil && (!ok || v != "OK") {
		err = errRedisAnswer
	}
	return err
}

// do sends one command, and gives its simple or bulk string answer, false
// for a null bulk string.
func (r redisStore) do(ctx context.Context, args ...string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	dial := r.dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, err := dial(ctx, "tcp", r.addr)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	cmd := fmt.Appendf(nil, "*%d\r\n", len(args))
	for _, a := range args {
		cmd = fmt.Appendf(cmd, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := conn.Write(cmd); err != nil {
		return "", false, err
	}
	rd := bufio.NewReader(conn)
	line, err := rd.ReadString('\n')
	if err != nil {
		return "", false, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	switch {
	case strings.HasPrefix(line, "+"):
		return line[1:], true, nil
	case strings.HasPrefix(line, "$"):
		n, err := strconv.Atoi(line[1:])
		if err != nil || n > redisValueLimit {
			return "", false, errRedisAnswer
		}
		if n < 0 {
			return "", false, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(rd, buf); err != nil {
			return "", false, err
		}
		return string(buf[:n]), true, nil
	default:
		return "", false, errRedisAnswer
	}
}
