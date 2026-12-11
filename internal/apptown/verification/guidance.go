package verification

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/flokkit/apptown/internal/apptown/conformance"
	"github.com/flokkit/apptown/internal/apptown/repositoryedit"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/check"
	"github.com/flokkit/apptown/internal/execution"
	"github.com/flokkit/apptown/internal/toolversions"
)

// Guidance checks (design/subsystems/guidance-checks.md): a guidance block may carry
// CHECKS — verification that its prose was heeded — versioned with the
// prose so the two cannot drift. A guidance/conformance step collects every
// check from the project's imported blocks at their pinned versions and
// runs them against the run's committed tree.
//
// Evaluator kinds:
//
//	sh  — deterministic script in a pinned busybox-class image, read-only
//	      workspace, no network. Exit 0 conformant, 1 findings, else the
//	      check errors (recorded, never silently dropped).
//	llm — a rubric. ALL rubrics compile into ONE fast-slot checklist call
//	      returning per-item verdicts with cited evidence. CALIBRATION
//	      POSTURE: llm findings never gate — findings only, until their
//	      false-positive rate is measured.
//
// Failures are ordinary findings (fingerprint guidance|block@vN|check|file)
// written as a conformance-report artifact; exceptions are the existing
// per-fingerprint dispositions. Only sh findings at/above failOn (default
// high) fail the step. Checks validate, never fix.

