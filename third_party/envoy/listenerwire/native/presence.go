package native

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type TmuxPlace struct {
	Socket      string `json:"socket"`
	ServerPID   string `json:"server_pid"`
	SessionName string `json:"session_name"`
	WindowID    string `json:"window_id"`
	WindowIndex uint64 `json:"window_index"`
	WindowName  string `json:"window_name"`
	PaneID      string `json:"pane_id"`
	PaneIndex   uint64 `json:"pane_index"`
	Layout      string `json:"layout,omitempty"`
	Zoomed      bool   `json:"zoomed"`
}

// PresenceMail is what a session's host has of the mail that the session reads. MailboxID is the
// identity under which the mailboxes' copy numbers count, empty before the first answer that names
// one. AtHost gives, for the mailbox of each session it names, the highest copy that the host has,
// handled or not.
type PresenceMail struct {
	MailboxID string            `json:"mailbox_id,omitempty"`
	AtHost    map[string]uint64 `json:"at_host,omitzero"`
}

type Presence struct {
	SessionID        string
	ClientInstanceID string
	Plugin           string
	PluginVersion    string
	MachineID        string
	Host             string
	MachineLabel     string
	Dir              string
	Title            string
	Capabilities     []string
	TmuxPlace        *TmuxPlace
	Mail             *PresenceMail
}

func (p Presence) InstanceMissing() bool {
	return p.ClientInstanceID == ""
}

type presenceWire struct {
	Protocol         int           `json:"protocol"`
	SessionID        string        `json:"session_id"`
	ClientInstanceID string        `json:"client_instance_id"`
	InstanceMissing  bool          `json:"instance_missing"`
	Plugin           string        `json:"plugin"`
	PluginVersion    string        `json:"plugin_version"`
	MachineID        string        `json:"machine_id"`
	Host             string        `json:"host"`
	MachineLabel     string        `json:"machine_label,omitempty"`
	Dir              string        `json:"dir"`
	Title            string        `json:"title"`
	Capabilities     []string      `json:"capabilities"`
	TmuxPlace        *TmuxPlace    `json:"tmux_place,omitempty"`
	Mail             *PresenceMail `json:"mail,omitempty"`
}

var orderedInstanceID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// OrderedInstanceID says whether id is a UUID of version 7 as lowercase text. Such an id begins with the time
// at which it was made. So of two processes that each make one as they start, the one with the greater text
// started last, as far as the clocks of their machines agree.
func OrderedInstanceID(id string) bool { return orderedInstanceID.MatchString(id) }

func PresenceKey(sid, clientInstanceID string) (string, error) {
	if err := checkNativeSessionID(sid); err != nil {
		return "", err
	}
	if clientInstanceID == "" {
		return sid + "." + PresenceMissingInstance, nil
	}
	if len(clientInstanceID) > PresenceClientInstanceIDMaxBytes || !utf8.ValidString(clientInstanceID) || strings.ContainsFunc(clientInstanceID, unicode.IsControl) {
		return "", fmt.Errorf("native: %q is not a client instance id of at most %d bytes with no control character", clientInstanceID, PresenceClientInstanceIDMaxBytes)
	}
	return sid + "." + base64.RawURLEncoding.EncodeToString([]byte(clientInstanceID)), nil
}

func (p Presence) Key() (string, error) {
	return PresenceKey(p.SessionID, p.ClientInstanceID)
}

// FitPresence makes each value of p but its two ids one that the codec takes, so that EncodePresence
// refuses the result only for an id that PresenceKey refuses. It leaves out a tmux layout that it
// would have to change, since a cut layout describes no window, and the whole of a mail that breaks a
// rule, since a part of it would read as all that the host has. It writes into neither p's list nor its
// tmux place nor its mail.
func FitPresence(p Presence) Presence {
	p.Plugin = fitText(p.Plugin, PresencePluginMaxBytes)
	p.PluginVersion = fitText(p.PluginVersion, PresencePluginVersionMaxBytes)
	p.MachineID = fitText(p.MachineID, PresenceMachineIDMaxBytes)
	p.Host = fitText(p.Host, PresenceHostMaxBytes)
	p.MachineLabel = fitText(p.MachineLabel, PresenceMachineLabelMaxBytes)
	p.Dir = fitText(p.Dir, PresenceDirMaxBytes)
	p.Title = fitText(p.Title, PresenceTitleMaxBytes)
	p.Capabilities = fitCapabilities(p.Capabilities)
	p.TmuxPlace = fitTmuxPlace(p.TmuxPlace)
	if p.Mail != nil && !p.Mail.valid() {
		p.Mail = nil
	}
	return p
}

