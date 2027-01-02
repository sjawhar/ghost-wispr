// Package connend tells the holder of a NATS connection when the connection ends. Package
// nativeclient ends a session's connection by it when the connection closes or reconnects.
//
// It reads the connection's own status events (nats.Conn.StatusChanged), not its closed handler:
// an owner can replace that handler, and NoCallbacksAfterClientClose skips it on the owner's own
// Close, while nats.go sends CLOSED on every close (Conn.close) and RECONNECTING before every
// reconnect, ForceReconnect's included, which reconnects even with AllowReconnect off.
package connend

import "github.com/nats-io/nats.go"

// AtCloseOrReconnect calls ended once, on a goroutine of its own, when conn closes or starts to
// reconnect, whichever comes first. A connection that reconnected before the call, as one whose
// ConnectedCB forces a reconnect can, has ended already.
func AtCloseOrReconnect(conn *nats.Conn, ended func()) {
	events := conn.StatusChanged(nats.CLOSED, nats.RECONNECTING)
	go func() {
		<-events
		conn.RemoveStatusListener(events)
		ended()
	}()
	if conn.IsClosed() || conn.IsReconnecting() || conn.Stats().Reconnects != 0 {
		conn.RemoveStatusListener(events)
	}
}
