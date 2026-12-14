package exec

// Eval jobs (worker protocol v1 §24, eval.v1): a suite's tasks run with
// and without a skill, each run graded; one record per run.

// KindEval is the eval job kind.
const KindEval = "eval"

// EventEval carries one run's record, or the job's summary at the end.
const EventEval = "eval"

// Eval configurations.
const (
	EvalCandidate = "candidate"
	EvalNone      = "none"
)

// EvalStoppedCostCap and EvalStoppedCancelled are EvalSummary.StoppedBy.
const (
	EvalStoppedCostCap   = "cost_cap"
	EvalStoppedCancelled = "cancelled"
)

// EvalSpec is an eval job's input.
type EvalSpec struct {
	// Suite is the suite file and Artifact the skill dir, both relative to
	// the job's one worktree. Name is the skill's name in skills/<name>/.
	Suite    string `json:"suite"`
	Artifact string `json:"artifact"`
	Name     string `json:"name"`
	// MaxCostUSD is the job's total budget: agent runs plus the judge.
	MaxCostUSD float64 `json:"maxCostUsd"`
	// JudgePrice prices the judge's tokens (the job's model).
	JudgePrice EvalPrice `json:"judgePrice"`
}

// EvalPrice is a model's price per million tokens.
type EvalPrice struct {
	InputPerMTokUSD  float64 `json:"inputPerMTokUsd"`
	OutputPerMTokUSD float64 `json:"outputPerMTokUsd"`
}

// EvalEvent is an eval event's payload: Record or Summary.
type EvalEvent struct {
	Record  *EvalRecord  `json:"record,omitempty"`
	Summary *EvalSummary `json:"summary,omitempty"`
}

// EvalRecord is one graded run.
type EvalRecord struct {
	N            int          `json:"n"`
	Task         string       `json:"task"`
	Config       string       `json:"config"`
	Repeat       int          `json:"repeat"`
	Passed       bool         `json:"passed"`
	Asserts      []EvalAssert `json:"asserts"`
	Turns        int          `json:"turns"`
	CostUSD      float64      `json:"costUsd"`
	JudgeCostUSD float64      `json:"judgeCostUsd"`
	WallMs       int64        `json:"wallMs"`
	InputTokens  int          `json:"inputTokens"`
	OutputTokens int          `json:"outputTokens"`
	// Error is why the agent run failed ("" when it finished).
	Error string `json:"error,omitempty"`
}

// EvalAssert is one assertion's result. Error is set when it could not be
// checked (it then does not pass).
type EvalAssert struct {
	Type   string `json:"type"`
	Pass   bool   `json:"pass"`
	Error  string `json:"error,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// EvalSummary is the job's outcome.
type EvalSummary struct {
	Runs      int               `json:"runs"`
	Total     int               `json:"total"`
	CostUSD   float64           `json:"costUsd"`
	StoppedBy string            `json:"stoppedBy,omitempty"`
	Skipped   []string          `json:"skipped,omitempty"`
	Tasks     []EvalTaskSummary `json:"tasks"`
}

// EvalTaskSummary counts one task's runs in one configuration.
type EvalTaskSummary struct {
	Task   string `json:"task"`
	Config string `json:"config"`
	Runs   int    `json:"runs"`
	Passed int    `json:"passed"`
}
