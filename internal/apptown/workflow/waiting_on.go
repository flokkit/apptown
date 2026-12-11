package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/flokkit/apptown/internal/access"
	"github.com/flokkit/apptown/internal/apptown/identity"
	"github.com/flokkit/apptown/internal/apptown/workflow/internal/workflowsql"
	"github.com/flokkit/apptown/internal/ids"
)

// slotQueue is the model-capacity wait for one identified step attempt.
type slotQueue struct {
	Binding string `json:"binding"`
	Ahead   int    `json:"ahead"`
	Says    string `json:"says"`
}

// NeedsPerson is conservative: unrecognised attention never disappears into upkeep.
func (w WaitingOn) NeedsPerson() bool {
	switch w.Kind {
	case "work", "chat", "queued", "closed", "resource":
		return false
	default:
		return true
	}
}

// WaitingOn describes attention, after workflow classification. It is not a
// lifecycle or permission to execute an act; commands check current authority.
type WaitingOn struct {
	PersonNeeded bool       `json:"needsPerson"`
	Queue        *slotQueue `json:"queue,omitempty"`
	Kind         string     `json:"kind"`
	Run          ids.ID     `json:"run"`
	Step         ids.ID     `json:"step"`
	Attempt      int64      `json:"attempt,omitempty"`
	Checks       int        `json:"checks"`
	Who          []decider  `json:"who"`
	You          string     `json:"you"`
	Says         string     `json:"says"`
	Tone         string     `json:"tone"`
}

// decider retains whether an effective approval expression names a person,
// group or role. Name retains the expression without its kind prefix; roles
// also carry the title from the role catalog for display.
type decider struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
}

func unknownWaitingOn() WaitingOn {
	return WaitingOn{PersonNeeded: true, Kind: "unknown", You: "unknown", Says: "unknown", Tone: "unknown", Who: []decider{}}
}

func checkHold(s workflowActivityStep) bool {
	return (s.state == StatusFail || s.state == StatusError) && s.kind != "approval" && s.kind != "policy/current" && s.kind != "scm/merged"
}

// waitingOn applies lifecycle and classification precedence before wording it.
func waitingOn(ch *Change, d *RunSnapshot) (w WaitingOn) {
	defer func() { w.PersonNeeded = w.NeedsPerson() }()
	w = WaitingOn{Kind: "chat", You: "no", Who: []decider{}, Tone: "neutral"}
	if ch != nil && ch.State.Closed() {
		w.Kind = "closed"
		return sayWaitingOn(w, Activity{}, ch)
	}
	if d != nil && d.Run.Status != RunRunning && !d.LandingQueued && ch == nil {
		w.Kind, w.Says = "closed", "finished"
		if d.Run.Status != RunDone {
			w.Says = d.Run.Status.String()
		}
		return w
	}
	if d == nil || d.Run.Status != RunRunning && !d.LandingQueued {
		return sayWaitingOn(w, Activity{}, ch)
	}
	a := d.activity
	if a.holdingStep != nil {
		w.Step, w.Attempt = a.holdingStep.id, a.holdingStep.attempt
		w.Queue = a.queue
	}
	w.Run = a.holdingRun
	if w.Run.IsZero() {
		w.Run = d.Run.ID
	}
	switch {
	case d.LandingQueued:
		w.Kind = "queued"
	case a.Held || a.State == ActivityBlocked:
		w.Kind, w.You = "person", "unknown"
		if a.holdingStep != nil {
			w.Step, w.Attempt = a.holdingStep.id, a.holdingStep.attempt
			if checkHold(*a.holdingStep) {
				w.Kind, w.Checks = "check", a.failedChecks
			}
		}
	case !a.Approval.IsZero():
		w.Kind, w.Step, w.You = "approval", a.Approval, "unknown"
	case a.State == ActivityReady:
		w.Kind, w.You = "ready", "unknown"
	default:
		w.Kind = "work"
	}
	// A landing publishes during its final pinned stage. nextStage.Merge also
	// describes leaving the penultimate stage, so it is not this predicate.
	if w.Kind == "work" && d.Definition != nil && d.Definition.Role == "landing" {
		stages := d.Definition.Stages
		if len(stages) > 0 && d.Run.CurrentStage == stages[len(stages)-1].Name {
			a.goingLive = true
		}
	}
	if a.holdingStep != nil {
		var e struct {
			BlockedOn *struct {
				Resource struct{ Kind, Name string }
				Cause    string
				Title    string
			} `json:"blockedOn"`
		}
		if json.Unmarshal(a.holdingStep.evidence, &e) == nil && e.BlockedOn != nil {
			w.Kind = "resource"
		}
	}
	w = sayWaitingOn(w, a, ch)
	return w
}

