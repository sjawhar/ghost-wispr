package contracts

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const (
	dispatchHiddenSessionJSON = `"` + DispatchHiddenWorkflowActorID + `"`
	dispatchHiddenActorJSON   = `{"kind":"system","id":` + dispatchHiddenSessionJSON + `}`
)

var errDispatchActorJSON = errors.New("redact session actors: the text is not JSON")

var (
	sessionMember = []byte(`"session"`)
	daemonText    = []byte(`"` + LegionDaemonSessionPrefix)
)

// MayNameDispatchSession reports whether JSON text needs to be read for a session actor or for the id of a Legion daemon. Escaped
// text needs a read because its key or value can spell the same words without their usual bytes.
func MayNameDispatchSession(encoded []byte) bool {
	return bytes.Contains(encoded, sessionMember) || bytes.Contains(encoded, daemonText) || bytes.IndexByte(encoded, '\\') >= 0
}

type agentForm int

const (
	wholeActor agentForm = iota
	personThroughAgent
	actAlone
	bareSession
	repeatedSession
	authorList
)

type textSpan struct{ start, end int }

type heldAgent struct{ index, position int }

type namedAgent struct {
	textSpan
	form   agentForm
	agent  DispatchWorkflowActor
	unread bool
	placed bool
	unseen bool
	holds  []heldAgent
}

type openText struct {
	start              int
	list               bool
	member, name       []byte
	kind, session, act textSpan
	placed, actPlaced  bool
	position           int
	agents             []heldAgent
}

func (open *openText) isMember(name string) bool {
	return open.member != nil && jsonStringIs(open.member, name)
}

// DispatchAgents are the places at which a JSON text names an agent, at any depth: a session
// actor, the act of an agent for a person or for the user of an answer, the bare session of a
// definition's agent or of the token an answer went through, and an object's member session that
// repeats an actor it holds. They are also the strings that are the id of a project's Legion daemon and no more.
type DispatchAgents struct {
	encoded []byte
	found   []namedAgent
	daemons []textSpan
}

// FindDispatchAgents reads encoded once, so that one question can judge every agent it names.
func FindDispatchAgents(encoded []byte) (DispatchAgents, error) {
	agents := DispatchAgents{encoded: encoded}
	if !MayNameDispatchSession(encoded) {
		return agents, nil
	}
	if !json.Valid(encoded) {
		return DispatchAgents{}, errDispatchActorJSON
	}
	var open []openText
	for at := 0; at < len(encoded); {
		switch encoded[at] {
		case '{', '[':
			text := openText{start: at, list: encoded[at] == '['}
			if len(open) > 0 {
				text.member = open[len(open)-1].name
			}
			open = append(open, text)
			at++
		case '}', ']':
			at++
			closed := open[len(open)-1]
			open = open[:len(open)-1]
			var parent *openText
			if len(open) > 0 {
				parent = &open[len(open)-1]
			}
			if closed.list {
				agents.closeList(closed, at, parent)
			} else {
				agents.closeObject(closed, at, parent)
			}
		case ',':
			if within := &open[len(open)-1]; within.list {
				within.position++
			}
			at++
		case '"':
			end := jsonStringEnd(encoded, at)
			agents.addDaemon(textSpan{at, end})
			if len(open) > 0 && !open[len(open)-1].list {
				end = open[len(open)-1].readMember(encoded, at, end)
			}
			at = end
		default:
			at++
		}
	}
	return agents, nil
}

func (open *openText) readMember(encoded []byte, at, end int) int {
	value := encoded[end:]
	if !bytes.HasPrefix(bytes.TrimLeft(value, " \t\r\n"), []byte(":")) {
		return end
	}
	open.name = encoded[at:end]
	var text *textSpan
	switch {
	case bytes.Equal(open.name, sessionMember), jsonStringIs(open.name, "session"):
		text = &open.session
	case jsonStringIs(open.name, "kind"):
		text = &open.kind
	default:
		open.placed = open.placed || open.placesAgent()
		return end
	}
	*text = textSpan{}
	if start, stop, found := jsonTextAfter(encoded, end); found {
		*text = textSpan{start, stop}
		return stop
	}
	return end
}

var (
	actorPlaces = []string{"origin", "project"}
	actPlaces   = []string{"origin", "session_title", "title", "cwd", "directory", "token_id", "token_name", "scopes"}
)

func (open *openText) placesAgent() bool {
	places := actorPlaces
	if open.isMember("act") {
		places = actPlaces
	}
	return slices.ContainsFunc(places, func(place string) bool { return jsonStringIs(open.name, place) })
}

