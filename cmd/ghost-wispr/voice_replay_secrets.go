package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// replayURL is a configured URL the replay hands to a client, and its field.
type replayURL struct{ field, raw string }

// replayURLs are the configured URLs the replay hands to a client: Envoy's
// and Dispatch's, and the providers of the live transcription, of each voice
// engine of engines and of the judge (judge is its provider/model, "" for
// none). Each client gets the URL as configured, its user information with
// it, to dial.
func replayURLs(cfg *config.Config, engines []string, judge string) []replayURL {
	urls := []replayURL{{"concierge.envoy_url", cfg.Concierge.EnvoyURL}, {"concierge.dispatch_url", cfg.Concierge.DispatchURL}}
	models := []struct {
		role config.Role
		ref  string
	}{{config.RoleTranscription, cfg.Transcription.Model}, {config.RoleSummarization, judge}}
	if slices.Contains(engines, config.VoiceEngineGPTLive) {
		models = append(models, struct {
			role config.Role
			ref  string
		}{config.RoleGPTLive, cfg.Voice.GPTLive.Model})
	}
	for _, m := range models {
		if m.ref == "" {
			continue
		}
		if resolved, err := cfg.ResolveModel(m.role, m.ref); err == nil {
			urls = append(urls, replayURL{"providers." + resolved.Provider + ".url", resolved.Config.URL})
		}
	}
	if slices.Contains(engines, config.VoiceEngineDGAgent) {
		if resolved, err := cfg.ResolveProvider(config.RoleVoiceAgent, cfg.Voice.DGAgent.Provider); err == nil {
			urls = append(urls, replayURL{"providers." + resolved.Provider + ".url", resolved.Config.URL})
		}
	}
	return urls
}

// checkReplayURLs refuses a configured URL the replay would hand to a client
// that is no absolute http or https URL: the client's refusal would quote it
// whole, its user information with it. The refusal names the URL's field and
// the URL without its user information.
func checkReplayURLs(cfg *config.Config, engines []string, judge string) error {
	for _, u := range replayURLs(cfg, engines, judge) {
		if u.raw == "" {
			continue
		}
		if parsed, err := url.Parse(u.raw); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("%s %s is no absolute http or https URL", u.field, withoutUserinfo(u.raw))
		}
	}
	return nil
}

// withoutUserinfo is raw without its user information: all that stands
// between its "//" and its last "@". A URL whose path or query holds an "@"
// loses more than its user information; none loses less.
func withoutUserinfo(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "//")
	if !ok {
		scheme, rest = "", raw
	} else {
		scheme += "//"
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	return scheme + rest
}

// redactor takes the config's secrets out of a text before it is printed, in
// every form a library could print one in (secretForms): the password of
// every configured URL, the Dispatch token and the provider keys, whatever
// their length. It is the second guard: the replay names a configured URL
// only without its user information, and refuses one a client would quote
// whole (checkReplayURLs). A password of one or two characters takes every
// such character out of the output. Every redactor, the zero one included,
// first strips the user information of any URL in the text
// (stripURLUserinfo): before the config has loaded, the replay knows no
// secret, and a config that does not load can quote a URL whole.
type redactor struct{ replacer *strings.Replacer }

func newRedactor(cfg *config.Config) *redactor {
	urls := []string{cfg.Concierge.EnvoyURL, cfg.Concierge.DispatchURL, cfg.PublicURL}
	for name := range cfg.Providers {
		urls = append(urls, cfg.Providers[name].URL)
	}
	var secrets []string
	for _, raw := range urls {
		secrets = append(secrets, urlPasswords(raw)...)
	}
	secrets = append(secrets, cfg.DispatchToken)
	for _, key := range cfg.ProviderKeys {
		secrets = append(secrets, key)
	}
	var forms []string
	for _, secret := range secrets {
		for _, form := range secretForms(secret) {
			if !slices.Contains(forms, form) {
				forms = append(forms, form)
			}
		}
	}
	if len(forms) == 0 {
		return &redactor{}
	}
	// The longest first: at each place in a text the replacer takes the first
	// form that matches there, so a form that holds another goes whole.
	sort.SliceStable(forms, func(a, b int) bool { return len(forms[a]) > len(forms[b]) })
	marker := redactionMarker(forms)
	pairs := make([]string, 0, 2*len(forms))
	for _, form := range forms {
		pairs = append(pairs, form, marker)
	}
	return &redactor{replacer: strings.NewReplacer(pairs...)}
}

// urlPasswords are the passwords raw's user information may hold: the one
// url.Parse finds, and, as written, what follows the first ":" before each
// "@" after the scheme's "//". A URL that does not parse may still be
// quoted whole by a library.
func urlPasswords(raw string) []string {
	var passwords []string
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if password, ok := u.User.Password(); ok {
			passwords = append(passwords, password)
		}
	}
	_, rest, ok := strings.Cut(raw, "//")
	if !ok {
		rest = raw
	}
	for i := range len(rest) {
		if rest[i] != '@' {
			continue
		}
		if _, password, ok := strings.Cut(rest[:i], ":"); ok && password != "" {
			passwords = append(passwords, password)
		}
	}
	return passwords
}