// sayWaitingOn is the one source of common state wording for every client.
func sayWaitingOn(w WaitingOn, a Activity, ch *Change) WaitingOn {
	w.Tone = "neutral"
	switch w.Kind {
	case "closed":
		w.Says, w.Tone = "landed", "ok"
		if ch.ClosedAs == "record" {
			w.Says = "finished"
		}
		if ch.State == ChangeAbandoned {
			w.Says, w.Tone = ch.State.Label(ch.ClosedAs), "neutral"
		}
	case "resource":
		var e struct {
			BlockedOn struct {
				Resource struct{ Kind, Name string }
				Cause    string
				Title    string
			} `json:"blockedOn"`
		}
		if a.holdingStep != nil {
			if err := json.Unmarshal(a.holdingStep.evidence, &e); err != nil {
				return unknownWaitingOn()
			}
		}
		title := e.BlockedOn.Title
		if title == "" {
			title = e.BlockedOn.Resource.Name
		}
		if e.BlockedOn.Resource.Kind == "worker disk" {
			title = "Worker disk"
		} else if title == "openrouter" {
			title = "OpenRouter"
		}
		w.Says, w.Tone = "waiting · "+title+" "+e.BlockedOn.Cause, "warn"
	case "check":
		w.Tone = "bad"
		if w.Checks > 1 {
			w.Says = fmt.Sprintf("%d checks failed", w.Checks)
		} else if a.holdingStep.state == StatusError {
			w.Says = checkTitle(*a.holdingStep) + " could not run"
		} else {
			w.Says = checkTitle(*a.holdingStep) + " failed"
		}
	case "person":
		w.Says, w.Tone = "work needs a person", "warn"
		if a.holdingStep != nil {
			title := strings.ToLower(checkTitle(*a.holdingStep))
			if strings.HasPrefix(a.holdingStep.kind, "agent/") {
				if a.holdingStep.kind == "agent/pi" {
					title = "build"
				}
				w.Says = title + " stopped"
			} else {
				w.Says = title + " needs a person"
			}
		}
	case "chat":
		// An open change with no running work is a draft: someone may come
		// back to its chat. It is building only while the helper replies.
		w.Says = "draft"
		if a.State == activityAgentWorking {
			w.Says, w.Tone = "building · helper working", "busy"
		}
	case "work":
		w.Says, w.Tone = "checking", "busy"
		switch {
		case a.goingLive:
			w.Says = "going live"
		case a.State == activityAgentWorking:
			w.Says = "building · helper working"
		case a.State == activityQueued:
			w.Says = "building · waiting for a free slot"
		}
	case "queued":
		w.Says, w.Tone = "going live · queued", "busy"
	case "ready":
		w.Says, w.Tone = "ready to continue", "warn"
	case "approval":
		w.Tone = "warn"
		// Short enough for a list row; who can decide is listed beside it
		// (WaitingOn.Who) for clients to show on hover.
		w.Says = "waiting for approval"
		if w.You == "yes" && len(w.Who) == 1 && w.Who[0].Kind == "person" {
			w.Says = "waiting for you"
		}
	}
	return w
}

var titleSeparators = regexp.MustCompile(`[-_]+`)

// checkTitle uses the same plain check titles as the change page's stepTitle.
func checkTitle(s workflowActivityStep) string {
	switch s.kind {
	case "agent/pi":
		return "Implementation"
	case "agent/review":
		return "Review"
	case "approval":
		return "Approval"
	case "policy/current":
		return "Rules still current"
	case "scm/merged":
		return "Merged"
	case "tests":
		return "Tests"
	case "guidance/conformance":
		return "Standards check"
	case "preview":
		return "Preview"
	case "build":
		return "Build"
	case "reconcile":
		return "Up to date with main"
	case "adr/require":
		return "Decision record"
	case "workflow/call":
		return "Called workflow"
	case "artifact/require":
		var evidence struct {
			Kind string `json:"kind"`
		}
		if s.name == "release-exists" || json.Unmarshal(s.evidence, &evidence) == nil && evidence.Kind == "release" {
			return "Release created"
		}
		return "Required file recorded"
	case "scan":
		switch {
		case strings.Contains(s.name, "sbom"):
			return "Software inventory"
		case strings.Contains(s.name, "license"):
			return "Licence scan"
		case strings.Contains(s.name, "osv"):
			return "Dependency scan"
		case strings.Contains(s.name, "gitleaks"):
			return "Secret scan"
		default:
			return "Security scan"
		}
	case "script":
		if s.name == "" {
			return "Script"
		}
		title := titleSeparators.ReplaceAllString(s.name, " ")
		first, size := utf8.DecodeRuneInString(title)
		return string(unicode.ToUpper(first)) + title[size:]
	default:
		return "Check"
	}
}

func eligibility(err error) string {
	if err == nil {
		return "yes"
	}
	var decision *DecisionDenied
	var denied *access.Denied
	if errors.As(err, &decision) || errors.As(err, &denied) || errors.Is(err, ErrCallerRequired) {
		return "no"
	}
	return "unknown"
}

