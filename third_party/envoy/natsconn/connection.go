package natsconn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
)

const ConnectionUnprinted = "the connection failed (its error is not printed, since it can name the server by a piece of a credential)"

const (
	classNameResolution = "name resolution failed"
	classTimedOut       = "timed out"
	classTLS            = "TLS failed"
)

func ConnectionClass(err error) string {
	if err == nil {
		return "unknown"
	}
	text := failureClass(err)
	if errors.Is(err, nats.ErrTLS) {
		if text == "" {
			return nats.ErrTLS.Error()
		}
		return nats.ErrTLS.Error() + ": " + text
	}
	if text != "" {
		return text
	}
	if relayed(err) {
		return err.Error()
	}
	if errors.Is(err, nats.ErrReconnectBufExceeded) {
		return nats.ErrConnectionReconnecting.Error()
	}
	for _, known := range natsErrors {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	_, wraps := err.(interface{ Unwrap() error })
	_, joins := err.(interface{ Unwrap() []error })
	if !wraps && !joins && strings.HasPrefix(err.Error(), rootCertificatePrefix) {
		return ConnectionRootCertificate
	}
	if !wraps && !joins && strings.HasPrefix(err.Error(), "nats: ") {
		return ConnectionProtocolError
	}
	return ConnectionUnprinted
}

const ConnectionProtocolError = "a protocol error from the server"

const ConnectionRootCertificate = "a root certificate the client could not parse"

const rootCertificatePrefix = "nats: failed to parse root certificate from "

var serverRefusals = []string{
	nats.AUTHORIZATION_ERR, nats.AUTHENTICATION_EXPIRED_ERR, nats.AUTHENTICATION_REVOKED_ERR,
	nats.ACCOUNT_AUTHENTICATION_EXPIRED_ERR, nats.MAX_CONNECTIONS_ERR, nats.MAX_ACCOUNT_CONNECTIONS_ERR,
	nats.MAX_SUBSCRIPTIONS_ERR, nats.STALE_CONNECTION, "unknown protocol operation", "maximum control line exceeded",
	"authentication timeout", "maximum payload violation", "failed account registration",
	"connection throttling is active. please try again later.", "secure connection - tls required",
	"invalid subject", "invalid publish subject",
}

func relayed(err error) bool {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		return false
	case interface{ Unwrap() error }:
		server, ok := strings.CutPrefix(err.Error(), nats.ErrPermissionViolation.Error()+": ")
		return e.Unwrap() == nats.ErrPermissionViolation && ok && strings.HasPrefix(strings.ToLower(server), nats.PERMISSIONS_ERR)
	}
	words, ok := strings.CutPrefix(err.Error(), "nats: ")
	if !ok {
		return false
	}
	return slices.Contains(serverRefusals, strings.ToLower(words)) ||
		slices.ContainsFunc(natsErrors, func(known error) bool { return strings.EqualFold(err.Error(), known.Error()) })
}

func ServerPosition(urls []string, connected string) string {
	if strings.TrimSpace(connected) == "" {
		return "unknown: the client no longer reports it"
	}
	if at := ServerIndex(urls, connected); at >= 0 {
		return fmt.Sprintf("%d of %d", at+1, len(urls))
	}
	return fmt.Sprintf("one the cluster advertised, beside the %d configured", len(urls))
}

// ServerIndex is the place in urls of the server whose URL is connected, or -1 where urls does not hold it.
func ServerIndex(urls []string, connected string) int {
	reached, err := url.Parse(connected)
	if err != nil || reached.Host == "" {
		return -1
	}
	return slices.IndexFunc(urls, func(raw string) bool { return sameServer(strings.TrimSpace(raw), reached) })
}

func sameServer(raw string, reached *url.URL) bool {
	if raw == "" {
		return false
	}
	if !strings.Contains(raw, "://") {
		raw = "nats://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Hostname(), reached.Hostname()) {
		return false
	}
	return parsed.Port() == "" || parsed.Port() == reached.Port()
}