// NamedAgent is the agent that an actor names, by the rule that reads it from the actor's text: a
// session names itself, and a person names the agent through which they acted.
func (actor DispatchWorkflowActor) NamedAgent() (DispatchWorkflowActor, bool) {
	switch {
	case actor.Kind == "session":
		return actor, true
	case actor.Kind == "user" && actor.ActingSession != "":
		return DispatchWorkflowActor{Kind: "session", ID: actor.ActingSession, Alone: true}, true
	}
	return DispatchWorkflowActor{}, false
}

func (a *DispatchAgents) add(named namedAgent, parent *openText) {
	if parent != nil {
		parent.agents = append(parent.agents, heldAgent{index: len(a.found), position: parent.position})
	}
	a.found = append(a.found, named)
}

func (a *DispatchAgents) addDaemon(span textSpan) {
	if bytes.HasPrefix(a.encoded[span.start:span.end], daemonText) && IsLegionDaemonSession(a.text(span)) {
		a.daemons = append(a.daemons, span)
	}
}

func (a *DispatchAgents) text(span textSpan) string {
	var text string
	if span.end != 0 {
		_ = json.Unmarshal(a.encoded[span.start:span.end], &text)
	}
	return text
}

func (a *DispatchAgents) closeObject(closed openText, end int, parent *openText) {
	object, session := textSpan{closed.start, end}, a.text(closed.session)
	a.addDaemon(closed.session)
	if closed.session.end != 0 && len(closed.agents) > 0 {
		a.found = append(a.found, namedAgent{
			textSpan: closed.session, form: repeatedSession, agent: DispatchWorkflowActor{ID: session}, holds: closed.agents,
		})
	}
	kind := a.text(closed.kind)
	switch {
	case kind == "session":
		actor, err := decodeDispatchActor(a.encoded[closed.start:end])
		a.add(namedAgent{textSpan: object, form: wholeActor, agent: actor, unread: err != nil, placed: closed.placed || closed.actPlaced}, parent)
		if closed.act.end != 0 && actor.ActingSession != "" && actor.ActingSession != actor.ID {
			a.found = append(a.found, namedAgent{
				textSpan: closed.act, form: actAlone, agent: DispatchWorkflowActor{Kind: "session", ID: actor.ActingSession, Alone: true},
				placed: closed.actPlaced,
			})
		}
	case closed.act.end != 0:
		var person struct {
			Act struct{ Session string } `json:"act"`
		}
		err := json.Unmarshal(a.encoded[closed.start:end], &person)
		named := namedAgent{textSpan: closed.act, form: actAlone, agent: DispatchWorkflowActor{Kind: "session", ID: person.Act.Session, Alone: true}, unread: err != nil, placed: closed.actPlaced}
		if kind == "user" {
			named.textSpan, named.form, named.placed = object, personThroughAgent, closed.placed || closed.actPlaced
		}
		a.add(named, parent)
	case session == "":
	case parent != nil && closed.isMember("act"):
		parent.act, parent.actPlaced = object, closed.placed
	case closed.isMember("through_token"), closed.isMember("agent"):
		a.add(namedAgent{textSpan: closed.session, form: bareSession, agent: DispatchWorkflowActor{Kind: "session", ID: session, Alone: true}}, nil)
	}
}

func (a *DispatchAgents) closeList(closed openText, end int, parent *openText) {
	if len(closed.agents) == 0 {
		return
	}
	if parent != nil {
		for _, held := range closed.agents {
			parent.agents = append(parent.agents, heldAgent{index: held.index, position: parent.position})
		}
	}
	if closed.isMember("authors") {
		a.found = append(a.found, namedAgent{textSpan: textSpan{closed.start, end}, form: authorList, holds: closed.agents})
	}
}