// secretForms is every form in which a library could print secret: as
// written and, when it decodes as a URL's part, decoded; each Go-quoted
// (%q), quoted to ASCII, JSON-escaped with and without its HTML escapes, and
// URL-encoded as a query, a path and user information; and each such form
// quoted once more, as an error quoted in another error or in a JSON report
// is. A quoted form is taken without its quotes.
func secretForms(secret string) []string {
	if secret == "" {
		return nil
	}
	bases := []string{secret}
	for _, unescape := range []func(string) (string, error){url.PathUnescape, url.QueryUnescape} {
		if decoded, err := unescape(secret); err == nil && decoded != "" && !slices.Contains(bases, decoded) {
			bases = append(bases, decoded)
		}
	}
	var forms []string
	add := func(form string) {
		if form != "" && !slices.Contains(forms, form) {
			forms = append(forms, form)
		}
	}
	for _, base := range bases {
		for _, form := range encodedForms(base) {
			add(form)
			add(goQuoted(form))
			add(jsonQuoted(form, true))
			add(jsonQuoted(form, false))
		}
	}
	return forms
}

// encodedForms is s and each of its serialized forms (secretForms).
func encodedForms(s string) []string {
	return []string{
		s,
		goQuoted(s),
		unquoted(strconv.QuoteToASCII(s)),
		jsonQuoted(s, true),
		jsonQuoted(s, false),
		url.QueryEscape(s),
		url.PathEscape(s),
		strings.TrimPrefix(url.UserPassword("u", s).String(), "u:"),
	}
}

// goQuoted is s as %q writes it, without its quotes.
func goQuoted(s string) string { return unquoted(strconv.Quote(s)) }

// jsonQuoted is s as a JSON string, without its quotes: with the encoder's
// HTML escapes (\u003c for <), or without them.
func jsonQuoted(s string, html bool) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(html)
	if err := encoder.Encode(s); err != nil {
		return ""
	}
	return unquoted(strings.TrimSuffix(b.String(), "\n"))
}

// unquoted is a quoted string without its first and last characters.
func unquoted(quoted string) string {
	if len(quoted) < 2 {
		return ""
	}
	return quoted[1 : len(quoted)-1]
}

// redactionMarkers are what a redacted form becomes: the first that holds no
// form, so that the marker never carries a secret; with none, nothing.
var redactionMarkers = []string{"<redacted>", "***", "###", "~~~", "^^^"}

func redactionMarker(forms []string) string {
	for _, marker := range redactionMarkers {
		if !slices.ContainsFunc(forms, func(form string) bool { return strings.Contains(marker, form) }) {
			return marker
		}
	}
	return ""
}

// redact is text with the user information of every URL in it stripped, and
// every form of every secret replaced, again until none is left: a marker
// set beside a character of the text can make a form anew.
func (r *redactor) redact(text string) string {
	text = stripURLUserinfo(text)
	if r.replacer == nil {
		return text
	}
	for range 8 {
		next := r.replacer.Replace(text)
		if next == text {
			break
		}
		text = next
	}
	return text
}

// urlUserinfo is a URL's scheme and its user information: all after "://" up
// to the last "@" before white space or a "/".
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/]*@`)

// stripURLUserinfo is text with every URL's user information replaced:
// scheme://user:pass@host becomes scheme://<redacted>@host.
func stripURLUserinfo(text string) string {
	return urlUserinfo.ReplaceAllString(text, "${1}<redacted>@")
}

// redactJSONStrings is document, one JSON value, with redact applied to each
// string value: keys, numbers, booleans and null stay as they are, so no
// secret breaks its syntax or renames a key. Its tokens are written back in
// their order, without white space.
func redactJSONStrings(document []byte, redact func(string) string) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	// A container's tokens so far: an object's alternate key and value.
	type container struct {
		object bool
		tokens int
	}
	var open []*container
	var out bytes.Buffer
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
		if delim, ok := token.(json.Delim); ok && (delim == '}' || delim == ']') {
			out.WriteByte(byte(delim))
			open = open[:len(open)-1]
			continue
		}
		key := false
		if len(open) > 0 {
			c := open[len(open)-1]
			switch {
			case c.object && c.tokens%2 == 1:
				out.WriteByte(':')
			case c.tokens > 0:
				out.WriteByte(',')
			}
			key = c.object && c.tokens%2 == 0
			c.tokens++
		}
		switch value := token.(type) {
		case json.Delim:
			out.WriteByte(byte(value))
			open = append(open, &container{object: value == '{'})
		case string:
			if !key {
				value = redact(value)
			}
			out.WriteByte('"')
			out.WriteString(jsonQuoted(value, false))
			out.WriteByte('"')
		case json.Number:
			out.WriteString(value.String())
		case bool:
			out.WriteString(strconv.FormatBool(value))
		case nil:
			out.WriteString("null")
		}
	}
}

// redactingWriter writes through w with r's secrets taken out. A write is
// redacted whole: every caller writes a line or a document at a time.
type redactingWriter struct {
	w io.Writer
	r *redactor
}

func (rw redactingWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(rw.w, rw.r.redact(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}
