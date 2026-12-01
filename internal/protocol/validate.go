// Package protocol checks inbound WebSocket messages before the gateway relays
// or stores them, so one client cannot bloat the op log or send peers junk.
//
// The limits are generous next to what the web client sends (see
// web/src/lib/protocol.ts). They bound the worst case; they are not tuned to
// normal use.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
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

// object lists every field the web client reads from a scene object, with the
// type the client expects. A field of the wrong type fails decoding, so peers
// never receive, say, a number where the canvas calls a string method. The
// canvas redraws from stored objects on every frame, so one such object would
// stop the board from drawing for everyone who opens it.
type object struct {
	ID     string   `json:"id"`
	Kind   string   `json:"kind"`
	Shape  string   `json:"shape"`
	Color  string   `json:"color"`
	Fill   string   `json:"fill"`
	Text   *string  `json:"text"`
	Points []point  `json:"points"`
	From   *endRef  `json:"from"`
	To     *endRef  `json:"to"`
	X      *float64 `json:"x"`
	Y      *float64 `json:"y"`
	W      *float64 `json:"w"`
	H      *float64 `json:"h"`
	X1     *float64 `json:"x1"`
	Y1     *float64 `json:"y1"`
	X2     *float64 `json:"x2"`
	Y2     *float64 `json:"y2"`
	Width  *float64 `json:"width"`
	Size   *float64 `json:"size"`
	Z      *float64 `json:"z"`
	Arrow  *bool    `json:"arrow"`
}

type point struct {
	X *float64 `json:"x"`
	Y *float64 `json:"y"`
}

type endRef struct {
	ID string `json:"id"`
}

var (
	errNotJSON   = errors.New("not a JSON object")
	errNotText   = errors.New("not valid UTF-8, or has a NUL escape")
	errShape     = errors.New("object is missing a field its kind needs")
	errType      = errors.New("unknown message type")
	errObject    = errors.New("add needs an object with an id and a known kind")
	errTooLong   = errors.New("a field is too long")
	errTooMany   = errors.New("too many items")
	errEraseNone = errors.New("erase needs at least one id")
)

// nulEscape is how JSON spells a NUL character inside a string.
var nulEscape = []byte(`\u0000`)

// Validate checks one inbound message and reports its Kind.
func Validate(payload []byte) (Kind, error) {
	kind, _, err := Inspect(payload)
	return kind, err
}

// Inspect checks one inbound message. It reports its Kind and the client id
// the message claims to come from ("" if it names none).
func Inspect(payload []byte) (Kind, string, error) {
	// Postgres stores ops as jsonb, which refuses both of these. Go's decoder
	// accepts them, so without this check they would be relayed and then fail
	// to store.
	if !utf8.Valid(payload) || bytes.Contains(payload, nulEscape) {
		return 0, "", errNotText
	}
	var m message
	if err := json.Unmarshal(payload, &m); err != nil {
		return 0, "", errNotJSON
	}
	if len(m.ClientID) > MaxIDLen {
		return 0, "", errTooLong
	}
	switch m.Type {
	case "cursor":
		if len(m.Name) > MaxShortLen || len(m.Color) > MaxShortLen {
			return 0, "", errTooLong
		}
		return Transient, m.ClientID, nil
	case "add":
		return Durable, m.ClientID, validObject(m.Obj)
	case "erase":
		if len(m.IDs) == 0 {
			return 0, "", errEraseNone
		}
		if len(m.IDs) > MaxEraseIDs {
			return 0, "", errTooMany
		}
		for _, id := range m.IDs {
			if id == "" || len(id) > MaxIDLen {
				return 0, "", errTooLong
			}
		}
		return Durable, m.ClientID, nil
	case "clear":
		return Durable, m.ClientID, nil
	case "draw":
		// Legacy single stroke segment. The load test and the cross-node
		// check scripts still send it; its size is bounded by the read limit.
		return Durable, m.ClientID, nil
	}
	return 0, "", errType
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
		len(o.Fill) > MaxShortLen || (o.Text != nil && len(*o.Text) > MaxTextLen) {
		return errTooLong
	}
	if (o.From != nil && len(o.From.ID) > MaxIDLen) || (o.To != nil && len(o.To.ID) > MaxIDLen) {
		return errTooLong
	}
	if len(o.Points) > MaxPoints {
		return errTooMany
	}
	// The fields the canvas reads without checking: a stroke's point list and
	// each point's coordinates, and a text object's string.
	switch o.Kind {
	case "stroke":
		if o.Points == nil {
			return errShape
		}
	case "text":
		if o.Text == nil {
			return errShape
		}
	}
	for _, p := range o.Points {
		if p.X == nil || p.Y == nil {
			return errShape
		}
	}
	return nil
}