func fitText(text string, max int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "\uFFFD"))
	if len(text) <= max {
		return text
	}
	cut := max
	for !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func fitCapabilities(words []string) []string {
	fitted := slices.DeleteFunc(slices.Clone(words), func(word string) bool { return !validCapability(word) })
	return fitted[:min(len(fitted), PresenceCapabilitiesMax)]
}

func fitTmuxPlace(place *TmuxPlace) *TmuxPlace {
	if place == nil || place.WindowIndex > PresenceTmuxIndexMax || place.PaneIndex > PresenceTmuxIndexMax ||
		slices.Contains([]string{place.Socket, place.ServerPID, place.SessionName, place.WindowID, place.PaneID}, "") {
		return nil
	}
	fitted := *place
	for _, name := range []*string{&fitted.Socket, &fitted.ServerPID, &fitted.SessionName, &fitted.WindowID, &fitted.WindowName, &fitted.PaneID} {
		*name = fitText(*name, PresenceTmuxNameMaxBytes)
	}
	if fitText(place.Layout, PresenceTmuxLayoutMaxBytes) != place.Layout {
		fitted.Layout = ""
	}
	return &fitted
}

func (m *PresenceMail) valid() bool {
	if m.MailboxID == "" {
		return len(m.AtHost) == 0
	}
	if len(m.MailboxID) > PresenceMailIdentityMaxBytes || !mailboxIDPattern.MatchString(m.MailboxID) || len(m.AtHost) > PresenceMailboxesMax {
		return false
	}
	for session, seq := range m.AtHost {
		if len(session) > PresenceMailSessionMaxBytes || !ValidNativeSessionID(session) || seq == 0 || seq > JSONSequenceMax {
			return false
		}
	}
	return true
}

