package workerproto

// CapEvalV1: the worker runs eval jobs (§24). A server offers kind "eval"
// only to a worker that lists it.
const CapEvalV1 = "eval.v1"

// Eval declines and job reasons (§24).
const (
	DetailEvalOff      = "eval jobs are off (policy)"
	DetailEvalNeedsKey = "eval needs claude with an API key"
	ReasonBadSuite     = "bad_suite"
)
