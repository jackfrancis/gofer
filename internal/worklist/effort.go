package worklist

import (
	"context"
	"time"
)

// Reasoning-effort levels: how hard the model works on a turn. They are gofer's own
// names; each connection maps them to what its models accept (config.AIConnection's
// Effort), and a model it maps nothing for is sent no effort. config.EffortMedium and
// config.EffortMax must equal these.
const (
	// EffortMedium is a Discuss turn's default: a faster answer, which usually builds
	// on a thread where a review already did the heavy reading.
	EffortMedium = "medium"
	// EffortMax is a review's level (a first review, a re-review, a blind 2nd opinion,
	// a review draft), and what the user can ask for on a Discuss turn.
	EffortMax = "max"
)

// ValidEffort reports whether level is one of gofer's effort levels.
func ValidEffort(level string) bool { return level == EffortMedium || level == EffortMax }

// EffortLevel is the effort a run answers the turn at: the level the user asked for
// (Effort), or else the turn kind's: EffortMax for a review request (a 2nd opinion
// included) and a draft-review request, EffortMedium for everything else (a Discuss
// turn, a consensus synthesis, which only compares the reviews it is handed).
func (m Message) EffortLevel() string {
	if ValidEffort(m.Effort) {
		return m.Effort
	}
	switch m.Kind {
	case KindReviewRequest, KindDraftReviewRequest:
		return EffortMax
	}
	return EffortMedium
}

type effortKey struct{}

// WithEffort returns ctx carrying the effort level a run's model calls for one turn
// are made at. The models that answer a turn (the converser and the review drafter)
// read it with EffortFrom; ranking, research and the turn reading never do.
func WithEffort(ctx context.Context, level string) context.Context {
	return context.WithValue(ctx, effortKey{}, level)
}

// EffortFrom returns the effort level ctx carries, or "" for none.
func EffortFrom(ctx context.Context) string {
	level, _ := ctx.Value(effortKey{}).(string)
	if !ValidEffort(level) {
		return ""
	}
	return level
}

type answerReservedKey struct{}

// WithAnswerReserved marks ctx as one whose deadline already leaves the time a turn's
// answer needs (the converser's tool deadline): a tool running under it may spend up
// to that deadline, and reserves nothing more for the answer, which would count the
// reserve twice.
func WithAnswerReserved(ctx context.Context) context.Context {
	return context.WithValue(ctx, answerReservedKey{}, true)
}

// AnswerReserved reports whether ctx's deadline already leaves the answer's time
// (WithAnswerReserved).
func AnswerReserved(ctx context.Context) bool {
	v, _ := ctx.Value(answerReservedKey{}).(bool)
	return v
}

type runDeadlineKey struct{}

// WithRunDeadline records ctx's deadline as the run's own, so a model call made under
// a stage context that already ends earlier (a pass that keeps time back for its
// write-back) can still tell how long the run has: the call reserves the time to post
// its result against the run's deadline, never again against the stage's
// (llm.callContext). The runtime calls it once, at the top of a run (agent.Run).
// Without a deadline it returns ctx unchanged.
func WithRunDeadline(ctx context.Context) context.Context {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, runDeadlineKey{}, deadline)
}

// RunDeadline returns the run's deadline WithRunDeadline recorded on ctx.
func RunDeadline(ctx context.Context) (time.Time, bool) {
	d, ok := ctx.Value(runDeadlineKey{}).(time.Time)
	return d, ok
}
