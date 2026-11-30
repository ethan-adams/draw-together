// Package protocol checks inbound WebSocket messages before the gateway relays
// or stores them, so one client cannot bloat the op log or send peers junk.
//
// The limits are generous next to what the web client sends (see
// web/src/lib/protocol.ts). They bound the worst case; they are not tuned to
// normal use.
package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
)

// Limits on a single message. MaxMessageBytes is enforced by the WebSocket
// read limit; the rest by Validate.
const (
	// A freehand stroke is sent once, on pointer up, with every sampled point
	// (about 30 to 40 bytes each, one per frame). 512 KiB holds a stroke of
	// roughly 13,000 points, minutes of continuous drawing.
	MaxMessageBytes = 512 << 10

	MaxPoints   = 20000 // points in one stroke
	MaxEraseIDs = 10000 // ids in one erase
	MaxIDLen    = 64    // object ids, client ids
	MaxShortLen = 64    // colors, names, kinds
	MaxTextLen  = 4000  // a text object or a shape label
)

// Kind groups messages by how they are rate limited.
type Kind int

const (
	// Durable ops change the board and are written to the op log.
	Durable Kind = iota
	// Transient messages (cursors) are relayed but never stored.
	Transient
)

var boardIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidBoardID reports whether id is a usable board id: 1 to 64 letters,
// digits, '-' or '_'. Ids made by createBoard always qualify.
func ValidBoardID(id string) bool { return boardIDRe.MatchString(id) }

// message is the union of the fields Validate looks at. Unknown fields are
// ignored, so the client can add optional fields without a server change.
type message struct {
	Type     string   `json:"type"`
	ClientID string   `json:"clientId"`
	Obj      *object  `json:"obj"`
	IDs      []string `json:"ids"`
	Name     string   `json:"name"`
	Color    string   `json:"color"`
}

type object struct {
	ID     string            `json:"id"`
	Kind   string            `json:"kind"`
	Shape  string            `json:"shape"`
	Color  string            `json:"color"`
	Fill   string            `json:"fill"`
	Text   string            `json:"text"`
	Points []json.RawMessage `json:"points"`
	From   *endRef           `json:"from"`
	To     *endRef           `json:"to"`
}

type endRef struct {
	ID string `json:"id"`
}

var (
	errNotJSON   = errors.New("not a JSON object")
	errType      = errors.New("unknown message type")
	errObject    = errors.New("add needs an object with an id and a known kind")
	errTooLong   = errors.New("a field is too long")
	errTooMany   = errors.New("too many items")
	errEraseNone = errors.New("erase needs at least one id")
)

// Validate checks one inbound message and reports its Kind.
func Validate(payload []byte) (Kind, error) {
	var m message
	if err := json.Unmarshal(payload, &m); err != nil {
		return 0, errNotJSON
	}
	if len(m.ClientID) > MaxIDLen {
		return 0, errTooLong
	}
	switch m.Type {
	case "cursor":
		if len(m.Name) > MaxShortLen || len(m.Color) > MaxShortLen {
			return 0, errTooLong
		}
		return Transient, nil
	case "add":
		return Durable, validObject(m.Obj)
	case "erase":
		if len(m.IDs) == 0 {
			return 0, errEraseNone
		}
		if len(m.IDs) > MaxEraseIDs {
			return 0, errTooMany
		}
		for _, id := range m.IDs {
			if id == "" || len(id) > MaxIDLen {
				return 0, errTooLong
			}
		}
		return Durable, nil
	case "clear":
		return Durable, nil
	case "draw":
		// Legacy single stroke segment. The load test and the cross-node
		// check scripts still send it; its size is bounded by the read limit.
		return Durable, nil
	}
	return 0, errType
}

func validObject(o *object) error {
	if o == nil || o.ID == "" {
		return errObject
	}
	switch o.Kind {
	case "stroke", "shape", "connector", "text":
	default:
		return errObject
	}
	if len(o.ID) > MaxIDLen || len(o.Shape) > MaxShortLen || len(o.Color) > MaxShortLen ||
		len(o.Fill) > MaxShortLen || len(o.Text) > MaxTextLen {
		return errTooLong
	}
	if (o.From != nil && len(o.From.ID) > MaxIDLen) || (o.To != nil && len(o.To.ID) > MaxIDLen) {
		return errTooLong
	}
	if len(o.Points) > MaxPoints {
		return errTooMany
	}
	return nil
}