// RunGuidanceConformance executes a guidance/conformance step.
func (a *Guidance) RunGuidanceConformance(task *workflow.Execution) {
	step := task.Step()
	stepID := step.ID
	run := task.Run()
	var cfg guidanceConfig
	cfgErr := workflow.DecodeStepConfig(step.Config, &cfg)
	if cfg.FailOn == "" {
		cfg.FailOn = "high"
	}

	// facts are what other owners judge (workflow.CheckEvidence); evidence
	// maps are this runner's own keys. Once judged, the facts ride on every
	// outcome.
	var facts workflow.CheckEvidence
	finish := func(status workflow.StepState, evidence map[string]any) {
		task.Settle(facts.Outcome(status, evidence))
	}
	if _, err := task.Claim(); err != nil {
		return
	}
	a.progress.Start(stepID)
	defer workflow.CaptureProgress(task.Context(), a.db, a.progress, stepID, a.clock)
	if cfgErr != nil {
		finish(workflow.StatusError, map[string]any{"reason": cfgErr.Error()})
		return
	}
	// A landing checks its pinned candidate, and every outcome names it.
	rev, pinned, err := checkedRevision(task.Context(), a.db, run.ID)
	if err != nil {
		finish(workflow.StatusError, map[string]any{"reason": err.Error()})
		return
	}
	if pinned {
		report := finish
		finish = func(status workflow.StepState, evidence map[string]any) {
			evidence["candidate"] = rev
			report(status, evidence)
		}
	}

	checks, adoption, err := a.collectGuidanceChecksFor(task.Context(), run)
	if err != nil {
		finish(workflow.StatusError, map[string]any{"reason": err.Error()})
		return
	}
	if len(checks) == 0 {
		a.progress.Append(stepID, "No applicable checks")
		finish(workflow.StatusPass, map[string]any{"note": "no imported guidance declares checks — nothing to verify"})
		return
	}

	// Same posture as scans: verify the COMMITTED tree, not AppTown runtime
	// state in the working directory.
	source, err := workflow.ReadSourceIn(task.Context(), a.db, workflow.RunRef{ID: run.ID, ProjectID: run.ProjectID})
	if err != nil {
		finish(workflow.StatusError, map[string]any{"reason": err.Error()})
		return
	}
	checkedAt, cleanup, err := checkedSource(task.Context(), a.db, a.dataDir, run, source)
	if err != nil {
		finish(workflow.StatusError, map[string]any{"reason": err.Error()})
		return
	}
	defer cleanup()
	src, commit := checkedAt.Src, checkedAt.Commit

	// The tool versions this step's checks run under, head and base alike,
	// named in its evidence beside the shell image.
	tools := a.evaluator.snapshot()
	evidence := map[string]any{"image": tools.Images.Sh, "toolVersions": map[string]any{"name": tools.Name, "digest": tools.Digest}, "failOn": cfg.FailOn, "commit": commit}
	if adoption != nil {
		evidence["adoption"] = map[string]any{"revision": adoption.Revision, "digest": adoption.Digest}
	}
	progressCtx := withCheckProgress(task.Context(), len(checks), a.now, func(line string) { a.progress.Append(stepID, line) })
	said, err := a.judgeDeclared(progressCtx, task.RunScope(), tools, run, source, checks, checkedAt, cfg.FailOn, execution.StepContainer(stepID, "conform"))
	results, findings, shErrors, unjudged := said.results, said.findings, said.errors, said.unjudged
	if said.llm != nil {
		evidence["llm"] = said.llm
	}
	if err != nil {
		facts.Checks = results
		task.Settle(task.ErrorOutcome(err, evidence))
		return
	}

	// The baseline: what already failed on the tree this change forked
	// from is the estate's, not the change's (guidance_baseline.go).
	var ch *workflow.Change
	if !source.ChangeID.IsZero() {
		ch, err = workflow.ReadChangeIn(task.Context(), a.db, source.ChangeID)
		if err != nil {
			finish(workflow.StatusError, map[string]any{"reason": err.Error()})
			return
		}
	}
	baseSHA, err := workflowProvenanceBase(task.Context(), a.dataDir, source, commit)
	if err != nil {
		evidence["reason"] = "reading the commit this change is compared with: " + err.Error()
		finish(workflow.StatusError, evidence)
		return
	}
	base := a.verification.baselineFor(conformance.WithRun(task.Context(), task.RunScope()), tools, run.ProjectID, checks, baseSHA, execution.StepContainer(stepID, "conform"))
	// Model rubrics and runtime probes are not in the cached deterministic
	// baseline: a failing one is judged on main here — the rubric on the
	// base tree, the probe on main's deployment when it serves the base.
	var judged []check.Evaluation
	if base != nil {
		judged = append(a.llmBaseline(task.Context(), source, checks, findings, baseSHA), a.runtimeBaseline(task.Context(), run.ProjectID, source.Slug, checks, findings, baseSHA)...)
	}
	own, already, undecided := classifyAgainstBase(results, findings, checks, base, workflow.AcceptanceScopeOf(ch), judged...)
	if base != nil {
		evidence["baseline"] = map[string]any{"sha": base.sha, "onMain": base.onMain, "isMain": base.isMain, "unknown": len(base.unknown), "note": base.note}
	}
	titlesOf := func(fs []conformance.Finding) []string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Title+": "+f.Detail)
		}
		return out
	}
	if len(already) > 0 {
		evidence["preexisting"] = titlesOf(already)
	}
	if len(undecided) > 0 {
		// Handed to the reviewer (workflowexec reads it), never to the
		// implementing agent as work.
		facts.Undecided = titlesOf(undecided)
	}
	// Findings → conformance-report artifact (native format) so the run's
	// findings view and dispositions see them like any scanner's.
	if len(findings) > 0 {
		body, _ := json.MarshalIndent(findings, "", " ")
		if res, err := workflow.AddArtifactIn(context.WithoutCancel(task.Context()), a.db, step.RunID, "conformance-report", "guidance", "", string(body), a.now()); err == nil {
			id := res
			evidence["reportArtifactId"] = id
			workflow.RecordNoticeOrLog(context.WithoutCancel(task.Context()), a.db, step.RunID, "artifact.added", map[string]any{"kind": "conformance-report", "name": "guidance", "id": id}, a.now())
		}
	}

	facts.Checks = results

	dispositions, err := a.conformance.Dispositions(conformance.WithRun(task.Context(), task.RunScope()), run.ProjectID, true)
	if err != nil {
		evidence["reason"] = fmt.Sprintf("reading exceptions: %v", err)
		finish(workflow.StatusError, evidence)
		return
	}
	actionable := conformance.AnnotateFindings(own, dispositions)
	failing := 0
	var failingTitles []string
	for _, f := range actionable {
		// Calibration posture: llm findings NEVER gate. Deterministic evaluators
		// (sh, tool, and a runtime probe of the running preview) gate at
		// failOn. A runtime check AppTown could not run records no finding,
		// so an unreachable preview never gates. Runtime gates too: otherwise
		// a static app's browser wiring check can run, fail and still let
		// adoption pass. (Finding source is uniform;
		// evaluator is in the fingerprint's check — recover it from results.)
		if ev := findingEvaluator(results, f); (ev == "sh" || ev == "tool" || ev == "runtime") && check.SeverityRank(f.Severity) >= check.SeverityRank(cfg.FailOn) {
			failing++
			failingTitles = append(failingTitles, f.Title+": "+f.Detail)
		}
	}
	// "findingsSummary" for counts — "findings" is reserved for the []string
	// shape ${{feedback.latest}}'s parser reads (the reviewer's shape).
	evidence["findingsSummary"] = map[string]any{
		"total": len(findings), "preexisting": len(already), "undecided": len(undecided), "dispositioned": len(own) - len(actionable),
		"actionable": len(actionable), "failing": failing,
	}
	if shErrors > 0 {
		facts.CheckErrors = shErrors
	}
	// Acceptance (§2, §5.2): a remediation's target and an uplift's checks
	// must be met (pass, or not applicable with its reason) — not merely be
	// absent from the findings. An error, a skip or an exception on one of
	// them fails the gate with its name.
	var changed []repositoryedit.ChangedFile
	if ch != nil {
		// The checked commit's own diff and ignore rules, never the folder's
		// HEAD now or its live .gitignore, from the change's base (the
		// baseline's): after it caught up with main, what it merged from
		// main is not its scope.
		if changed, err = repositoryedit.ChangedFilesBetween(task.Context(), checkedAt.Repo, baseSHA, commit, src); err != nil {
			finish(workflow.StatusError, map[string]any{"reason": "reading what the checked commit changed: " + err.Error()})
			return
		}
		target := workflow.AcceptanceScopeOf(ch)
		unmet := unmetAcceptance(results, target)
		// Scope (scope.go): a remediation that moved the dependencies has
		// widened beyond the one check it exists to close.
		if files := repositoryedit.DependencyChangesOutOfScope(changed, target); len(files) > 0 {
			unmet = append(unmet, "scope: "+strings.Join(files, ", ")+" changed — dependencies (beyond adding a package the fix needs) are not this change's to move; restore them exactly as they were on the base and commit only the fix")
		}
		if len(unmet) > 0 {
			evidence["summary"] = fmt.Sprintf("acceptance: %d check(s) this change exists to close did not pass", len(unmet))
			evidence["findings"] = unmet
			if onlyAppTownFaults(results, unmet) {
				evidence["summary"] = "acceptance: AppTown could not judge the check this change exists to close"
				evidence["reason"] = "AppTown could not probe the change (" + strings.Join(unmet, "; ") + ") — not the change's fault; run this step again, or ask AppTown's operator"
				finish(workflow.StatusError, evidence)
				return
			}
			evidence["reason"] = "the change's own acceptance checks must pass, or be not applicable with their reason: " + strings.Join(unmet, "; ")
			finish(workflow.StatusFail, evidence)
			return
		}
	}
	// Scope (scope.go), every change: what the repository's own ignore
	// rules cover is not source, whatever the language calls its build
	// folder — the project said so, git is the reference.
	if files := repositoryedit.IgnoredChanges(changed); len(files) > 0 {
		evidence["summary"] = fmt.Sprintf("scope: %d file(s) the repository ignores were committed", len(files))
		evidence["findings"] = []string{"ignored files committed: " + strings.Join(files, ", ")}
		evidence["reason"] = "the repository's own .gitignore says these are not source (build output, or AppTown runtime files under .apptown/): " + strings.Join(files, ", ") + " — remove them from git (git rm --cached <path>) and commit only the fix"
		finish(workflow.StatusFail, evidence)
		return
	}
	if failing > 0 {
		evidence["summary"] = fmt.Sprintf("Standards check: %d deterministic check(s) failed", failing)
		evidence["findings"] = failingTitles
		evidence["reason"] = fmt.Sprintf("%d guidance finding(s) this change introduced at/above %s — fix, or disposition each with a justification", failing, cfg.FailOn)
		if n := len(already) + len(undecided); n > 0 {
			evidence["reason"] = evidence["reason"].(string) + fmt.Sprintf("; %d other finding(s) already fail on main, or could not be compared with it, and are not this change's to fix", n)
		}
		finish(workflow.StatusFail, evidence)
		return
	}
	// A timed-out required shell/tool check or runtime check AppTown could not judge holds the
	// step for a person: counting findings alone would let a static page
	// served no values pass. An exception
	// accepts a known finding, never an unknown. A landing boots its
	// candidate's preview for these, and holds the same way when it cannot
	// judge them; a lane with no preview to probe records them unjudged.
	if len(unjudged) > 0 {
		evidence["summary"] = fmt.Sprintf("Standards check: AppTown could not judge %d required check(s)", len(unjudged))
		evidence["findings"] = unjudged
		evidence["reason"] = "AppTown could not judge required checks (" + strings.Join(unjudged, "; ") + ") — not the change's fault; run this step again, or ask AppTown's operator"
		finish(workflow.StatusError, evidence)
		return
	}
	switch {
	case len(undecided) > 0:
		evidence["summary"] = fmt.Sprintf("Standards check: nothing this change is known to have introduced; %d finding(s) could not be decided against main (each says why) — the reviewer judges the diff", len(undecided))
	case len(already) > 0:
		evidence["summary"] = fmt.Sprintf("Standards check: nothing this change introduced; %d finding(s) already on main, left for the fleet review", len(already))
	}
	finish(workflow.StatusPass, evidence)
}

