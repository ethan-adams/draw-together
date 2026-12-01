package store

// Limits bound how much drawing history the store keeps. Without them the op
// log grows for as long as anyone keeps sending, on any number of boards,
// until the disk (Postgres) or the memory (in-process) of the machine is gone.
//
// An op that would go over a limit is not stored. It is still relayed to the
// people on the board, the same best-effort stance as the rest of the store.
// Clearing a board gives its space back.
type Limits struct {
	// MaxBoardOps and MaxBoardBytes bound one board. A joining client is sent
	// the whole board, so this is also the most one join can cost.
	MaxBoardOps   int
	MaxBoardBytes int64
	// MaxTotalBytes bounds every board together.
	MaxTotalBytes int64
}

// DefaultLimits is 20,000 ops and 8 MiB per board, 1 GiB in total.
func DefaultLimits() Limits {
	return Limits{MaxBoardOps: 20000, MaxBoardBytes: 8 << 20, MaxTotalBytes: 1 << 30}
}

// opOverhead is charged on top of an op's own size, so a flood of tiny ops
// (which cost a row each) runs into the byte limits too.
const opOverhead = 64

func opCost(payload []byte) int64 { return int64(len(payload)) + opOverhead }

// maxListedBoards caps how many boards ListBoards returns.
const maxListedBoards = 200
