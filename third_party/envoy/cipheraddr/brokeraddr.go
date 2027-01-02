package cipheraddr

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"

	"github.com/sjawhar/envoy/internal/redact"
)

type Address struct {
	raw *string
}

func New(raw string) Address {
	if raw == "" {
		return Address{}
	}
	return Address{&raw}
}

func (a Address) Raw() string {
	if a.raw == nil {
		return ""
	}
	return *a.raw
}

func (a Address) Empty() bool { return a.raw == nil }

func (a Address) Clean() bool { return redact.Clean(a.Raw()) }

const WordsNotPrinted = "(not printed: the broker's address is not clean)"

func (a Address) Words(text string) string {
	if a.Clean() {
		return redact.OneLine(text)
	}
	return WordsNotPrinted
}

func (a Address) String() string { return redact.URL(a.Raw()) }

func (a Address) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), a.String())
}

func (a Address) LogValue() slog.Value { return slog.StringValue(a.String()) }

func (a Address) Call(callURL string) string { return redact.Call(a.Raw(), callURL) }

func (a Address) Error(err error) error { return redact.Error(err, a.Raw()) }

func (a Address) Cause(err error) error { return redact.Cause(err, a.Raw()) }

func (a Address) Named(err error, name string) error { return redact.Named(err, a.Raw(), name) }

// ErrProxiedLocalhost says why RefuseProxiedLocalhost refuses an address.
var ErrProxiedLocalhost = errors.New("is plain http to a spelling of localhost that Go sends to HTTP_PROXY, and this client's credential with it: write localhost, in lower case and with no dot at its end")

// RefuseProxiedLocalhost returns ErrProxiedLocalhost, after the name of the setting that holds the
// address, where the address is plain http to this machine in a spelling that net/http sends to
// HTTP_PROXY, such as LOCALHOST, "localhost." or "127.0.0.1.". net/http sends a request past the proxy
// only for localhost and a loopback IP address, each read after its own IDNA step. A client that takes
// http to a broker on the network refuses such an address, whose credential was meant for this machine.
func (a Address) RefuseProxiedLocalhost(setting string) error {
	parsed, err := url.Parse(a.Raw())
	if err != nil || parsed.Scheme != "http" {
		return nil
	}
	host := parsed.Hostname()
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		if ascii, err := idna.Lookup.ToASCII(host); err == nil {
			host = ascii
		}
	}
	if ThisMachine(host) || !ThisMachine(strings.ToLower(strings.TrimRight(host, "."))) {
		return nil
	}
	return fmt.Errorf("%s %w", setting, ErrProxiedLocalhost)
}

// ThisMachine reports whether host, a URL's Hostname, is localhost or a loopback IP address, the two
// that net/http sends past HTTP_PROXY.
func ThisMachine(host string) bool {
	addr, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && addr.IsLoopback()
}
