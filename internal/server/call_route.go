package server

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// callReadLimit bounds one message of the call bridge (C2): a frame is under
// 1 KB, a control message a few.
const callReadLimit = 64 << 10

// callUpgrader takes the call bridge's socket with no compression: its
// frames are PCM, which barely shrinks, and the link's delay counts. Every
// origin passes here: originPolicy.guard has already refused a handshake
// from another site's page, and the bridge sends no Origin.
var callUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// CallBridge is a client of /call: the account its ID token named, and
// whether the table gives that account the call preference.
type CallBridge struct {
	Account   string
	Preferred bool
}

// callSocket serves /call to one bridge at a time. A bridge whose account
// has the call preference (the call pool's) takes /call from a holder
// without it (the test pool's), whose link closes first. A bridge of the
// account that holds /call takes it from that account's earlier connection
// once the link has heard nothing on it for the bound that counts it down
// (ControlHooks.CallSilent): the Pi still holds it after a loss only the
// bridge saw. Before that the dial comes from another instance of the pool,
// whose link must not end this one's. Any other client while one holds
// /call gets 409.
type callSocket struct {
	controls *ControlHooks
	authz    *Authorizer
	logger   *slog.Logger

	mu     sync.Mutex
	holder *callHolder
}

// callHolder is the bridge that holds /call: cancel ends its link, and done
// closes once its link has ended.
type callHolder struct {
	bridge CallBridge
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// registerCallRoute serves GET /call, the call bridge's link (C2). The
// authorizer has already admitted only an account of the table's call rows;
// the route takes that principal from the request (PrincipalFrom), and the
// call preference from the same table. ServeCall is read at each request, as
// the hooks may be set after the handler is built.
func registerCallRoute(mux routeMux, controls *ControlHooks, authz *Authorizer, logger *slog.Logger) {
	s := &callSocket{controls: controls, authz: authz, logger: logger}
	mux.HandleFunc("GET "+callRoute, s.serve)
}

func (s *callSocket) serve(w http.ResponseWriter, r *http.Request) {
	var serve func(context.Context, *websocket.Conn, CallBridge)
	if s.controls != nil {
		serve = s.controls.ServeCall
	}
	if serve == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "this unit runs no call link")
		return
	}
	p, ok := PrincipalFrom(r.Context())
	if !ok || p.Kind != config.PrincipalAccount {
		writeJSONError(w, http.StatusForbidden, "this caller may not use this route")
		return
	}
	if !isCallHandshake(r) {
		writeJSONError(w, http.StatusBadRequest, "/call takes a WebSocket handshake alone")
		return
	}
	bridge := CallBridge{Account: p.Name, Preferred: s.authz.callPreferred(p.Name)}
	h, holder, err := s.take(r.Context(), bridge)
	if err != nil {
		return // the bridge gave up before /call was free, and reads no answer
	}
	if h == nil {
		s.logger.Info(fmt.Sprintf("CALL-REFUSED bridge=%s holder=%s status=409", LogName(bridge.Account), LogName(holder.Account)))
		writeJSONError(w, http.StatusConflict, "another call bridge holds /call")
		return
	}
	defer s.release(h)
	conn, err := callUpgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn("call socket upgrade failed", "operation", "call_upgrade", "error", err)
		return
	}
	conn.SetReadLimit(callReadLimit)
	serve(h.ctx, conn, bridge)
}

// isCallHandshake reports whether r is a WebSocket handshake callUpgrader
// takes: a GET with the upgrade's headers, version 13 and a key of 16 bytes.
// Anything else, such as a HEAD, which the route's GET pattern matches too,
// gets 400 before it can take /call from its holder.
func isCallHandshake(r *http.Request) bool {
	key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-Websocket-Key"))
	return r.Method == http.MethodGet && websocket.IsWebSocketUpgrade(r) &&
		strings.TrimSpace(r.Header.Get("Sec-Websocket-Version")) == "13" && err == nil && len(key) == 16
}

// take makes bridge the holder of /call, and returns it, once the holder
// before it, which it may take /call from (mayTake), has ended; or returns
// nil and the bridge that holds /call. A bridge holds /call from the moment
// it takes it, so a third client meanwhile gets 409; and the link serves one
// bridge at a time, since the old holder's link closes as soon as its
// context ends. The wait for the old holder ends with ctx, the bridge's
// request, with ctx's error: the new holder then keeps /call until the old
// holder's link has ended, and frees it.
func (s *callSocket) take(ctx context.Context, bridge CallBridge) (*callHolder, CallBridge, error) {
	s.mu.Lock()
	old := s.holder
	if old != nil && !s.mayTake(old.bridge, bridge) {
		s.mu.Unlock()
		return nil, old.bridge, nil
	}
	hctx, cancel := context.WithCancel(ctx)
	h := &callHolder{bridge: bridge, ctx: hctx, cancel: cancel, done: make(chan struct{})}
	s.holder = h
	s.mu.Unlock()
	if old != nil {
		s.logger.Info(fmt.Sprintf("CALL-TAKEN bridge=%s from=%s", LogName(bridge.Account), LogName(old.bridge.Account)))
		old.cancel()
		select {
		case <-old.done:
		case <-ctx.Done():
			go func() {
				<-old.done
				s.release(h)
			}()
			return nil, CallBridge{}, ctx.Err()
		}
	}
	return h, CallBridge{}, nil
}

// mayTake reports whether bridge takes /call from holder: from a holder of
// its own account whose link has gone silent (CallSilent, silent when nil),
// and, as a preferred bridge, from a holder without the preference. Two
// preferred accounts would take it from each other at each dial, so neither
// takes it from the other.
func (s *callSocket) mayTake(holder, bridge CallBridge) bool {
	if holder.Account == bridge.Account {
		return s.controls.CallSilent == nil || s.controls.CallSilent()
	}
	return bridge.Preferred && !holder.Preferred
}

// release ends h's hold of /call.
func (s *callSocket) release(h *callHolder) {
	h.cancel()
	s.mu.Lock()
	if s.holder == h {
		s.holder = nil
	}
	s.mu.Unlock()
	close(h.done)
}
