package protocol

import (
	"fmt"
	"strings"
	"testing"
)

func TestValidateAcceptsWhatTheClientSends(t *testing.T) {
	cases := map[string]Kind{
		`{"type":"cursor","clientId":"abc","x":1,"y":2,"color":"#2f9e63","name":"Swift Fox"}`:                                Transient,
		`{"type":"add","clientId":"abc","obj":{"id":"o1","kind":"stroke","color":"ink","width":4,"points":[{"x":0,"y":0}]}}`: Durable,
		`{"type":"add","obj":{"id":"s1","kind":"shape","shape":"rect","x":0,"y":0,"w":10,"h":10,"text":"Auth"}}`:             Durable,
		`{"type":"add","obj":{"id":"c1","kind":"connector","from":{"id":"s1"},"to":{"id":"s2"},"arrow":true}}`:               Durable,
		`{"type":"add","obj":{"id":"t1","kind":"text","text":"hello","size":18}}`:                                            Durable,
		`{"type":"erase","ids":["o1","s1"]}`:                            Durable,
		`{"type":"clear"}`:                                              Durable,
		`{"type":"draw","t":1,"from":{"x":0,"y":0},"to":{"x":1,"y":1}}`: Durable, // load test format
	}
	for msg, want := range cases {
		got, err := Validate([]byte(msg))
		if err != nil {
			t.Errorf("%s: unexpected error %v", msg, err)
		} else if got != want {
			t.Errorf("%s: kind %v, want %v", msg, got, want)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	long := strings.Repeat("x", MaxTextLen+1)
	manyPoints := "[" + strings.TrimSuffix(strings.Repeat(`{"x":0,"y":0},`, MaxPoints+1), ",") + "]"
	manyIDs := `["` + strings.Repeat(`a","`, MaxEraseIDs) + `a"]`
	cases := []string{
		`not json`,
		`[1,2,3]`,
		`{"type":"hello"}`, // server-only
		`{"type":"surprise"}`,
		`{"type":"add"}`,
		`{"type":"add","obj":{"kind":"stroke"}}`,
		`{"type":"add","obj":{"id":"o1","kind":"script"}}`,
		fmt.Sprintf(`{"type":"add","obj":{"id":"t1","kind":"text","text":%q}}`, long),
		fmt.Sprintf(`{"type":"add","obj":{"id":"o1","kind":"stroke","points":%s}}`, manyPoints),
		fmt.Sprintf(`{"type":"add","obj":{"id":%q,"kind":"shape"}}`, strings.Repeat("i", MaxIDLen+1)),
		`{"type":"erase","ids":[]}`,
		`{"type":"erase","ids":[""]}`,
		fmt.Sprintf(`{"type":"erase","ids":%s}`, manyIDs),
		fmt.Sprintf(`{"type":"cursor","name":%q}`, strings.Repeat("n", MaxShortLen+1)),
	}
	for _, msg := range cases {
		if _, err := Validate([]byte(msg)); err == nil {
			short := msg
			if len(short) > 80 {
				short = short[:80] + "..."
			}
			t.Errorf("accepted %s", short)
		}
	}
}

// Each of these was accepted, stored, and replayed to every visitor. The web
// client reads the missing or mistyped field on every frame, so the board
// stopped drawing for everyone.
func TestValidateRejectsObjectsTheCanvasCannotDraw(t *testing.T) {
	cases := []string{
		`{"type":"add","obj":{"id":"a","kind":"text"}}`,
		`{"type":"add","obj":{"id":"a","kind":"text","text":null}}`,
		`{"type":"add","obj":{"id":"a","kind":"text","text":7}}`,
		`{"type":"add","obj":{"id":"a","kind":"stroke"}}`,
		`{"type":"add","obj":{"id":"a","kind":"stroke","points":null}}`,
		`{"type":"add","obj":{"id":"a","kind":"stroke","points":[null,null]}}`,
		`{"type":"add","obj":{"id":"a","kind":"stroke","points":[{"x":1},{"y":2}]}}`,
		`{"type":"add","obj":{"id":"a","kind":"stroke","points":[{"x":"1","y":"2"}]}}`,
		`{"type":"add","obj":{"id":"a","kind":"stroke","points":{"length":2}}}`,
		`{"type":"add","obj":{"id":"a","kind":"shape","text":{"split":1}}}`,
		`{"type":"add","obj":{"id":"a","kind":"shape","x":"left"}}`,
		`{"type":"add","obj":{"id":"a","kind":"connector","from":"s1"}}`,
	}
	for _, msg := range cases {
		if _, err := Validate([]byte(msg)); err == nil {
			t.Errorf("accepted %s", msg)
		}
	}
}

// Postgres jsonb refuses a NUL escape and invalid UTF-8. One such op used to
// fail the whole batch insert it shared with other boards' ops.
func TestValidateRejectsWhatPostgresCannotStore(t *testing.T) {
	cases := []string{
		`{"type":"draw","x":"\u0000"}`,
		"{\"type\":\"draw\",\"x\":\"\xff\xfe\"}",
	}
	for _, msg := range cases {
		if _, err := Validate([]byte(msg)); err == nil {
			t.Errorf("accepted %q", msg)
		}
	}
}

func TestInspectReportsTheClaimedClientID(t *testing.T) {
	_, id, err := Inspect([]byte(`{"type":"cursor","clientId":"abc","x":1,"y":2}`))
	if err != nil || id != "abc" {
		t.Fatalf("got id %q, err %v", id, err)
	}
}

func TestValidBoardID(t *testing.T) {
	for _, id := range []string{"default", "system-design-auth-33e0bba2", "scratch-a1b2c3", "room_7"} {
		if !ValidBoardID(id) {
			t.Errorf("%q should be valid", id)
		}
	}
	for _, id := range []string{"", "has space", "slash/x", "../etc", "ünïcode", strings.Repeat("a", 65)} {
		if ValidBoardID(id) {
			t.Errorf("%q should be invalid", id)
		}
	}
}
