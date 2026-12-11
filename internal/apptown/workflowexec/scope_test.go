package workflowexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/flokkit/apptown/internal/apptown/inference"
	"github.com/flokkit/apptown/internal/apptown/model"
	"github.com/flokkit/apptown/internal/apptown/modelcall"
	"github.com/flokkit/apptown/internal/apptown/verification"
	"github.com/flokkit/apptown/internal/execution/executionfake"
	"github.com/flokkit/apptown/internal/packagefacts"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flokkit/apptown/internal/apptown/adoption"
	"github.com/flokkit/apptown/internal/apptown/imagelines"
	"github.com/flokkit/apptown/internal/apptown/schema"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/check"
	"github.com/flokkit/apptown/internal/execution"
	"github.com/flokkit/apptown/internal/gitexec/gittest"
	"github.com/flokkit/apptown/internal/ids"
	"github.com/flokkit/apptown/internal/imageline"
	"github.com/flokkit/apptown/stock"
)

func TestScopeGivesTheRoutineJudgementWithoutChangingTheRun(t *testing.T) {
	raw, _ := stock.FS.ReadFile("janitor-fix.yaml")
	doc, err := schema.ParseWorkflow(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := newNodeFixFixture(t, "fix", doc.Spec)
	updateWrite(t, f.hub, "REPORT.md", "original report\n")
	updateWrite(t, f.hub, "mise.toml", "[tools]\ngo='1.27.3'\n")
	updateWrite(t, f.hub, "Dockerfile", "FROM golang:1.27.3 AS build\nFROM scratch\n")
	updateCommit(t, f.hub, "tracked report and image")
	// Use the existing image proof fixture: the judgement sees the complete diff.
	f.commands.images = testImageReadings{answer: imagelines.Reading{Answer: imageline.Answer{Tag: "golang:1.27.4", Digest: "sha256:" + strings.Repeat("a", 64)}}}
	installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
		updateWrite(t, req.Workspace, "Dockerfile", "FROM golang:1.27.4@sha256:"+strings.Repeat("a", 64)+" AS build\nFROM scratch\n")
		updateWrite(t, req.Workspace, "mise.toml", "[tools]\ngo='1.27.4'\n")
		updateWrite(t, req.Workspace, "REPORT.md", "unasked rewrite\n")
		updateCommit(t, req.Workspace, "patch and stray report")
		return execution.Outcome{Termination: execution.Exited, Output: piSays("committed")}
	})
	var items []check.Item
	f.commands.judge = updateJudgeFunc(func(_ context.Context, _ workflow.Source, item check.Item, diff string) (workflow.CheckReceipt, error) {
		items = append(items, item)
		for _, fact := range []string{"Approved level: routine", "Base image updates: on", "Toolchain patches: on", "toolchain: Dockerfile, mise.toml", "other: REPORT.md"} {
			if !strings.Contains(item.Rubric, fact) {
				t.Errorf("judge lacks %q: %s", fact, item.Rubric)
			}
		}
		if !strings.Contains(diff, "unasked rewrite") {
			t.Fatal("judge did not see report diff")
		}
		return workflow.CheckReceipt{Verdict: workflow.VerdictFail, Detail: "Modifies REPORT.md"}, nil
	})
	run := queueRun(t, f, "fix", "updates")
	steps := queueSteps(t, f, run)
	queueExecute(t, f, steps["update"])
	ws := (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(run.ChangeID)
	head := gittest.Run(t, ws, "rev-parse", "HEAD")
	before, err := f.work.Snapshot(f.ctx, run.ID, workflow.DetailView)
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.commands.Scope(f.ctx, run.ID, head)
	if err != nil || out.Status != workflow.StatusFail || !strings.HasPrefix(out.Reason, "Modifies REPORT.md") || out.Commit != head || !strings.Contains(out.Facts, "other: REPORT.md") || !strings.Contains(out.Brief, "Base image updates: on") {
		t.Fatalf("scope: %+v %v", out, err)
	}
	after, err := f.work.Snapshot(f.ctx, run.ID, workflow.DetailView)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("feedback changed run: %v", err)
	}
	attempts, err := f.work.Attempts(f.ctx, f.projectID, "updates", 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.commands.Scope(f.ctx, run.ID, strings.Repeat("ab", 20)); err == nil || len(items) != 1 {
		t.Fatalf("unrelated commit judged: %v", err)
	}
	again, _ := f.work.Attempts(f.ctx, f.projectID, "updates", 10)
	if !reflect.DeepEqual(attempts, again) {
		t.Fatal("feedback changed attempt")
	}
	// Exhaust the existing repair budget through actual repair starts.
	for n := 0; n < 3; n++ {
		steps = queueSteps(t, f, run)
		queueExecute(t, f, steps["routine"])
		if status, ev := stepStatus(t, f, steps["routine"].ID); status != workflow.StatusFail || ev["reason"] != out.Reason {
			t.Fatalf("routine: %s %+v", status, ev)
		}
		if _, err := f.work.Advance(f.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		if n < 2 {
			steps = queueSteps(t, f, run)
			// Preserve the same candidate while consuming a repair attempt.
			installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
				piKeepsSession(t, req, "kept required fix")
				return execution.Outcome{Termination: execution.Exited, Output: piSays("kept required fix")}
			})
			queueExecute(t, f, steps["repair"])
			if _, err := f.work.Advance(f.ctx, run.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(items) != 4 || !reflect.DeepEqual(items[0], items[1]) {
		t.Fatalf("routine received different judgement input: %d", len(items))
	}
	attempts, err = f.work.Attempts(f.ctx, f.projectID, "updates", 10)
	body, _ := json.Marshal(attempts)
	if err != nil || !strings.Contains(string(body), "routine: Modifies REPORT.md") {
		t.Fatalf("not held: %s %v", body, err)
	}
	// A new attempt proposes the held tree again. Suppression must precede
	// registry access as well as the judge.
	f.commands.images = testImageReadings{err: errors.New("must not query registry for duplicate")}
	f.commands.judge = updateJudgeFunc(func(context.Context, workflow.Source, check.Item, string) (workflow.CheckReceipt, error) {
		t.Fatal("duplicate called judge")
		return workflow.CheckReceipt{}, nil
	})
	installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
		updateWrite(t, req.Workspace, "Dockerfile", "FROM golang:1.27.4@sha256:"+strings.Repeat("a", 64)+" AS build\nFROM scratch\n")
		updateWrite(t, req.Workspace, "mise.toml", "[tools]\ngo='1.27.4'\n")
		updateWrite(t, req.Workspace, "REPORT.md", "unasked rewrite\n")
		updateCommit(t, req.Workspace, "same proposal")
		return execution.Outcome{Termination: execution.Exited, Output: piSays("committed")}
	})
	duplicate := queueRun(t, f, "fix", "updates")
	steps = queueSteps(t, f, duplicate)
	queueExecute(t, f, steps["update"])
	queueExecute(t, f, steps["routine"])
	if status, ev := stepStatus(t, f, steps["routine"].ID); status != workflow.StatusSkipped || ev["sameProposal"] != true {
		t.Fatalf("duplicate was judged: %s %+v", status, ev)
	}

}

