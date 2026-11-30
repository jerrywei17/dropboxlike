// Package wire defines the JSON messages of the notification WebSocket
// (design.md §6.1, §6.6). It has no dependencies so the desktop client can
// share it with the server.
package wire

// Path is the WebSocket endpoint of the notify role.
const Path = "/v1/notify"

// Message types.
const (
	TypeSubscribe = "subscribe" // client → server
	TypeChanged   = "changed"   // server → client
	TypePing      = "ping"      // server → client, every PingInterval
	TypeReconnect = "reconnect" // server → client, before shutting down
	TypeError     = "error"     // server → client, e.g. no access to a namespace
)

// CloseTokenExpired is the close code sent when the access token used to
// open the connection expires. Reconnect with a fresh token.
const CloseTokenExpired = 4001

// Message is every message in either direction; unused fields are omitted.
type Message struct {
	Type      string  `json:"type"`
	NSIDs     []int64 `json:"ns_ids,omitempty"`
	NSID      int64   `json:"ns_id,omitempty"`
	LatestSeq int64   `json:"latest_seq,omitempty"`
	Error     string  `json:"error,omitempty"`
}