// EncodePresence refuses each presence that DecodePresence refuses, and one whose mail DecodePresence
// would leave out. FitPresence drops such a mail.
func EncodePresence(p Presence) ([]byte, error) {
	if p.Mail != nil && !p.Mail.valid() {
		return nil, errors.New("native: presence mail: its identity, a session it names or a copy number is out of bounds")
	}
	capabilities := p.Capabilities
	if capabilities == nil {
		capabilities = []string{}
	}
	texts := append([]string{p.SessionID, p.ClientInstanceID, p.Plugin, p.PluginVersion, p.MachineID, p.Host, p.MachineLabel, p.Dir, p.Title}, capabilities...)
	if place := p.TmuxPlace; place != nil {
		texts = append(texts, place.Socket, place.ServerPID, place.SessionName, place.WindowID, place.WindowName, place.PaneID, place.Layout)
	}
	raw, err := encodeRecord(presenceWire{
		Protocol:         PresenceProtocol,
		SessionID:        p.SessionID,
		ClientInstanceID: p.ClientInstanceID,
		InstanceMissing:  p.InstanceMissing(),
		Plugin:           p.Plugin,
		PluginVersion:    p.PluginVersion,
		MachineID:        p.MachineID,
		Host:             p.Host,
		MachineLabel:     p.MachineLabel,
		Dir:              p.Dir,
		Title:            p.Title,
		Capabilities:     capabilities,
		TmuxPlace:        p.TmuxPlace,
		Mail:             p.Mail,
	}, texts...)
	if err != nil {
		return nil, err
	}
	if _, err := DecodePresence(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (r *recordReader) presence() Presence {
	r.required("protocol", "session_id", "client_instance_id", "instance_missing", "plugin", "plugin_version", "machine_id", "host", "dir", "title", "capabilities")
	r.protocol(PresenceProtocol)
	p := Presence{
		SessionID:        r.session("session_id"),
		ClientInstanceID: r.text("client_instance_id", PresenceClientInstanceIDMaxBytes, false),
		Plugin:           r.text("plugin", PresencePluginMaxBytes, false),
		PluginVersion:    r.text("plugin_version", PresencePluginVersionMaxBytes, false),
		MachineID:        r.text("machine_id", PresenceMachineIDMaxBytes, false),
		Host:             r.text("host", PresenceHostMaxBytes, false),
		Dir:              r.text("dir", PresenceDirMaxBytes, false),
		Title:            r.text("title", PresenceTitleMaxBytes, false),
	}
	if missing := r.boolean("instance_missing"); missing != p.InstanceMissing() {
		r.fail("instance_missing must be true exactly when client_instance_id is empty")
	}
	if r.has("machine_label") {
		p.MachineLabel = r.text("machine_label", PresenceMachineLabelMaxBytes, true)
	}
	p.Capabilities = decodeCapabilities(r)
	if r.has("tmux_place") && r.failed() == nil {
		p.TmuxPlace = decodeTmuxPlace(r.object("tmux_place", r.fields["tmux_place"]))
	}
	if r.has("mail") {
		p.Mail = decodePresenceMail(r.fields["mail"])
	}
	return p
}

// DecodePresence reads a presence. A mail that breaks a rule refuses nothing: DecodePresence leaves the
// whole of it out, so that a fault in it never makes a working session look gone.
func DecodePresence(raw []byte) (Presence, error) {
	r := readRecord("presence", raw, 0)
	p := r.presence()
	if err := r.failed(); err != nil {
		return Presence{}, err
	}
	return p, nil
}

func validCapability(word string) bool {
	return len(word) <= PresenceCapabilityMaxBytes && capabilityPattern.MatchString(word)
}

func decodeCapabilities(r *recordReader) []string {
	values := r.array("capabilities")
	if len(values) > PresenceCapabilitiesMax {
		r.fail("capabilities names more than %d", PresenceCapabilitiesMax)
	}
	capabilities := make([]string, 0, len(values))
	for i, value := range values {
		var capability string
		if err := json.Unmarshal(value, &capability); err != nil || !validCapability(capability) {
			r.fail("capabilities[%d] is no capability word", i)
		}
		capabilities = append(capabilities, capability)
	}
	return capabilities
}

func decodeTmuxPlace(r *recordReader) *TmuxPlace {
	r.required("socket", "server_pid", "session_name", "window_id", "window_index", "window_name", "pane_id", "pane_index", "zoomed")
	place := &TmuxPlace{
		Socket:      r.text("socket", PresenceTmuxNameMaxBytes, true),
		ServerPID:   r.text("server_pid", PresenceTmuxNameMaxBytes, true),
		SessionName: r.text("session_name", PresenceTmuxNameMaxBytes, true),
		WindowID:    r.text("window_id", PresenceTmuxNameMaxBytes, true),
		WindowIndex: r.integer("window_index", PresenceTmuxIndexMax),
		WindowName:  r.text("window_name", PresenceTmuxNameMaxBytes, false),
		PaneID:      r.text("pane_id", PresenceTmuxNameMaxBytes, true),
		PaneIndex:   r.integer("pane_index", PresenceTmuxIndexMax),
		Zoomed:      r.boolean("zoomed"),
	}
	if r.has("layout") {
		place.Layout = r.text("layout", PresenceTmuxLayoutMaxBytes, true)
	}
	return place
}

func decodePresenceMail(raw json.RawMessage) *PresenceMail {
	r := readRecord("presence mail", raw, 0)
	mail := &PresenceMail{}
	if r.has("mailbox_id") {
		mail.MailboxID = r.text("mailbox_id", PresenceMailIdentityMaxBytes, true)
	}
	if r.has("at_host") {
		atHost := r.object("at_host", r.fields["at_host"])
		if len(atHost.fields) > PresenceMailboxesMax {
			return nil
		}
		mail.AtHost = make(map[string]uint64, len(atHost.fields))
		for session := range atHost.fields {
			mail.AtHost[session] = atHost.integer(session, JSONSequenceMax)
		}
	}
	if r.failed() != nil || !mail.valid() {
		return nil
	}
	return mail
}