func ConnectionError(err error) error {
	if err == nil {
		return nil
	}
	return connectionError{err}
}

type connectionError struct{ err error }

func (e connectionError) Error() string { return ConnectionClass(e.err) }
func (e connectionError) Unwrap() error { return e.err }

func failureClass(err error) string {
	var dns *net.DNSError
	var address *net.AddrError
	var hostname x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var verification *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var timeout interface{ Timeout() bool }
	var errno syscall.Errno
	var op *net.OpError
	switch {
	case errors.As(err, &dns):
		return classNameResolution
	case errors.As(err, &address):
		return "the server's address is no host and port the system can dial"
	case errors.As(err, &hostname), errors.As(err, &authority), errors.As(err, &invalid),
		errors.As(err, &verification), errors.As(err, &record):
		return classTLS
	case errors.As(err, &op) && (op.Op == "remote error" || op.Op == "local error") && op.Err != nil &&
		strings.HasPrefix(op.Err.Error(), "tls: "):
		return op.Op + ": " + op.Err.Error()
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &timeout) && timeout.Timeout():
		return classTimedOut
	case errors.As(err, &errno):
		return errno.Error()
	case errors.Is(err, io.EOF):
		return io.EOF.Error()
	case errors.Is(err, io.ErrUnexpectedEOF):
		return io.ErrUnexpectedEOF.Error()
	case errors.As(err, &op) && strings.HasPrefix(op.Op, "socks"):
		return socksClass(op.Err)
	}
	return ""
}

var socksReplies = []string{
	"general SOCKS server failure", "connection not allowed by ruleset", "network unreachable", "host unreachable",
	"connection refused", "TTL expired", "command not supported", "address type not supported",
}

func socksClass(err error) string {
	if err != nil {
		if reply, ok := strings.CutPrefix(err.Error(), "unknown error "); ok && slices.Contains(socksReplies, reply) {
			return "the SOCKS5 proxy answered " + reply
		}
	}
	return "the SOCKS5 proxy failed the connection"
}

var natsErrors = []error{
	nats.ErrConnectionClosed, nats.ErrConnectionDraining, nats.ErrDrainTimeout, nats.ErrConnectionReconnecting,
	nats.ErrSecureConnRequired, nats.ErrSecureConnWanted, nats.ErrTimeout, nats.ErrBadTimeout,
	nats.ErrAuthorization, nats.ErrAuthExpired, nats.ErrAuthRevoked, nats.ErrPermissionViolation,
	nats.ErrAccountAuthExpired, nats.ErrNoServers, nats.ErrJsonParse, nats.ErrMaxPayload,
	nats.ErrMultipleTLSConfigs, nats.ErrClientCertOrRootCAsRequired, nats.ErrNoInfoReceived, nats.ErrInvalidConnection,
	nats.ErrInvalidContext, nats.ErrNoDeadlineContext, nats.ErrNoEchoNotSupported, nats.ErrUserButNoSigCB,
	nats.ErrNkeyButNoSigCB, nats.ErrNoUserCB, nats.ErrNkeyAndUser, nats.ErrNkeysNotSupported,
	nats.ErrStaleConnection, nats.ErrTokenAlreadySet, nats.ErrUserInfoAlreadySet, nats.ErrDisconnected,
	nats.ErrHeadersNotSupported, nats.ErrMaxConnectionsExceeded, nats.ErrMaxAccountConnectionsExceeded,
	nats.ErrConnectionNotTLS, nats.ErrMaxSubscriptionsExceeded, nats.ErrWebSocketHeadersAlreadySet,
	nats.ErrServerNotInPool, nats.ErrMixingWebsocketSchemes, nats.ErrSlowConsumer,
	nats.ErrBadHeaderMsg, nats.ErrConsumerNotActive, nats.ErrNoResponders,
}

const ReconnectErrorInterval = time.Minute
