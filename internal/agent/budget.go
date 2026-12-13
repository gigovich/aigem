package agent

import (
	"regexp"
	"time"
)

const (
	// Conservative unattended defaults for a -p turn: generous enough for normal coding turns,
	// but finite so broken read/search/tool loops terminate without operator input.
	DefaultBudgetMaxModelRounds       = 40
	DefaultBudgetMaxToolCalls         = 120
	DefaultBudgetMaxRepeatedToolCalls = 8
	DefaultBudgetMaxDuration          = 20 * time.Minute

	// A ticket run's turn: budget stops are not continued, so this is the run's ceiling until a
	// person replies. The longest successful qwen run took 163 rounds and 29 minutes, and its
	// longest stretch without an edit 66 rounds (a run without bash has only edits for progress).
	// In the lean-harness long gate the longest passing run took 110 rounds and 29 minutes, with
	// at most 33 rounds without progress, so the limits stay at well over twice that.
	RunBudgetMaxModelRounds = 300
	RunBudgetMaxDuration    = 2 * time.Hour
	RunBudgetMaxIdleRounds  = 100
)

// digits matches the numbers in a command's output: timings, counts and dates.
var digits = regexp.MustCompile(`\d+`)

// TurnBudget bounds one user turn. Zero fields are disabled, which preserves the existing
// unbounded interactive behavior unless a front-end opts in. MaxRepeatedToolCalls counts identical
// calls since the last new edit, and MaxIdleRounds the rounds since the last new edit or command
// output.
type TurnBudget struct {
	MaxModelRounds       int
	MaxToolCalls         int
	MaxRepeatedToolCalls int
	MaxIdleRounds        int
	MaxDuration          time.Duration
}
