package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func addOp(id string, pad int) []byte {
	return []byte(fmt.Sprintf(`{"type":"add","obj":{"id":%q,"kind":"shape","pad":%q}}`, id, strings.Repeat("x", pad)))
}

// One board cannot grow without end: past the limits, ops are not stored.
func TestMemoryRecorderCapsOneBoard(t *testing.T) {
	m := NewMemory()
	m.SetLimits(Limits{MaxBoardOps: 5, MaxBoardBytes: 1 << 20, MaxTotalBytes: 1 << 30})
	for i := 0; i < 50; i++ {
		m.Record("room", addOp(fmt.Sprint(i), 10))
	}
	if got := len(m.Catchup("room")); got != 5 {
		t.Fatalf("stored %d ops, want the cap of 5", got)
	}

	m = NewMemory()
	m.SetLimits(Limits{MaxBoardOps: 1000, MaxBoardBytes: 4096, MaxTotalBytes: 1 << 30})
	for i := 0; i < 50; i++ {
		m.Record("room", addOp(fmt.Sprint(i), 1000))
	}
	if got := len(m.Catchup("room")); got != 3 {
		t.Fatalf("stored %d ops of about 1 KiB under a 4 KiB cap, want 3", got)
	}
}

// Spreading ops over many boards does not get around the limit either, and a
// clear gives the space back.
func TestMemoryRecorderCapsAllBoardsTogether(t *testing.T) {
	m := NewMemory()
	m.SetLimits(Limits{MaxBoardOps: 1000, MaxBoardBytes: 1 << 20, MaxTotalBytes: 10 * opCost(addOp("a", 1000))})
	for i := 0; i < 500; i++ {
		m.Record(fmt.Sprintf("room-%d", i), addOp("a", 1000))
	}
	stored := 0
	for i := 0; i < 500; i++ {
		stored += len(m.Catchup(fmt.Sprintf("room-%d", i)))
	}
	if stored != 10 {
		t.Fatalf("stored %d ops across boards, want 10", stored)
	}

	m.Record("late", addOp("a", 1000))
	if len(m.Catchup("late")) != 0 {
		t.Fatal("stored an op while the store was full")
	}
	m.Record("room-0", []byte(`{"type":"clear"}`))
	m.Record("late", addOp("a", 1000))
	if len(m.Catchup("late")) != 1 {
		t.Fatal("a clear did not give space back")
	}
}

func TestMemoryRecorderListIsCapped(t *testing.T) {
	m := NewMemory()
	for i := 0; i < maxListedBoards+50; i++ {
		if _, err := m.CreateBoard(context.Background(), "b"); err != nil {
			t.Fatal(err)
		}
	}
	bs, _ := m.ListBoards(context.Background())
	if len(bs) != maxListedBoards {
		t.Fatalf("listed %d boards, want the cap of %d", len(bs), maxListedBoards)
	}
}

// fakeDB stands in for Postgres. Like jsonb, it refuses a whole statement if
// any op in it contains "poison".
type fakeDB struct {
	mu     sync.Mutex
	stored []string
}

func (f *fakeDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql != insertSQL {
		return pgconn.CommandTag{}, nil
	}
	ops := args[1].([]string)
	for _, op := range ops {
		if strings.Contains(op, "poison") {
			return pgconn.CommandTag{}, &pgconn.PgError{Code: "22P05", Message: "unsupported Unicode escape sequence"}
		}
	}
	f.mu.Lock()
	f.stored = append(f.stored, ops...)
	f.mu.Unlock()
	return pgconn.CommandTag{}, nil
}

// Ops from every board share one batch insert. One op Postgres refuses must
// not take the rest of the batch down with it.
func TestWriterKeepsTheBatchWhenOneOpIsRefused(t *testing.T) {
	db := &fakeDB{}
	p := newRecorder(context.Background(), db)
	go p.writer()

	p.Record("alice", addOp("a1", 0))
	p.Record("mallory", []byte(`{"type":"draw","x":"poison"}`))
	p.Record("bob", addOp("b1", 0))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(db.stored) != 2 {
		t.Fatalf("stored %d ops (%v), want the 2 good ones", len(db.stored), db.stored)
	}
}

