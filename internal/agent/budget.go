package agent

import "time"

const (
	// Conservative unattended defaults for a -p turn: generous enough for normal coding turns,
	// but finite so broken read/search/tool loops terminate without operator input.
	DefaultBudgetMaxModelRounds       = 40
	DefaultBudgetMaxToolCalls         = 120
	DefaultBudgetMaxRepeatedToolCalls = 8
	DefaultBudgetMaxDuration          = 20 * time.Minute

	// A ticket run's ceiling, for the whole run: the longest successful qwen run took 163 rounds
	// and 29 minutes, and the longest stretch of one without an edit or a new command output 42
	// rounds.
	RunBudgetMaxModelRounds = 300
	RunBudgetMaxDuration    = 2 * time.Hour
	RunBudgetMaxIdleRounds  = 60
)

// repeatWarnAt is the identical call that gets a warning in its result, before the repeat budget
// stops the turn.
const repeatWarnAt = 5

// RoundBudgetReason starts the reason a turn stopped at MaxModelRounds.
const RoundBudgetReason = "model round budget reached"

// TurnBudget bounds an unattended session. Zero fields are disabled, which preserves the
// existing unbounded interactive behavior unless a front-end opts in. MaxModelRounds and
// MaxDuration count from the session's first turn, so a run that takes several turns has one
// ceiling. MaxRepeatedToolCalls counts identical calls since the last edit, and MaxIdleRounds the
// rounds since the last edit or command output not seen before.
type TurnBudget struct {
	MaxModelRounds       int
	MaxToolCalls         int
	MaxRepeatedToolCalls int
	MaxIdleRounds        int
	MaxDuration          time.Duration
}