// evaluatorsSaid is what the gate's evaluators said about the declared checks.
type evaluatorsSaid struct {
	results  Results
	findings []conformance.Finding
	errors   int      // sh and tool checks that errored
	unjudged []string // required checks AppTown could not judge
	llm      map[string]any
}

// judgeDeclared runs every declared check through the runner for its
// evaluator kind. Each runner records one result for each check of its
// kind, so a declared check left without a result is one no runner here
// judges: the gate refuses it rather than let it pass unexamined.
func (a *Guidance) judgeDeclared(ctx context.Context, scope conformance.RunScope, tools toolversions.Snapshot, run *workflow.Run, source workflow.Source, checks []conformance.DeclaredCheck, at checked, failOn, prefix string) (evaluatorsSaid, error) {
	var j evaluatorsSaid
	j.results, j.findings, j.errors = a.evaluator.runShChecks(ctx, tools.Images.Sh, checks, at.Src, prefix)
	// Rubrics and probes are judged once for the app: those that apply to
	// nothing its contract declares are not applicable before any is asked.
	src := CheckSource(at.Src)
	once, rtSettled := splitApplicable(checks, "runtime", src, check.Gate)
	once, llmSettled := splitApplicable(once, "llm", src, check.Gate)
	settled, settledErrors := receipts(append(rtSettled, llmSettled...))
	for _, r := range settled {
		finish := startCheck(ctx, check.Declared{Namespace: r.Block, Version: r.Version, Declaration: check.Declaration{Name: r.Check}})
		finish(r)
	}
	j.results = append(j.results, settled...)
	j.errors += settledErrors

	// runtime checks at the gate are judged against the CHANGE'S OWN preview,
	// which the boot step leaves warm — never the standing deployment, which
	// still runs the code the change exists to replace (a readiness
	// remediation could not otherwise pass its own target until it landed).
	rtResults, rtFindings, unjudged := a.runRuntimeChecksForRun(ctx, run, once, at.Src, at.Commit, failOn, at.Candidate)
	j.results = append(j.results, rtResults...)
	j.findings = append(j.findings, rtFindings...)
	j.unjudged = append(j.unjudged, unjudged...)

	// tool checks (design/subsystems/conformance.md §13): source scanners run against the
	// staged tree; exec-image self-checks run inside the app image, shared
	// (content-addressed by commit) with apptown check so it is not built twice.
	// The gate runs the full set (AllowBuild).
	toolResults, toolFindings, toolErrors := a.scanners.runToolChecks(ctx, checks,
		toolContext{Context: conformance.WithRun(ctx, scope), ProjectID: run.ProjectID, SHA: at.Commit, BuildDir: at.Src, AllowBuild: true}, prefix)
	j.results = append(j.results, toolResults...)
	j.findings = append(j.findings, toolFindings...)
	for _, r := range j.results {
		if r.TimedOut {
			d := adoptedFor(checks, check.Declared{Namespace: r.Block, Version: r.Version, Declaration: check.Declaration{Name: r.Check}})
			if check.SeverityRank(d.Check.Severity) >= check.SeverityRank(failOn) {
				j.unjudged = append(j.unjudged, r.Check+" timed out")
			}
		}
	}
	j.errors += toolErrors

	llmResults, llmFindings, llmMeta, llmErr := a.runLLMChecklist(ctx, source, once, at)
	j.results = append(j.results, llmResults...)
	j.findings = append(j.findings, llmFindings...)
	j.llm = llmMeta
	if llmErr != nil {
		return j, llmErr
	}

	var unexamined []string
	for _, c := range checks {
		if !slices.ContainsFunc(j.results, func(r workflow.CheckReceipt) bool {
			return r.Block == c.Block && r.Version == c.Version && r.Check == c.Check.Name
		}) {
			unexamined = append(unexamined, fmt.Sprintf("%s v%d · %s (evaluator %q)", c.Block, c.Version, c.Check.Name, check.Evaluator(c.Check)))
		}
	}
	if len(unexamined) > 0 {
		return j, fmt.Errorf("no evaluator at this gate judges %s; the check cannot be passed over; this is a gap in AppTown, so report it with apptown complain", strings.Join(unexamined, ", "))
	}
	return j, nil
}

// guidanceConfig is a guidance/conformance step's options.
type guidanceConfig struct {
	FailOn string `json:"failOn"` // sh, tool and runtime findings at/above this severity fail the step; default high
}