// readerWaitingOn reads eligibility for the classified holding run, including
// a child's. It never creates acts on the parent or treats global acts as grants.
func (s *Service) readerWaitingOn(ctx context.Context, ch *Change, d *RunSnapshot) (w WaitingOn) {
	defer func() { w.PersonNeeded = w.NeedsPerson() }()
	w = waitingOn(ch, d)
	if w.Kind != "approval" && w.Kind != "check" && w.Kind != "person" && w.Kind != "ready" {
		return w
	}
	w.You = "unknown"
	run, err := readScopedRun(ctx, s.db, w.Run, d.Run.ProjectID)
	if err != nil {
		return w
	}
	if w.Kind == "approval" {
		step, err := readStep(ctx, s.db, w.Step)
		if err != nil {
			return w
		}
		cfg, err := ReadApprovalConfig(step.Config)
		if err != nil {
			return w
		}
		policy, err := workflowsql.New(s.db.SQL()).ApproverEligibility(ctx, workflowsql.ApproverEligibilityParams{ProjectID: run.ProjectID, ChangeID: run.ChangeID})
		if err != nil {
			return w
		}
		for _, expression := range approvalExpressions(cfg.Approvers, policy.DefaultApprovers) {
			who := decider{Kind: "person", Name: expression}
			if name, ok := strings.CutPrefix(expression, "group:"); ok {
				who.Kind, who.Name = "group", name
			}
			if name, ok := strings.CutPrefix(expression, "role:"); ok {
				role := access.RoleByName(name)
				if role == nil {
					return w
				}
				who.Kind, who.Name, who.DisplayName = "role", name, role.Title
			}
			w.Who = append(w.Who, who)
		}
		w.You = eligibility(s.MayApprove(ctx, w.Step))
		return sayWaitingOn(w, d.activity, ch)
	}
	steps, err := readSteps(ctx, s.db, run.ID)
	if err != nil {
		return w
	}
	spec, err := run.Definition()
	if err != nil {
		return w
	}
	acts := nextActs(run, steps, d.activity, func(kind string) bool {
		return assertionKind(kind) || s.stepAttempts.automatic != nil && s.stepAttempts.automatic(kind)
	}, spec.Role == "landing")
	// Send-back is change-scoped and offered only until the landing merged.
	if !run.ChangeID.IsZero() {
		change, err := ReadChangeIn(ctx, s.db, run.ChangeID)
		if err != nil {
			return w
		}
		merged, err := ChangeMergedIn(ctx, s.db, run.ProjectID, run.ChangeID)
		if err != nil {
			return w
		}
		acts = append(acts, ChangeActs(change, &RunSnapshot{Run: run, State: d.activity.State, held: d.activity.Held}, merged, false, false)...)
	}
	w.You = "no"
	for _, act := range acts {
		action := actionRunStep
		switch act.Act {
		case nextOverride:
			if act.StepID != w.Step {
				continue
			}
			action = actionOverrideStep
		case nextSendBack:
			action = actionSendBackChange
		case NextAdvance:
			action = actionAdvanceRun
		case nextRestartLanding:
			action = actionLandUnassented
		case nextRetry:
			if act.StepID != w.Step {
				continue
			}
		case nextRework:
		default:
			continue
		}
		_, err := s.require(ctx, operationPermission{Action: action, ProjectID: run.ProjectID, ChangeID: run.ChangeID, RunID: run.ID, StepID: act.StepID})
		answer := eligibility(err)
		if answer == "yes" {
			w.You = "yes"
			break
		}
		if answer == "unknown" {
			w.You = "unknown"
		}
	}
	return w
}

// ChangeWaitingOn applies the change's lifecycle to an already checked
// snapshot. A change in its chat asks the chat owner whether the helper is
// replying right now.
func (s *Service) ChangeWaitingOn(ctx context.Context, ch *Change, d *RunSnapshot) WaitingOn {
	if d != nil && !ch.State.Closed() && (d.Run.Status == RunRunning || d.LandingQueued) {
		return d.WaitingOn
	}
	w := waitingOn(ch, d)
	// Kind stays "chat": the next action is still the chat.
	if w.Kind == "chat" && s.chatSessions != nil && s.chatSessions.HelperWorking(ctx, ch.ID) {
		w = sayWaitingOn(w, Activity{State: activityAgentWorking}, ch)
	}
	return w
}

// mayVote includes current-round person identity, just as approvalEvidence.cast.
func (s *Service) mayVote(ctx context.Context, id ids.ID) error {
	expected, who, err := s.prepareDecision(ctx, id, actionApproveStep)
	if err != nil {
		return err
	}
	run, step, err := s.readDecisionStep(ctx, expected)
	if err != nil {
		return err
	}
	if run.Status != RunRunning || step.Stage != run.CurrentStage || step.Status != StatusPending {
		return &DecisionDenied{Reason: "this approval is not waiting for a vote"}
	}
	voter, err := identity.ActorIn(ctx, s.db, who)
	if err != nil {
		return err
	}
	evidence, err := ReadApprovalEvidence(step.Evidence)
	if err != nil {
		return err
	}
	if evidence.HasVoted(voter.Principal) {
		return &DecisionDenied{Reason: "you have already voted in this round"}
	}
	return nil
}