func TestScopeEmptyDiffNamesSettingsWithoutAJudge(t *testing.T) {
	raw, _ := stock.FS.ReadFile("janitor-update.yaml")
	doc, err := schema.ParseWorkflow(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := newNodeFixFixture(t, "updates", doc.Spec)
	installFakePi(f, func(_ int, _ execution.Request) execution.Outcome {
		return execution.Outcome{Termination: execution.Exited, Output: piSays("nothing changed")}
	})
	f.commands.judge = updateJudgeFunc(func(context.Context, workflow.Source, check.Item, string) (workflow.CheckReceipt, error) {
		t.Fatal("empty diff called judge")
		return workflow.CheckReceipt{}, nil
	})
	run := queueRun(t, f, "updates", "updates")
	queueExecute(t, f, queueSteps(t, f, run)["update"])
	head := gittest.Run(t, (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(run.ChangeID), "rev-parse", "HEAD")
	for _, images := range []bool{false, true} {
		f.commands.bounds = scopeBounds{workflow.JanitorChoices{Dependencies: "routine", BaseImages: images}}
		out, err := f.commands.Scope(f.ctx, run.ID, head)
		want := "off"
		if images {
			want = "on"
		}
		if err != nil || out.Status != workflow.StatusNotApplicable || !strings.Contains(out.Brief, "Base image updates: "+want) || !strings.Contains(out.Brief, "Approved level: routine") || !strings.Contains(out.Brief, "Toolchain patches: off") {
			t.Fatalf("empty scope: %+v %v", out, err)
		}
	}
}

type scopeBounds struct{ choices workflow.JanitorChoices }

func (b scopeBounds) UpdateChoicesForRun(context.Context, ids.ID) (workflow.JanitorChoices, error) {
	return b.choices, nil
}

func TestScopeDoesNotJudgePackAdoption(t *testing.T) {
	raw, _ := stock.FS.ReadFile("janitor-adopt.yaml")
	doc, err := schema.ParseWorkflow(raw)
	if err != nil {
		t.Fatal(err)
	}
	var rules workflow.StandingRules
	f, _ := newTaskAppTown(t, "agent", doc.Spec, func(deps *workflow.Dependencies) { deps.Standing = &rules })
	rules = workflow.NewStandingRules(f.db, workflow.StandingDependencies{Adoptions: adoption.New(f.db, adoption.Dependencies{Ways: agentCatalog{}})})
	f.commands.judge = updateJudgeFunc(func(context.Context, workflow.Source, check.Item, string) (workflow.CheckReceipt, error) {
		t.Fatal("adoption called dependency judge")
		return workflow.CheckReceipt{}, nil
	})
	f.work.Stop()
	ch, err := openAdoptionChange(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.work.PrepareWorkspace(f.ctx, ch.ID); err != nil {
		t.Fatal(err)
	}
	run, err := f.work.StartRun(f.ctx, workflow.StartChangeRun{ChangeID: ch.ID, Workflow: "agent"})
	if !errors.Is(err, workflow.ErrDispatchStopped) {
		t.Fatal(err)
	}
	ws := (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(ch.ID)
	updateWrite(t, ws, ".apptown/app.yaml", "app:\n  web: {static: public, public: true}\n")
	updateCommit(t, ws, "contract repair required by pack")
	head := gittest.Run(t, ws, "rev-parse", "HEAD")
	out, err := f.commands.Scope(f.ctx, run.ID, head)
	if err != nil || out.Status != workflow.StatusNotApplicable || out.Reason != "dependency settings do not apply to this run" {
		t.Fatalf("adoption scope: %+v %v", out, err)
	}
	queueExecute(t, f, queueSteps(t, f, run)["routine"])
	if status, ev := stepStatus(t, f, queueSteps(t, f, run)["routine"].ID); status != workflow.StatusPass {
		t.Fatalf("adoption routine changed: %s %+v", status, ev)
	}
}

// A malformed dependency input is an inability to assess, not a scope verdict.
func TestScopeReportsUnreadableDependenciesAsAnError(t *testing.T) {
	raw, _ := stock.FS.ReadFile("janitor-update.yaml")
	doc, err := schema.ParseWorkflow(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := newNodeFixFixture(t, "updates", doc.Spec)
	installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
		updateWrite(t, req.Workspace, "package-lock.json", "{broken lockfile\n")
		updateCommit(t, req.Workspace, "incomplete lockfile repair")
		return execution.Outcome{Termination: execution.Exited, Output: piSays("committed")}
	})
	f.commands.judge = updateJudgeFunc(func(context.Context, workflow.Source, check.Item, string) (workflow.CheckReceipt, error) {
		t.Fatal("unreadable dependency input reached judge")
		return workflow.CheckReceipt{}, nil
	})
	run := queueRun(t, f, "updates", "updates")
	queueExecute(t, f, queueSteps(t, f, run)["update"])
	head := gittest.Run(t, (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(run.ChangeID), "rev-parse", "HEAD")
	out, err := f.commands.Scope(f.ctx, run.ID, head)
	if err == nil {
		t.Fatalf("inability to read dependencies returned as scope verdict: %+v", out)
	}
}

// Each external wait must end as an inability to assess, naming the lookup.
// The fake gives no answer until cancellation; the guard also terminates the
// old implementation, whose request has no assessment deadline.
func TestScopeBoundsEveryExternalWait(t *testing.T) {
	for _, lookup := range []string{"support", "registry", "image tags", "image digest", "model"} {
		t.Run(lookup, func(t *testing.T) {
			raw, _ := stock.FS.ReadFile("janitor-update.yaml")
			doc, err := schema.ParseWorkflow(raw)
			if err != nil {
				t.Fatal(err)
			}
			f, _ := newNodeFixFixture(t, "updates", doc.Spec)
			f.bound = "aggressive"
			updateWrite(t, f.hub, "package-lock.json", npmLock(map[string]string{"vite": "8.3.0"}, nil))
			image := strings.HasPrefix(lookup, "image")
			if image {
				updateWrite(t, f.hub, "Dockerfile", "FROM caddy:2.10.0\n")
			}
			updateCommit(t, f.hub, "baseline")
			installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
				version := "8.4.0"
				if lookup == "registry" {
					version = "9.0.0"
				}
				updateWrite(t, req.Workspace, "package-lock.json", npmLock(map[string]string{"vite": version}, nil))
				if image {
					updateWrite(t, req.Workspace, "Dockerfile", "FROM caddy:2.10.1@sha256:"+strings.Repeat("a", 64)+"\n")
				}
				updateCommit(t, req.Workspace, "update")
				return execution.Outcome{Termination: execution.Exited, Output: piSays("updated")}
			})
			f.commands.majors = verification.Majors{DB: f.db, Facts: scopeWaitingFacts{lookup: lookup}}
			f.commands.images = scopeWaitingImages{lookup: lookup}
			releaseModel := make(chan struct{})
			t.Cleanup(func() { close(releaseModel) })
			f.commands.judge = updateJudgeFunc(func(ctx context.Context, _ workflow.Source, _ check.Item, _ string) (workflow.CheckReceipt, error) {
				if lookup != "model" {
					t.Error("timed out lookup reached model")
				}
				// Even a collaborator ignoring cancellation cannot keep feedback open.
				<-releaseModel
				return workflow.CheckReceipt{Verdict: workflow.VerdictPass}, nil
			})
			run := queueRun(t, f, "updates", "updates")
			queueExecute(t, f, queueSteps(t, f, run)["update"])
			head := gittest.Run(t, (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(run.ChangeID), "rev-parse", "HEAD")
			f.commands.scopeLimit = time.Second
			ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
			defer cancel()
			var phases []string
			started := time.Now()
			out, err := f.commands.Scope(WithScopeProgress(ctx, func(s string) { phases = append(phases, s) }), run.ID, head)
			want := map[string]string{"support": "endoflife.date for vite", "registry": "package registry for vite", "image tags": "image registry tags for", "image digest": "image registry digest for", "model": "model rubric"}[lookup]
			if err == nil || !strings.Contains(err.Error(), "could not assess: "+want) || !strings.Contains(err.Error(), "did not answer in 1s") || out.Status != workflow.StepState(0) || time.Since(started) > 2*time.Second {
				t.Fatalf("scope=%+v error=%v elapsed=%s progress=%v", out, err, time.Since(started), phases)
			}
			if !strings.Contains(strings.Join(phases, "\n"), want) {
				t.Fatalf("missing progress: %v", phases)
			}
		})
	}
}

type scopeWaitingFacts struct{ lookup string }

func (f scopeWaitingFacts) Support(ctx context.Context, _ packagefacts.Package) (packagefacts.Support, error) {
	if f.lookup == "support" {
		<-ctx.Done()
		return packagefacts.Support{}, ctx.Err()
	}
	return packagefacts.Support{}, nil
}
func (f scopeWaitingFacts) Lines(ctx context.Context, _ packagefacts.Package, _ string, _ func(string) string) (packagefacts.Lines, error) {
	<-ctx.Done()
	return packagefacts.Lines{}, ctx.Err()
}

type scopeWaitingImages struct {
	testImageReadings
	lookup string
}

func (f scopeWaitingImages) Answer(ctx context.Context, _ string, _ imageline.Scope) (imagelines.Reading, error) {
	if f.lookup == "image tags" {
		<-ctx.Done()
		return imagelines.Reading{}, ctx.Err()
	}
	return imagelines.Reading{Answer: imageline.Answer{Tag: "caddy:2.10.1", Digest: "sha256:" + strings.Repeat("a", 64)}}, nil
}
func (f scopeWaitingImages) Digest(ctx context.Context, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestScopeOmitsSettingsWhenNoUpdateRuleApplies(t *testing.T) {
	raw, _ := stock.FS.ReadFile("janitor-fix.yaml")
	doc, err := schema.ParseWorkflow(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := newNodeFixFixture(t, "fix", doc.Spec)
	f.commands.bounds = scopeBounds{}
	run := queueRun(t, f, "fix", "updates")
	head := gittest.Run(t, f.hub, "rev-parse", "HEAD")
	out, err := f.commands.Scope(f.ctx, run.ID, head)
	if err != nil || out.Status != workflow.StatusNotApplicable || out.Brief != "" {
		t.Fatalf("inapplicable settings: %+v %v", out, err)
	}
}

func TestScopeAndMajorsKeepViteMinorUpdatesOnLineEight(t *testing.T) {
	raw, _ := stock.FS.ReadFile("janitor-update.yaml")
	doc, err := schema.ParseWorkflow(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := newNodeFixFixture(t, "updates", doc.Spec)
	updateWrite(t, f.hub, "package-lock.json", npmLock(map[string]string{"vite": "8.3.0"}, nil))
	updateCommit(t, f.hub, "vite baseline")
	installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
		updateWrite(t, req.Workspace, "package-lock.json", npmLock(map[string]string{"vite": "8.4.0"}, nil))
		updateCommit(t, req.Workspace, "vite minor update")
		return execution.Outcome{Termination: execution.Exited, Output: piSays("updated")}
	})
	majors := verification.Majors{DB: f.db, Facts: scopeViteFacts{t: t}}
	f.commands.majors = majors
	judged := false
	f.commands.judge = updateJudgeFunc(func(_ context.Context, _ workflow.Source, item check.Item, _ string) (workflow.CheckReceipt, error) {
		judged = true
		for _, fact := range []string{"vite 8 → 8 stays on its line", "do not infer different release lines"} {
			if !strings.Contains(item.Rubric, fact) {
				t.Errorf("rubric lacks %q: %s", fact, item.Rubric)
			}
		}
		return workflow.CheckReceipt{Verdict: workflow.VerdictPass}, nil
	})
	run := queueRun(t, f, "updates", "updates")
	queueExecute(t, f, queueSteps(t, f, run)["update"])
	head := gittest.Run(t, (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(run.ChangeID), "rev-parse", "HEAD")
	out, err := f.commands.Scope(f.ctx, run.ID, head)
	if err != nil || out.Status != workflow.StatusPass || !judged {
		t.Fatalf("scope: %+v %v", out, err)
	}
	got, err := majors.Decide(f.ctx, f.projectID, []verification.MajorMove{{Package: packagefacts.Package{Type: packagefacts.NPM, Name: "vite"}, From: "8.3.0"}})
	if err != nil || len(got) != 1 || got[0].FromLine != "8" || got[0].Newest != "8" {
		t.Fatalf("majors: %+v %v", got, err)
	}
}

type scopeViteFacts struct{ t *testing.T }

func (f scopeViteFacts) Support(context.Context, packagefacts.Package) (packagefacts.Support, error) {
	return packagefacts.Support{Tracked: true, Product: "vite", Cycles: []packagefacts.Cycle{{Name: "8"}}}, nil
}
func (f scopeViteFacts) Lines(_ context.Context, _ packagefacts.Package, _ string, line func(string) string) (packagefacts.Lines, error) {
	if line("8.3.0") != "8" || line("8.4.0") != "8" {
		f.t.Error("registry used different release lines")
	}
	return packagefacts.Lines{Newest: "8"}, nil
}

// Use the real check judge's slot admission: scope must survive a queue longer
// than its feedback budget, then enforce the remaining budget on the model.
func TestScopeReportsSlotWaitWithoutSpendingTheLookupBudget(t *testing.T) {
	for _, timeoutModel := range []bool{false, true} {
		t.Run(fmt.Sprint(timeoutModel), func(t *testing.T) {
			raw, _ := stock.FS.ReadFile("janitor-update.yaml")
			doc, err := schema.ParseWorkflow(raw)
			if err != nil {
				t.Fatal(err)
			}
			f, _ := newNodeFixFixture(t, "updates", doc.Spec)
			installFakePi(f, func(_ int, req execution.Request) execution.Outcome {
				updateWrite(t, req.Workspace, "package-lock.json", npmLock(map[string]string{"vite": "1.0.1"}, nil))
				updateCommit(t, req.Workspace, "patch update")
				return execution.Outcome{Termination: execution.Exited, Output: piSays("updated")}
			})
			run := queueRun(t, f, "updates", "updates")
			queueExecute(t, f, queueSteps(t, f, run)["update"])
			head := gittest.Run(t, (workflow.Layout{DataDir: f.dir}).ChangeWorkspace(run.ChangeID), "rev-parse", "HEAD")
			capacity := model.NewScheduler(nil, 1)
			release, _, err := capacity.Acquire(f.ctx, "fixture", ids.New(time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			release = sync.OnceFunc(release)
			t.Cleanup(release)
			driver := &scopeAdmissionDriver{block: timeoutModel}
			judge := &verification.CheckJudge{Capacity: capacity, Driver: driver, Sessions: &inference.CheckSessions{}, Models: gatewayModels{}, Image: func(context.Context) (string, error) { return "fixture", nil }, Directory: t.TempDir(), TimeLimit: time.Minute, TokenLimit: 100}
			f.commands.judge = updateJudgeFunc(func(ctx context.Context, _ workflow.Source, item check.Item, diff string) (workflow.CheckReceipt, error) {
				result := judge.JudgeCheck(ctx, item, modelcall.Call{Model: "fixture/judge"}, diff)
				if result.Reason == "admission reached" {
					return workflow.CheckReceipt{Verdict: workflow.VerdictPass}, nil
				}
				return workflow.CheckReceipt{}, errors.New(result.Reason)
			})
			f.commands.scopeLimit = time.Second
			ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
			defer cancel()
			var phases []string
			var releaseStarted bool
			released := make(chan struct{})
			out, err := f.commands.Scope(WithScopeProgress(ctx, func(line string) {
				phases = append(phases, line)
				if strings.HasPrefix(line, "waiting for a model slot (") && !releaseStarted {
					releaseStarted = true
					go func() {
						defer close(released)
						timer := time.NewTimer(1200 * time.Millisecond)
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-ctx.Done():
						}
						release()
					}()
				}
			}), run.ID, head)
			cancel()
			if releaseStarted {
				<-released
			}
			if !strings.Contains(strings.Join(phases, "\n"), "waiting for a model slot (0 ahead)") {
				t.Fatalf("missing queue progress: %v; %v", phases, err)
			}
			if !driver.entered.Load() {
				t.Fatalf("slot wait spent the budget: %v", err)
			}
			if timeoutModel {
				if err == nil || !strings.Contains(err.Error(), "model rubric did not answer in 1s") {
					t.Fatalf("model deadline: %+v %v", out, err)
				}
			} else if err != nil || out.Status != workflow.StatusPass {
				t.Fatalf("scope after waiting: %+v %v", out, err)
			}
		})
	}
}

type scopeAdmissionDriver struct {
	executionfake.Tasks
	block   bool
	entered atomic.Bool
}

func (d *scopeAdmissionDriver) Admit(ctx context.Context, _ string) (int, bool, error) {
	d.entered.Store(true)
	if d.block {
		<-ctx.Done()
		return 0, false, ctx.Err()
	}
	return 0, false, errors.New("admission reached")
}