// Hide takes every agent that hides reports out of the text. A session actor becomes the system
// actor that names nothing, and so does an object that says it is a session but does not decode as
// one, since nothing shows that the reader may see it. A list of authors loses it. An answer that
// it gave for a person still says that an agent gave it, but not which one, where or with what
// proof or token. The member session of an object that holds the actor and repeats its id becomes empty,
// the form for a person's result, also where the hidden actor gives no id.
// Every other byte stays, and text with nothing to hide is returned as it came, with false.
func (a DispatchAgents) Hide(hides func(DispatchWorkflowActor) bool) ([]byte, bool) {
	hidden := make([]bool, len(a.found))
	var places []namedAgent
	for index, place := range a.found {
		switch place.form {
		case repeatedSession:
			hidden[index] = slices.ContainsFunc(place.holds, func(held heldAgent) bool {
				id := a.found[held.index].agent.ID
				return hidden[held.index] && (id == "" || id == place.agent.ID)
			})
		case authorList:
			hidden[index] = slices.ContainsFunc(place.holds, func(held heldAgent) bool { return hidden[held.index] })
		default:
			hidden[index] = place.unread || hides(place.agent)
		}
		if hidden[index] {
			places = append(places, place)
		}
	}
	if len(places) == 0 {
		return a.encoded, false
	}
	slices.SortFunc(places, func(x, y namedAgent) int { return x.start - y.start })
	shown := a.hideWithin(textSpan{0, len(a.encoded)}, places, hidden)
	if bytes.Equal(shown, a.encoded) {
		return a.encoded, false
	}
	return shown, true
}

// Placed are the agents of which the text gives an origin, a project or the token of an act. An object that says it is a
// session but does not decode as one stands among them as the zero actor.
func (a DispatchAgents) Placed() []DispatchWorkflowActor {
	var agents []DispatchWorkflowActor
	for _, place := range a.found {
		if place.placed {
			agents = append(agents, place.agent)
		}
	}
	return agents
}

// NameDaemon says whether the text names the Legion daemon of a project. Its id holds the project's key.
func (a DispatchAgents) NameDaemon() bool {
	return len(a.daemons) > 0 || slices.ContainsFunc(a.found, func(place namedAgent) bool { return strings.HasPrefix(place.agent.ID, LegionDaemonSessionPrefix) })
}

// HideOrigins takes the origin and the project out of every agent that hides reports, and out of
// every object that says it is a session but does not decode as one. The agent keeps its kind and
// its id, and an act loses its token too. The Legion daemon of a project that sees refuses is hidden as Hide does it, since its id
// names the project, and a string that is its id and no more becomes `dispatch`. Every other byte
// stays, and text with nothing to take out is returned as it came.
func (a DispatchAgents) HideOrigins(hides func(DispatchWorkflowActor) bool, sees func(project string) bool) []byte {
	var places []namedAgent
	for _, place := range a.found {
		project, daemon := strings.CutPrefix(place.agent.ID, LegionDaemonSessionPrefix)
		place.unseen = daemon && !sees(project)
		if place.unseen || place.placed && (place.unread || hides(place.agent)) {
			places = append(places, place)
		}
	}
	for _, id := range a.daemons {
		if !sees(strings.TrimPrefix(a.text(id), LegionDaemonSessionPrefix)) {
			places = append(places, namedAgent{textSpan: id, form: bareSession, unseen: true})
		}
	}
	if len(places) == 0 {
		return a.encoded
	}
	slices.SortStableFunc(places, func(x, y namedAgent) int { return x.start - y.start })
	return a.withoutOrigins(textSpan{0, len(a.encoded)}, places)
}

func (a DispatchAgents) withoutOrigins(span textSpan, places []namedAgent) []byte {
	shown := make([]byte, 0, span.end-span.start)
	at := span.start
	for index, place := range places {
		if place.start >= span.end {
			break
		}
		if place.start < at {
			continue
		}
		shown = append(shown, a.encoded[at:place.start]...)
		if place.unseen {
			shown = append(shown, a.without(place, nil, nil)...)
		} else {
			shown = append(shown, withoutOrigin(place.form, a.withoutOrigins(place.textSpan, places[index+1:]))...)
		}
		at = place.end
	}
	return append(shown, a.encoded[at:span.end]...)
}

func withoutOrigin(form agentForm, text []byte) []byte {
	if form == actAlone {
		return changedObject(text, func(act map[string]json.RawMessage) { deletePlaces(act, actPlaces) })
	}
	return changedObject(text, func(actor map[string]json.RawMessage) {
		deletePlaces(actor, actorPlaces)
		if act := actor["act"]; bytes.HasPrefix(act, []byte("{")) {
			actor["act"] = withoutOrigin(actAlone, act)
		}
	})
}

func (a DispatchAgents) hideWithin(span textSpan, places []namedAgent, hidden []bool) []byte {
	shown := make([]byte, 0, span.end-span.start)
	at := span.start
	for _, place := range places {
		if place.start < at || place.end > span.end {
			continue
		}
		shown = append(append(shown, a.encoded[at:place.start]...), a.without(place, places, hidden)...)
		at = place.end
	}
	return append(shown, a.encoded[at:span.end]...)
}

