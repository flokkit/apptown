package workflowexec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flokkit/apptown/internal/apptown/verification"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/fault"
	"github.com/flokkit/apptown/internal/fix"
	"github.com/flokkit/apptown/internal/ids"
)

// ScopeResult is feedback on one commit, never evidence for a gate.
type ScopeResult struct {
	Commit string             `json:"commit"`
	Status workflow.StepState `json:"status"`
	Brief  string             `json:"brief"`
	Reason string             `json:"reason"`
	Facts  string             `json:"facts"`
}

type scopeProgressKey struct{}

// WithScopeProgress observes feedback phases without recording run evidence.
// The callback runs synchronously on the caller's goroutine.
func WithScopeProgress(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, scopeProgressKey{}, report)
}

func scopePhase(ctx context.Context, phase string) {
	if report, ok := ctx.Value(scopeProgressKey{}).(func(string)); ok {
		report(phase)
	}
}

// Scope applies the run's admitted routine judgement to a named change commit.
// Feedback has one 60-second budget for repository and registry lookups and the
// model call. Model slot admission pauses that budget and reports queue progress.
// Cancellation stops the assessment; a late answer cannot become a verdict.
// It changes no step, event, proposal or hold. The final routine judges again.
func (a *commands) Scope(ctx context.Context, runID ids.ID, commit string) (ScopeResult, error) {
	limit := a.scopeLimit
	if limit == 0 {
		limit = 60 * time.Second
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type phaseEvent struct {
		line         string
		admission    int // 1 pauses the budget; -1 resumes it
		acknowledged chan struct{}
	}
	// Acknowledge budget changes before admission can block or execution resume.
	phases := make(chan phaseEvent)
	send := func(event phaseEvent) {
		event.acknowledged = make(chan struct{})
		select {
		case phases <- event:
		case <-ctx.Done():
			return
		}
		select {
		case <-event.acknowledged:
		case <-ctx.Done():
		}
	}
	type answer struct {
		result ScopeResult
		err    error
	}
	done := make(chan answer, 1)
	work := WithScopeProgress(ctx, func(line string) { send(phaseEvent{line: "checking " + line}) })
	work = verification.WithCheckProgress(work, func(line string) { scopePhase(work, line) })
	work = verification.WithModelSlotProgress(work, func() func() {
		send(phaseEvent{admission: 1})
		return func() { send(phaseEvent{admission: -1, line: "checking model rubric"}) }
	}, func(ahead int) { send(phaseEvent{line: fmt.Sprintf("waiting for a model slot (%d ahead)", ahead)}) })
	timer := time.NewTimer(limit)
	defer timer.Stop()
	remaining, activeSince := limit, a.now()
	timeout := timer.C

	go func() { out, err := a.scope(work, runID, commit); done <- answer{out, err} }()
	phase := "checking run settings"
	expired := func() error {
		return fault.Wrap(fault.Unavailable, fmt.Errorf("could not assess: %s did not answer in %gs", strings.TrimPrefix(phase, "checking "), limit.Seconds()))
	}
	budgetSpent := func() bool { return timeout != nil && a.now().Sub(activeSince) >= remaining }
	for {
		select {
		case event := <-phases:
			if budgetSpent() {
				return ScopeResult{}, expired()
			}
			switch event.admission {
			case 1:
				timer.Stop()
				remaining -= a.now().Sub(activeSince)
				timeout = nil
			case -1:
				activeSince = a.now()
				timer.Reset(remaining)
				timeout = timer.C
			}
			if event.line != "" {
				phase = event.line
				scopePhase(ctx, event.line)
			}
			close(event.acknowledged)
		case out := <-done:
			if budgetSpent() {
				return ScopeResult{}, expired()
			}
			if ctx.Err() == nil {
				return out.result, out.err
			}
		case <-timeout:
			return ScopeResult{}, expired()
		case <-ctx.Done():
			return ScopeResult{}, ctx.Err()
		}
	}
}

func (a *commands) scope(ctx context.Context, runID ids.ID, commit string) (ScopeResult, error) {
	var out ScopeResult
	run, err := workflow.ReadRunIn(ctx, a.db, runID)
	if err != nil {
		return out, err
	}
	spec, err := run.Definition()
	if err != nil {
		return out, err
	}
	var name, rubric string
	for _, stage := range spec.Stages {
		for _, step := range append(stage.OnEnter, stage.Steps...) {
			if step.Uses == RoutineKind {
				name = step.Name
				rubric, _ = step.With["rubric"].(string)
			}
		}
	}
	if name == "" {
		return out, fault.Wrap(fault.NotFound, fmt.Errorf("this run has no routine step"))
	}
	kind, err := routineKind(run)
	if err != nil {
		return out, err
	}
	ch, err := workflow.ReadChangeIn(ctx, a.db, run.ChangeID)
	if err != nil {
		return out, err
	}
	if commit == "" {
		return out, fault.Wrap(fault.Invalid, fmt.Errorf("commit is required"))
	}
	scopePhase(ctx, "committed source")
	repo, sha, _, err := verification.CheckedCommit(ctx, a.db, a.cfg.DataDir, ch, verification.Selection{Commit: commit})
	if err != nil {
		return out, err
	}
	out.Commit = sha
	if kind.Classifier == fix.AdoptClassifier {
		out.Status, out.Reason = workflow.StatusNotApplicable, "dependency settings do not apply to this run"
		return out, nil
	}
	if kind.Classifier != fix.UpdateClassifier {
		return out, fmt.Errorf("unsupported fix classifier %q", kind.Classifier)
	}
	p, err := a.prepareScope(ctx, run, repo, sha)
	if err != nil {
		return out, err
	}
	out.Brief = p.Brief
	j := p.Early
	if j == nil {
		judged, err := a.judgeScope(ctx, run, name, rubric, p)
		if err != nil {
			return out, err
		}
		j = &judged
	}
	if j.Unreadable {
		return out, fault.Wrap(fault.Invalid, fmt.Errorf("%s", j.Reason))
	}
	if j.Status == workflow.StatusError {
		return out, fault.Wrap(fault.Unavailable, fmt.Errorf("%s", j.Reason))
	}
	out.Status, out.Reason, out.Facts = j.Status, j.Reason, j.Facts
	return out, nil
}
