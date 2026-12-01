package store

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	writerBatch = 500                    // flush after this many buffered ops
	writerTick  = 200 * time.Millisecond // ...or at least this often
	writerQueue = 4096                   // in-flight ops before we shed load
)

// PostgresRecorder persists ops to Postgres, shared across nodes so catch-up
// works cluster-wide.
//
// Writes never touch the drawing hot path: Record only enqueues, and a single
// background writer batches inserts (unnest of arrays) on a timer. Under
// overload the queue sheds rather than blocking a client: a dropped stroke is
// corrected by the next one, same best-effort stance as delivery.
type PostgresRecorder struct {
	pool   *pgxpool.Pool
	db     execer // what the writer writes through: pool, or a fake in tests
	ctx    context.Context
	ch     chan pgEvent
	limits Limits

	stopOnce sync.Once
	stop     chan struct{} // closed by Close: drain the queue and exit
	done     chan struct{} // closed by the writer once the queue is flushed
}

// execer is the one pgxpool.Pool method the background writer needs.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// SetLimits replaces the size limits. Call once at startup, before serving.
func (p *PostgresRecorder) SetLimits(l Limits) { p.limits = l }

type pgEvent struct {
	board string
	clear bool
	op    []byte
}

// NewPostgres connects, ensures the schema, and starts the background writer.
func NewPostgres(ctx context.Context, dsn string) (*PostgresRecorder, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := ensureSchema(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	p := newRecorder(ctx, pool)
	p.pool = pool
	go p.writer()
	return p, nil
}

func newRecorder(ctx context.Context, db execer) *PostgresRecorder {
	return &PostgresRecorder{
		db:     db,
		ctx:    ctx,
		ch:     make(chan pgEvent, writerQueue),
		limits: DefaultLimits(),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
}

// The total across all boards lives in board_usage under this id. It can
// never clash with a real board: board ids are never empty.
const totalUsageID = ""

// insertSQL stores a batch of ops and keeps board_usage in step, in one
// statement. $1 and $2 are parallel arrays (board id, op). An op is kept only
// while its board stays within $3 ops and $4 bytes and all boards together
// stay within $5 bytes; the rest of the batch is skipped.
const insertSQL = `
WITH incoming AS (
    SELECT b, o, n, octet_length(o) + $6::bigint AS cost
    FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS t(b, o, n)
), ranked AS (
    SELECT i.b, i.o, i.n, i.cost,
           COALESCE(u.ops, 0) + row_number() OVER (PARTITION BY i.b ORDER BY i.n) AS board_ops_after,
           COALESCE(u.bytes, 0) + sum(i.cost) OVER (PARTITION BY i.b ORDER BY i.n) AS board_bytes_after,
           COALESCE((SELECT bytes FROM board_usage WHERE board_id = ''), 0)
               + sum(i.cost) OVER (ORDER BY i.n) AS total_bytes_after
    FROM incoming i
    LEFT JOIN board_usage u ON u.board_id = i.b
), kept AS (
    SELECT b, o, n, cost FROM ranked
    WHERE board_ops_after <= $3 AND board_bytes_after <= $4 AND total_bytes_after <= $5
), stored AS (
    INSERT INTO board_ops (board_id, op)
    SELECT b, o::jsonb FROM kept ORDER BY n
)
INSERT INTO board_usage (board_id, ops, bytes)
SELECT b, count(*), sum(cost) FROM kept GROUP BY b
UNION ALL
SELECT '', count(*), COALESCE(sum(cost), 0) FROM kept HAVING count(*) > 0
ON CONFLICT (board_id) DO UPDATE
SET ops = board_usage.ops + EXCLUDED.ops, bytes = board_usage.bytes + EXCLUDED.bytes`

// clearSQL deletes a board's ops and gives its space back to the total.
const clearSQL = `
WITH gone AS (
    DELETE FROM board_usage WHERE board_id = $1 AND board_id <> '' RETURNING ops, bytes
), wiped AS (
    DELETE FROM board_ops WHERE board_id = $1
)
UPDATE board_usage t SET ops = t.ops - gone.ops, bytes = t.bytes - gone.bytes
FROM gone WHERE t.board_id = ''`

// backfillSQL fills board_usage from an op log that predates it. It does
// nothing once the table has any row.
const backfillSQL = `
WITH per AS (
    INSERT INTO board_usage (board_id, ops, bytes)
    SELECT board_id, count(*), sum(octet_length(op::text) + $1::bigint)
    FROM board_ops
    WHERE NOT EXISTS (SELECT 1 FROM board_usage)
    GROUP BY board_id
    ON CONFLICT (board_id) DO NOTHING
    RETURNING ops, bytes
)
INSERT INTO board_usage (board_id, ops, bytes)
SELECT '', COALESCE(sum(ops), 0), COALESCE(sum(bytes), 0) FROM per
ON CONFLICT (board_id) DO NOTHING`

// insert stores one batch (see insertSQL).
func (p *PostgresRecorder) insert(boards, ops []string) error {
	_, err := p.db.Exec(p.ctx, insertSQL, boards, ops,
		p.limits.MaxBoardOps, p.limits.MaxBoardBytes, p.limits.MaxTotalBytes, int64(opOverhead))
	return err
}

// rejectedByServer reports whether Postgres itself refused the statement (bad
// data, for one), as opposed to the connection failing.
func rejectedByServer(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr)
}

func ensureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS board_ops (
    board_id text   NOT NULL,
    seq      bigserial PRIMARY KEY,
    op       jsonb  NOT NULL
);
CREATE INDEX IF NOT EXISTS board_ops_board_seq ON board_ops (board_id, seq);
ALTER TABLE board_ops ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT now();
CREATE TABLE IF NOT EXISTS boards (
    id         text PRIMARY KEY,
    title      text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS board_usage (
    board_id text   PRIMARY KEY,
    ops      bigint NOT NULL,
    bytes    bigint NOT NULL
);`
	// Nodes start together and may race on CREATE; retry a couple of times.
	var err error
	for i := 0; i < 3; i++ {
		if _, err = pool.Exec(ctx, ddl); err == nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, backfillSQL, int64(opOverhead))
	return err
}

func (p *PostgresRecorder) Record(boardID string, payload []byte) {
	var ev pgEvent
	switch opType(payload) {
	case "add", "erase", "draw":
		// Durable board ops (add object / erase objects / legacy stroke).
		ev = pgEvent{board: boardID, op: cloneBytes(payload)}
	case "clear":
		ev = pgEvent{board: boardID, clear: true}
	default:
		return
	}
	select {
	case p.ch <- ev:
	default:
		// Queue full: shed rather than stall the caller.
	}
}

func (p *PostgresRecorder) writer() {
	ticker := time.NewTicker(writerTick)
	defer ticker.Stop()

	var boards, ops []string
	flush := func() {
		if len(ops) == 0 {
			return
		}
		err := p.insert(boards, ops)
		if err != nil && len(ops) > 1 && rejectedByServer(err) {
			// Postgres refused something in the batch, such as an op it
			// cannot store as jsonb. The batch mixes ops from every board,
			// so store them one at a time and lose only the bad ones.
			lost := 0
			for i := range ops {
				if p.insert(boards[i:i+1], ops[i:i+1]) != nil {
					lost++
				}
			}
			log.Printf("pg flush: batch of %d refused (%v); stored one by one, lost %d", len(ops), err, lost)
		} else if err != nil {
			log.Printf("pg flush (%d ops): %v", len(ops), err)
		}
		boards, ops = boards[:0], ops[:0]
	}

	apply := func(ev pgEvent) {
		if ev.clear {
			flush() // apply pending draws before wiping
			if _, err := p.db.Exec(p.ctx, clearSQL, ev.board); err != nil {
				log.Printf("pg clear %s: %v", ev.board, err)
			}
			return
		}
		boards = append(boards, ev.board)
		ops = append(ops, string(ev.op))
		if len(ops) >= writerBatch {
			flush()
		}
	}

	defer close(p.done)
	for {
		select {
		case ev := <-p.ch:
			apply(ev)
		case <-ticker.C:
			flush()
		case <-p.stop:
			// Shutdown: write everything already queued, then exit.
			for {
				select {
				case ev := <-p.ch:
					apply(ev)
				default:
					flush()
					return
				}
			}
		}
	}
}

func (p *PostgresRecorder) Catchup(boardID string) [][]byte {
	rows, err := p.pool.Query(p.ctx,
		`SELECT op FROM board_ops WHERE board_id=$1 ORDER BY seq`, boardID)
	if err != nil {
		log.Printf("pg catchup %s: %v", boardID, err)
		return nil
	}
	defer rows.Close()

	var out [][]byte
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		out = append(out, raw)
	}
	return out
}

// Close flushes every op already queued, waiting up to ctx's deadline, then
// releases the connection pool. Call it after the WebSocket clients are closed,
// so nothing new is being recorded.
func (p *PostgresRecorder) Close(ctx context.Context) error {
	p.stopOnce.Do(func() { close(p.stop) })
	var err error
	select {
	case <-p.done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if p.pool != nil {
		p.pool.Close()
	}
	return err
}