// The tests below need a real Postgres. Set DRAW_TEST_POSTGRES_DSN to a
// scratch database to run them; they drop and recreate the tables.
func testPostgres(t *testing.T) *PostgresRecorder {
	t.Helper()
	dsn := os.Getenv("DRAW_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("DRAW_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	p, err := NewPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `TRUNCATE board_ops, board_usage, boards`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	return p
}

// settle waits for the background writer to flush what was recorded.
func settle() { time.Sleep(3 * writerTick) }

func (p *PostgresRecorder) usage(t *testing.T, board string) (ops, bytes int64) {
	t.Helper()
	err := p.pool.QueryRow(context.Background(),
		`SELECT COALESCE(sum(ops), 0), COALESCE(sum(bytes), 0) FROM board_usage WHERE board_id = $1`, board).Scan(&ops, &bytes)
	if err != nil {
		t.Fatal(err)
	}
	return ops, bytes
}

func TestPostgresCapsOneBoardAndAllBoards(t *testing.T) {
	p := testPostgres(t)
	p.SetLimits(Limits{MaxBoardOps: 5, MaxBoardBytes: 1 << 20, MaxTotalBytes: 1 << 30})
	for i := 0; i < 40; i++ {
		p.Record("room", addOp(fmt.Sprint(i), 10))
		if i == 20 {
			settle() // make the cap hold across batches, not just inside one
		}
	}
	settle()
	if got := len(p.Catchup("room")); got != 5 {
		t.Fatalf("stored %d ops, want the cap of 5", got)
	}
	if ops, _ := p.usage(t, "room"); ops != 5 {
		t.Fatalf("usage says %d ops, want 5", ops)
	}

	one := opCost(addOp("a", 1000))
	p.SetLimits(Limits{MaxBoardOps: 1000, MaxBoardBytes: 1 << 20, MaxTotalBytes: 3 * one})
	p.Record("room", []byte(`{"type":"clear"}`))
	settle()
	for i := 0; i < 30; i++ {
		p.Record(fmt.Sprintf("room-%d", i), addOp("a", 1000))
	}
	settle()
	stored := 0
	for i := 0; i < 30; i++ {
		stored += len(p.Catchup(fmt.Sprintf("room-%d", i)))
	}
	if stored != 3 {
		t.Fatalf("stored %d ops across boards, want 3", stored)
	}
	if ops, bytes := p.usage(t, totalUsageID); ops != 3 || bytes != 3*one {
		t.Fatalf("total usage is %d ops and %d bytes, want 3 and %d", ops, bytes, 3*one)
	}

	// Clearing and deleting give space back.
	p.Record("room-0", []byte(`{"type":"clear"}`))
	settle()
	if err := p.DeleteBoard(context.Background(), "room-1"); err != nil {
		t.Fatal(err)
	}
	if ops, bytes := p.usage(t, totalUsageID); ops != 1 || bytes != one {
		t.Fatalf("after a clear and a delete, total usage is %d ops and %d bytes, want 1 and %d", ops, bytes, one)
	}
}

func TestPostgresKeepsTheBatchWhenOneOpIsRefused(t *testing.T) {
	p := testPostgres(t)
	p.Record("alice", addOp("a1", 0))
	p.Record("mallory", []byte(`{"type":"draw","x":"\u0000"}`))
	p.Record("mallory", []byte(`{"type":"draw","x":"\ud800"}`))
	p.Record("bob", addOp("b1", 0))
	settle()
	if a, b := len(p.Catchup("alice")), len(p.Catchup("bob")); a != 1 || b != 1 {
		t.Fatalf("alice has %d ops and bob has %d, want 1 each", a, b)
	}
	if n := len(p.Catchup("mallory")); n != 0 {
		t.Fatalf("stored %d ops Postgres should have refused", n)
	}
}

func TestPostgresBoardStatsAndBackfill(t *testing.T) {
	p := testPostgres(t)
	ctx := context.Background()
	b, err := p.CreateBoard(ctx, "Stats")
	if err != nil {
		t.Fatal(err)
	}
	p.Record(b.ID, addOp("a", 0))
	p.Record(b.ID, addOp("a", 0)) // same object again
	p.Record(b.ID, addOp("b", 0))
	p.Record("someone-elses", addOp("z", 0))
	settle()

	got, err := p.GetBoard(ctx, b.ID)
	if err != nil || got == nil || got.ObjectCount != 2 || got.LastActiveAt == nil {
		t.Fatalf("GetBoard = %+v, %v; want 2 objects and a last-active time", got, err)
	}
	list, err := p.ListBoards(ctx)
	if err != nil || len(list) != 1 || list[0].ObjectCount != 2 {
		t.Fatalf("ListBoards = %+v, %v; want the one board with 2 objects", list, err)
	}

	// An op log from before board_usage existed is counted on startup.
	wantOps, _ := p.usage(t, totalUsageID)
	if _, err := p.pool.Exec(ctx, `TRUNCATE board_usage`); err != nil {
		t.Fatal(err)
	}
	if err := ensureSchema(ctx, p.pool); err != nil {
		t.Fatal(err)
	}
	if ops, _ := p.usage(t, totalUsageID); ops != wantOps || ops != 4 {
		t.Fatalf("backfilled total is %d ops, want %d", ops, wantOps)
	}
	if ops, _ := p.usage(t, b.ID); ops != 3 {
		t.Fatalf("backfilled board has %d ops, want 3", ops)
	}
}