func (a DispatchAgents) without(place namedAgent, places []namedAgent, hidden []bool) []byte {
	text := a.encoded[place.start:place.end]
	switch place.form {
	case personThroughAgent:
		return changedObject(text, func(person map[string]json.RawMessage) {
			delete(person, "origin")
			person["act"] = actWithoutAgent(person["act"])
		})
	case actAlone:
		return actWithoutAgent(text)
	case bareSession:
		return []byte(dispatchHiddenSessionJSON)
	case repeatedSession:
		return []byte(`""`)
	case authorList:
		return a.authorsWithout(place, places, hidden)
	}
	return []byte(dispatchHiddenActorJSON)
}

func (a DispatchAgents) authorsWithout(place namedAgent, places []namedAgent, hidden []bool) []byte {
	text := a.encoded[place.start:place.end]
	decoder := json.NewDecoder(bytes.NewReader(text))
	if _, err := decoder.Token(); err != nil {
		return []byte("[]")
	}
	var authors []json.RawMessage
	for decoder.More() {
		var author json.RawMessage
		if err := decoder.Decode(&author); err != nil {
			return []byte("[]")
		}
		end := place.start + int(decoder.InputOffset())
		authors = append(authors, a.hideWithin(textSpan{end - len(author), end}, places, hidden))
	}
	for _, held := range place.holds {
		if author := a.found[held.index]; hidden[held.index] && author.form == wholeActor {
			authors[held.position] = nil
		}
	}
	authors = slices.DeleteFunc(authors, func(author json.RawMessage) bool { return author == nil })
	return slices.Concat([]byte("["), bytes.Join(rawTexts(authors), []byte(",")), []byte("]"))
}

func rawTexts(values []json.RawMessage) [][]byte {
	texts := make([][]byte, len(values))
	for index, value := range values {
		texts[index] = value
	}
	return texts
}

func actWithoutAgent(act []byte) json.RawMessage {
	return changedObject(act, func(members map[string]json.RawMessage) {
		delete(members, "session_proven")
		deletePlaces(members, actPlaces)
		members["session"] = json.RawMessage(dispatchHiddenSessionJSON)
	})
}

func deletePlaces(members map[string]json.RawMessage, places []string) {
	for _, place := range places {
		delete(members, place)
	}
}

func changedObject(text []byte, change func(map[string]json.RawMessage)) json.RawMessage {
	var members map[string]json.RawMessage
	if json.Unmarshal(text, &members) != nil {
		return json.RawMessage(dispatchHiddenActorJSON)
	}
	change(members)
	changed, err := EncodeInStoredOrder(text, members)
	if err != nil {
		return json.RawMessage(dispatchHiddenActorJSON)
	}
	return changed
}

// RedactDispatchActors hides from encoded (DispatchAgents.Hide) every session actor that names a
// foreign project outside the recipient's scope (HiddenFrom), and every agent whose id stands alone
// and tells no project, unless seesAlone accepts the id.
func RedactDispatchActors(encoded []byte, source string, sees func(project string) bool, seesAlone func(session string) bool) ([]byte, bool, error) {
	agents, err := FindDispatchAgents(encoded)
	if err != nil {
		return nil, false, err
	}
	shown, changed := agents.Hide(func(actor DispatchWorkflowActor) bool {
		return actor.HiddenFrom(source, sees) ||
			actor.Alone && len(actor.Projects()) == 0 && !seesAlone(actor.ID)
	})
	return shown, changed, nil
}

func jsonStringEnd(encoded []byte, start int) int {
	for at := start + 1; ; at++ {
		switch encoded[at] {
		case '\\':
			at++
		case '"':
			return at + 1
		}
	}
}

func jsonStringIs(encoded []byte, want string) bool {
	if bytes.IndexByte(encoded, '\\') < 0 {
		return string(encoded[1:len(encoded)-1]) == want
	}
	var text string
	return json.Unmarshal(encoded, &text) == nil && text == want
}

func jsonTextAfter(encoded []byte, end int) (start, stop int, found bool) {
	value, member := bytes.CutPrefix(bytes.TrimLeft(encoded[end:], " \t\r\n"), []byte(":"))
	value = bytes.TrimLeft(value, " \t\r\n")
	if !member || !bytes.HasPrefix(value, []byte(`"`)) {
		return 0, 0, false
	}
	start = len(encoded) - len(value)
	return start, jsonStringEnd(encoded, start), true
}
