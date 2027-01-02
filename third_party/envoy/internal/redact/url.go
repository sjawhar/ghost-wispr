package redact

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/internal/nettimeout"
	"github.com/sjawhar/envoy/tlsalert"
)

const NotPrinted = "(not printed: the value carries a credential or is not a plain http(s) URL)"

func URL(raw string) string {
	if raw == "" || clean(raw) {
		return raw
	}
	return NotPrinted
}

func Clean(raw string) bool { return raw != "" && clean(raw) }

func clean(raw string) bool {
	for i := range len(raw) {
		if c := raw[i]; c <= ' ' || c >= 0x7f || strings.IndexByte(`@%?#\`, c) >= 0 {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return false
	}
	n := len(u.Scheme) + len("://")
	if len(raw) < n || !strings.EqualFold(raw[:n], u.Scheme+"://") || raw[n:] != u.Host+u.Path {
		return false
	}
	return hostPort(u.Host) && plainPath(u.Path)
}

func hostPort(hostport string) bool {
	host, port, hasPort := hostport, "", false
	if strings.HasPrefix(hostport, "[") {
		end := strings.IndexByte(hostport, ']')
		if end < 0 {
			return false
		}
		host = hostport[1:end]
		if rest := hostport[end+1:]; rest != "" {
			if rest[0] != ':' {
				return false
			}
			port, hasPort = rest[1:], true
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return false
		}
	} else {
		if i := strings.IndexByte(hostport, ':'); i >= 0 {
			host, port, hasPort = hostport[:i], hostport[i+1:], true
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if !addr.Is4() {
				return false
			}
		} else if !dnsName(host) {
			return false
		}
	}
	if hasPort && (port == "" || len(port) > 5 || strings.Trim(port, "0123456789") != "") {
		return false
	}
	return true
}

func dnsName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func plainPath(path string) bool {
	for i := range len(path) {
		c := path[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && strings.IndexByte("._~/-", c) < 0 {
			return false
		}
	}
	return true
}

func Call(base, callURL string) string {
	if callClean(base, callURL) {
		return callURL
	}
	return NotPrinted
}

func callClean(base, callURL string) bool {
	if !clean(base) || len(callURL) < len(base) {
		return false
	}
	n := strings.Index(base, "://") + len("://")
	if !strings.EqualFold(callURL[:n], base[:n]) || callURL[n:len(base)] != base[n:] {
		return false
	}
	rest := callURL[len(base):]
	route := rest
	if strings.HasSuffix(base, "/") {
		route = "/" + rest
	}
	return (rest == "" || strings.HasPrefix(route, "/v1/")) && plainPath(rest)
}

func Error(err error, raw string) error {
	if err == nil {
		return nil
	}
	ue, checked, printable := printable(err, raw)
	text := class(err, "the broker")
	if printable {
		text = checked.text
	}
	var named *called
	switch {
	case errors.As(err, &named):
		return &called{named.text, &classified{text: text, err: err}}
	case ue != nil:
		line := ue.Op + " " + strconv.Quote(Call(raw, ue.URL)) + ": " + text
		if printable && line == err.Error() {
			return err
		}
		return &called{line, &classified{text: text, err: err}}
	}
	if printable && text == err.Error() {
		return err
	}
	return &classified{text: text, err: err}
}

func Named(err error, raw, name string) error {
	if err == nil {
		return nil
	}
	return &called{name + ": " + Cause(err, raw).Error(), &classified{text: class(err, "the broker"), err: err}}
}

type called struct {
	text string
	err  error
}

func (c *called) Error() string { return c.text }
func (c *called) Unwrap() error { return c.err }

func Cause(err error, raw string) error {
	return printedCause(err, raw, func(named string) bool { return callClean(raw, named) }, "the broker")
}

func CauseAt(err error, raw, callURL string) error {
	return printedCause(err, raw, func(named string) bool {
		return callClean(raw, named) || named == callURL && ownCall(raw, callURL)
	}, "the endpoint")
}

func printedCause(err error, raw string, accepted func(named string) bool, server string) error {
	if err == nil {
		return nil
	}
	ue, checked, ok := printableAt(err, raw, accepted)
	switch {
	case !ok:
		if text, ended := contextEnd(err); ended {
			return &classified{text: text, err: err}
		}
		return &classified{text: class(err, server), err: err}
	case ue != nil && ue.Err != nil && ue.Err.Error() == checked.text:
		return ue.Err
	case ue == nil && err.Error() == checked.text:
		return err
	default:
		checked.err = err
		return checked
	}
}

const clientTimeoutText = "context deadline exceeded (Client.Timeout exceeded while awaiting headers)"

func contextEnd(err error) (string, bool) {
	var worded *classified
	if errors.As(err, &worded) {
		return "", false
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if e == context.Canceled || e == context.DeadlineExceeded {
			return e.Error(), true
		}
		if timeout, ok := e.(interface{ Timeout() bool }); ok && timeout.Timeout() && e.Error() == clientTimeoutText {
			return clientTimeoutText, true
		}
	}
	return "", false
}

func ownCall(raw, callURL string) bool {
	if !clean(raw) {
		return false
	}
	n := strings.Index(raw, "://") + len("://")
	base := strings.TrimRight(raw, "/")
	if len(callURL) < len(base) || !strings.EqualFold(callURL[:n], raw[:n]) || !strings.HasPrefix(callURL[n:], base[n:]) {
		return false
	}
	rest := callURL[len(base):]
	return rest == "" || strings.ContainsRune("/?#", rune(rest[0]))
}

func printable(err error, raw string) (ue *url.Error, text *classified, ok bool) {
	return printableAt(err, raw, func(named string) bool { return callClean(raw, named) })
}

func printableAt(err error, raw string, accepted func(named string) bool) (ue *url.Error, text *classified, ok bool) {
	if !errors.As(err, &ue) {
		ue = nil
	}
	if raw == "" || !clean(raw) {
		return ue, nil, false
	}
	var worded *classified
	if errors.As(err, &worded) {
		return ue, nil, false
	}
	inner := err
	if ue != nil {
		if !accepted(ue.URL) || ue.Err == nil {
			return ue, nil, false
		}
		inner = ue.Err
	}
	var nested *url.Error
	if errors.As(inner, &nested) {
		return ue, nil, false
	}
	text, ok = checked(inner)
	return ue, text, ok
}

type Printable interface {
	error
	PrintableText() string
}

func checked(err error) (*classified, bool) {
	if text := err.Error(); clean(text) {
		return &classified{text: text}, true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if p, ok := e.(Printable); ok && trustedAnswer(errors.Unwrap(e)) {
			if text := p.PrintableText(); !hasControl(text) {
				return printing(text, errors.Unwrap(e)), true
			}
			continue
		}
		if transport(e) || trustedAnswer(e) {
			return printing(e.Error(), e), true
		}
		if re, ok := codedAnswer(e); ok {
			return printing(fmt.Sprintf("oauth2: %q %s", re.ErrorCode, descriptionNotPrinted), re), true
		}
	}
	return nil, false
}

func printing(text string, source error) *classified {
	printed := &classified{text: text}
	if answer, coded := codedAnswer(source); coded {
		printed.code, printed.description = answer.ErrorCode, Description(answer.ErrorDescription)
	}
	return printed
}

func OneLine(text string) string {
	if hasControl(text) {
		return strconv.Quote(text)
	}
	return text
}

func hasControl(text string) bool {
	if !utf8.ValidString(text) {
		return true
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func transport(err error) bool {
	switch e := err.(type) {
	case *net.OpError, *net.DNSError:
		return true
	case interface{ Timeout() bool }:
		if e.Timeout() {
			return true
		}
	}
	switch err {
	case syscall.ECONNREFUSED, context.DeadlineExceeded, http.ErrSchemeMismatch, io.EOF, io.ErrUnexpectedEOF,
		syscall.ECONNRESET, syscall.EPIPE:
		return true
	}
	return tlsError(err)
}

// AnswerLimit is the most of an answer that a client reads, golang.org/x/oauth2's own among them.
const AnswerLimit = 1 << 20

const descriptionNotPrinted = "(description not printed: it may hold a credential)"

var (
	errorCode      = regexp.MustCompile(`^[A-Za-z_]{1,64}$`)
	plainWord      = regexp.MustCompile("^[\\p{L}\\p{N}.,;!()'\"`*>\\[\\]—_-]+:?$")
	authorization  = regexp.MustCompile(`(?i)^[^\pL]*(?:bearer|basic|authorization[^\pL]*:)[^\pL]*$`)
	serviceAccount = regexp.MustCompile(`^system:serviceaccount:[a-z0-9.-]{1,63}:[a-z0-9.-]{1,63}('s)?[.,;)]*$`)
	mailbox        = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,32}@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+('s)?[.,;)]*$`)
)

// Code returns the error code of a server's answer, or "" where it is not of a code's form: at most
// 64 letters and underscores.
func Code(code string) string {
	if errorCode.MatchString(code) {
		return code
	}
	return ""
}

// Description returns the description of a server's refusal, and a fixed text in its place where it
// may hold a credential.
func Description(text string) string {
	if refusalPrints(text) {
		return text
	}
	return descriptionNotPrinted
}

// Cut reports whether body reached AnswerLimit, so that what it holds may end inside a value.
func Cut(body []byte) bool { return len(body) >= AnswerLimit }

func plainWords(text string) bool {
	addressed, mailed := false, false
	for word := range strings.SplitSeq(text, " ") {
		if holdsToken(word) {
			return false
		}
		switch {
		case word == "":
		case plainWord.MatchString(word):
			if tokenSized(word) || authorization.MatchString(word) {
				return false
			}
		case clean(word) || serviceAccount.MatchString(word):
			if valueHoldsToken(word) {
				return false
			}
			addressed = true
		case mailbox.MatchString(word):
			mailed = true
		default:
			return false
		}
	}
	return !addressed || !mailed
}

func trustedAnswer(err error) bool {
	re, ok := codedAnswer(err)
	return ok && Description(re.ErrorDescription) == re.ErrorDescription
}

func codedAnswer(err error) (*oauth2.RetrieveError, bool) {
	re, ok := err.(*oauth2.RetrieveError)
	return re, ok && Code(re.ErrorCode) != "" && re.ErrorURI == "" && !Cut(re.Body)
}

type classified struct {
	text              string
	err               error
	code, description string
}

func (c *classified) Error() string { return c.text }
func (c *classified) Unwrap() error { return c.err }

const (
	ClassNotAURL        = "not a valid URL"
	ClassNameResolution = "name resolution failed"
	ClassRefused        = "connection refused"
	ClassTimedOut       = "timed out"
	ClassTLS            = "TLS failed"
	ClassRequestFailed  = "the request failed"
)

func class(err error, server string) string {
	var ue *url.Error
	var dns *net.DNSError
	var re *oauth2.RetrieveError
	var worded *classified
	switch {
	case errors.As(err, &worded):
		return worded.text
	case errors.As(err, &ue) && ue.Op == "parse":
		return ClassNotAURL
	case errors.As(err, &dns):
		return ClassNameResolution
	case errors.Is(err, syscall.ECONNREFUSED):
		return ClassRefused
	case nettimeout.InChain(err):
		return ClassTimedOut
	case tlsFailure(err):
		return ClassTLS
	case errors.As(err, &re) && re.Response != nil:
		return fmt.Sprintf("%s answered HTTP %d", server, re.Response.StatusCode)
	default:
		return ClassRequestFailed
	}
}

func tlsFailure(err error) bool {
	return tlsalert.In(err) || tlsRecordOrCertificate(err)
}

func tlsRecordOrCertificate(err error) bool {
	if err == nil {
		return false
	}
	if tlsError(err) {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return tlsRecordOrCertificate(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if tlsRecordOrCertificate(e) {
				return true
			}
		}
	}
	return false
}

func tlsError(err error) bool {
	switch err.(type) {
	case tls.RecordHeaderError, *tls.CertificateVerificationError,
		x509.UnknownAuthorityError, x509.HostnameError, x509.CertificateInvalidError:
		return true
	}
	return false
}
