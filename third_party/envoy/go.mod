module github.com/sjawhar/envoy

go 1.27.5

require (
	cloud.google.com/go/auth v0.24.4
	github.com/coreos/go-oidc/v3 v3.21.0
	github.com/go-jose/go-jose/v4 v4.1.6
	github.com/google/uuid v1.6.0
	github.com/googleapis/enterprise-certificate-proxy v0.3.25
	github.com/nats-io/nats.go v1.56.1-0.20261214110948-3817e088bf1f
	github.com/nats-io/nkeys v0.5.1
	golang.org/x/net v0.65.0
	golang.org/x/oauth2 v0.38.0
	golang.org/x/sync v0.25.0
	golang.org/x/sys v0.51.0
)

require (
	cloud.google.com/go/compute/metadata v0.10.0 // indirect
	github.com/antithesishq/antithesis-sdk-go v0.9.0-default-no-op // indirect
	github.com/google/go-tpm v0.9.8 // indirect
	github.com/googleapis/gax-go/v2 v2.27.0 // indirect
	github.com/klauspost/compress v1.21.0 // indirect
	github.com/minio/highwayhash v1.0.4 // indirect
	github.com/nats-io/jwt/v2 v2.9.1 // indirect
	github.com/nats-io/nats-server/v2 v2.15.4 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	golang.org/x/crypto v0.61.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	google.golang.org/api v0.312.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261110000943-09e21b237f2c // indirect
)

// The fork of ygo keeps the upstream module path. Consume its published tag through a remote
// versioned replacement. Releases are cut on cybermonklabs/ygo with knives as
// release/v1.55.1/<date> on the v1.55.1 series, each tagged v1.55.1-legion.<n>, or
// v1.55.1-legion.<n>.<m> for a repair of that release alone, and never on a personal account.
// RELEASE_NOTES.md in the tagged fork lists the current members and describes their features.
//
// This fork requires github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4 (the fix
// for GO-2026-6278), so the replacement below holds it even though require selects a later version.
// A later gorilla version causes ygo's closing handshake to end on a reset (see the fork's
// RELEASE_NOTES.md).
//
// Runtime constraints relied on by Dispatch:
// - A commit never waits on a room's persistence worker while that worker runs; an update that
//   cannot pass at once queues for a feeder, and a wait on that queue covers only earlier work.
// - A room answers the SyncStep1 of a page that holds nothing in Update frames of about 64 KiB
//   and then a SyncStep2 (stateFrameBytes), which the document sockets' bounds weigh
//   (internal/dispatch/docs/write_queue.go) and the test peer passes frame by frame (docstest's
//   Peer.Answers, from which AnswerDoc builds the state). It answers a page that holds a state
//   with one SyncStep2 of any length: the page's editor reads the document after each frame, and
//   deletes a list item, a table row or a quote whose content the next frame carries.
// - After ygo writes a close frame for a cancel cause, it waits up to 5 s for the WebSocket
//   closing handshake before closing the connection (closeHandshakeTimeout). When a queued-frame
//   write fails while input is still accepted, ygo stops writing and keeps reading for at most
//   5 s (failedWriteReadWait); failed close-frame writes close the connection immediately.
// - Doc.SetJudgedOrigins applies only the origins it selects through a rollback journal and the
//   document's apply check, whose ApplyView.Inserted names what the apply integrated under a
//   parent, so a room judges a page's update by what it inserts
//   (internal/dispatch/docs/page_update_check.go). Doc.SetGuardedParking keeps a judged apply's
//   parked structs out of every state encode until a later commit supplies their predecessors;
//   the landing is judged in its own transaction, reports what it dropped through
//   Doc.OnGuardedRefused, reaches every peer once, and drains the ordinary parked structs it
//   unblocked in its own commit. Server.OnRoomReady runs once persistence is registered, and a
//   PeerClose's Stateless payload goes out before the refusal's SyncStatus and close.
// - Server.OnPeerSend's hook decides when each message to a peer goes: a message waits until the
//   channel the hook returns closes, held messages keep their order and only awareness, Pong and
//   Auth pass them, every close path drops them, and a panic in the hook closes the peer with 4205
//   (internal/dispatch/docs/send_hold.go). Server.AnswerParkedNotApplied answers 0 a frame whose
//   apply leaves part of it past the store, and Server.ResyncPeer asks a peer for its state again
//   (internal/dispatch/docs/parked_resync.go).
// - Under Server.AnswerOnceStored, a frame is answered 1 only once every commit the room made
//   before the answer was decided is stored, numbered from the document's update log under its
//   lock; a frame that only parks is answered as one that commits nothing. The update log also
//   holds a commit whose observer events could not be built, marked LoggedUpdate.Unobserved: no
//   OnUpdate runs for it, so the room's drain queues no store for it and fails the room
//   (internal/dispatch/docs/websocket.go, classifyDrained).
// - What a cut leaves of a text or an array holds about twice its own size at most, and a map holds
//   room only for its own entries. So Doc.HeldBytes and Doc.CutBytes at one moment, with
//   UpdateHeldBytes and the length of each later update, are at least the heap that a document
//   takes, and the limit on open documents charges them (internal/dispatch/docs/roomlimit.go).
// - The rest of a struct that a document holds in part takes the parent of the part it holds, so an
//   open document and a reader of its stored state hold each block in the same place
//   (internal/dispatch/docs/block_rest_page_test.go).
//
// packages/daemon/go.mod, packages/envoy/infra/go.mod and tools/go.mod hold this replace for their
// builds with no workspace; moving the fork's version changes all four lines: Go refuses a
// workspace whose modules disagree on a replace.
replace github.com/reearth/ygo => github.com/cybermonklabs/ygo v1.55.1-legion.43

// The ygo fork's websocket version holds whatever another module of the root go.work requires (the
// daemon's k8s.io/client-go requires a later one). The root go.work holds it for every build in the
// workspace; this line also holds it for release binaries and images built with GOWORK=off.
// The hold ends when a ygo fork release fixes the closing handshake for the later version.
replace github.com/gorilla/websocket => github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4

replace github.com/nats-io/nats-server/v2 => github.com/sjawhar/nats-server/v2 v2.0.0-20261221025907-9e6ca93e0c1f

tool github.com/nats-io/nats-server/v2
