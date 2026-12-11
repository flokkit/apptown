package workflowexec

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/jobs"
	"github.com/flokkit/apptown/internal/apptown/model"
	"github.com/flokkit/apptown/internal/apptown/resources"
	"github.com/flokkit/apptown/internal/apptown/schema"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/database"
	"github.com/flokkit/apptown/internal/diskspace"
	"github.com/flokkit/apptown/internal/execution"
)

type passingResourceCheck struct{ at time.Time }

func (c passingResourceCheck) CheckBinding(context.Context, integration.Binding) integration.Health {
	return integration.Health{OK: true}.At(c.at)
}

type diskResourceReading struct{ at time.Time }

func (d *diskResourceReading) ResourceReading(context.Context, string) (resources.Reading, error) {
	return resources.Reading{SuccessfulAt: d.at}, nil
}

// Blocks survive restart and a settings edit. Only a later passing reading of
// the current settings admits retry, and a person's retry/stop wins any race.
func TestResourceRecoveryUsesCurrentSuccessfulFactsAndRetryGuards(t *testing.T) {
	for _, mode := range []string{"restart", "new version", "abandoned", "person retried"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			a, _, step := fakeTaskFixture(t, false)
			integrations := integration.NewService(a.db, integration.Dependencies{})
			if _, err := integrations.Bindings.Upsert(a.ctx, "paid", integration.CapModel, "custom", `{}`, false); err != nil {
				t.Fatal(err)
			}
			b, err := integrations.Bindings.ByName(a.ctx, "paid")
			if err != nil {
				t.Fatal(err)
			}
			if err = integrations.MarkFailed(a.ctx, b.ID, b.Version, "out of credit", "failed/model"); err != nil {
				t.Fatal(err)
			}
			a.scriptRunner = func(task *workflow.Execution) {
				if _, err := task.Claim(); err != nil {
					t.Error(err)
					return
				}
				task.Settle(task.ErrorOutcome(fmt.Errorf("call failed: %w", &resources.Blocked{Resource: resources.Binding("paid"), Cause: "out of credit"}), nil))
			}
			if err = a.work.ExecuteStep(a.ctx, step.ID); err != nil {
				t.Fatal(err)
			}
			blocked, err := a.work.BlockedSteps(a.ctx)
			if err != nil || len(blocked) != 1 {
				t.Fatalf("block not settled: %+v %v", blocked, err)
			}
			snapshot, err := a.work.Snapshot(a.ctx, step.RunID, workflow.DetailView)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.WaitingOn.Kind != "resource" || snapshot.WaitingOn.Says != "waiting · paid out of credit" || snapshot.WaitingOn.Tone != "warn" || snapshot.WaitingOn.NeedsPerson() {
				t.Fatalf("waiting: %+v", snapshot.WaitingOn)
			}
			if mode == "restart" {
				a = restarted(t, a)
				integrations = integration.NewService(a.db, integration.Dependencies{})
			}
			pass := ResourceRecovery{Resources: &resources.Service{Bindings: integrations}, Work: a.work, Integrations: integrations}
			if err = pass.Run(a.ctx); err != nil {
				t.Fatal(err)
			}
			got, err := workflow.ReadStepIn(a.ctx, a.db, step.ID)
			if err != nil || got.Status != workflow.StatusError || got.Attempt != blocked[0].Attempt {
				t.Fatalf("failed binding retried: %+v %v", got, err)
			}
			switch mode {
			case "new version":
				if _, err = integrations.Bindings.Upsert(a.ctx, "paid", integration.CapModel, "custom", `{"model":"paid/default"}`, false); err != nil {
					t.Fatal(err)
				}
				if err = pass.Run(a.ctx); err != nil {
					t.Fatal(err)
				}
				got, _ = workflow.ReadStepIn(a.ctx, a.db, step.ID)
				if got.Status != workflow.StatusError {
					t.Fatal("unknown health resumed a block")
				}
			case "abandoned":
				if _, err = a.work.Abandon(a.ctx, workflow.StopWork{RunID: step.RunID, Reason: "stop waiting"}); err != nil {
					t.Fatal(err)
				}
			case "person retried":
				if _, err = a.work.RetryStep(a.ctx, workflow.RetryCommand{StepID: step.ID}); err != nil {
					t.Fatal(err)
				}
			}
			// A new owner models reconnecting after a restart; an unknown fact never
			// counts as the successful sample, even if the old version failed.
			if _, err = integrations.TestSaved(a.ctx, "paid", passingResourceCheck{time.Now().Add(time.Second)}); err != nil {
				t.Fatal(err)
			}
			if err = pass.Run(a.ctx); err != nil {
				t.Fatal(err)
			}
			got, err = workflow.ReadStepIn(a.ctx, a.db, step.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "abandoned" {
				if got.Status != workflow.StatusError || got.Attempt != blocked[0].Attempt {
					t.Fatalf("abandoned work retried: %+v", got)
				}
				return
			}
			if got.Status == workflow.StatusError || strings.Contains(string(got.Evidence), "blockedOn") {
				t.Fatalf("did not retry: %+v", got)
			}
			if mode == "person retried" {
				if got.Status != workflow.StatusPending {
					t.Fatalf("system raced person's pending attempt: %+v", got)
				}
				return
			}
			if mode != "restart" {
				a.scriptRunner = func(task *workflow.Execution) {
					if _, err := task.Claim(); err != nil {
						t.Error(err)
						return
					}
					task.Settle(workflow.EncodeOutcome(workflow.StatusPass, map[string]any{}, nil))
				}
				if err = a.work.ExecuteStep(a.ctx, step.ID); err != nil {
					t.Fatal(err)
				}
			}
			awaitStep(t, a, step.ID, workflow.StatusPass)
		})
	}
}

func TestDiskAdmissionBlockKeepsDetailAndGetsAFreshBudgetAfterRecovery(t *testing.T) {
	t.Parallel()
	a, fake, step := scriptTaskFixture(t, map[string]any{"run": "true", "executor": "docker", "timeoutMinutes": 1})
	a.onWorker(t, fake)
	now := time.Now().Truncate(time.Second)
	a.tasks.Now = func() time.Time { return now }
	a.tasks.Records.Now = a.tasks.Now
	a.commands.clock = a.tasks.Now
	disk := &diskResourceReading{}
	capacity := model.NewScheduler(nil, 1)
	capacity.Resources = &resources.Service{WorkerIdentity: "worker", Disks: disk}
	a.tasks.capacity = capacity
	a.commands.capacity = capacity
	driver := a.tasks.Driver
	a.tasks.Driver = waitingScriptDriver{TaskDriver: driver, admit: func(string) (int, bool, error) {
		return 0, false, fmt.Errorf("%w: the worker disk could not be read", diskspace.ErrRefused)
	}}
	if err := a.work.ExecuteStep(a.ctx, step.ID); err != nil {
		t.Fatal(err)
	}
	got, err := workflow.ReadStepIn(a.ctx, a.db, step.ID)
	if err != nil || !strings.Contains(string(got.Evidence), "blockedOn") || !strings.Contains(string(got.Evidence), "could not be read") {
		t.Fatalf("disk failure lost: %+v %v", got, err)
	}
	// The wait exceeds the task's whole execution budget. No task was started.
	now = now.Add(2 * time.Minute)
	disk.at = now
	pass := ResourceRecovery{Resources: capacity.Resources, Work: a.work, Integrations: integration.NewService(a.db, integration.Dependencies{})}
	a.tasks.Driver = driver
	a.tasks.AbandonAt = func(phase string) bool { return phase == "reserved" }
	if err = pass.Run(a.ctx); err != nil {
		t.Fatal(err)
	}
	if err = a.work.ExecuteStep(a.ctx, step.ID); err != nil {
		t.Fatal(err)
	}
	// The retry records the new attempt's full minute from admission.
	snapshot, err := a.work.Snapshot(a.ctx, step.RunID, workflow.TraceView)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := a.tasks.Records.Invocations(a.ctx, step.ID, snapshot.Steps[0].Attempt)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].Deadline.Equal(now.Add(time.Minute)) {
		t.Fatalf("wait consumed execution budget: %+v", rows)
	}
}

func TestAgentFailureBlocksOnCurrentHealthAndRecoveryKeepsSessionRules(t *testing.T) {
	for _, recoveredBeforeSettle := range []bool{false, true} {
		t.Run(fmt.Sprint(recoveredBeforeSettle), func(t *testing.T) {
			t.Parallel()
			a, _, id := admittedAgentStep(t, `{"prompt":"do it"}`)
			owner := a.agents.integrations
			// The fixture's model resolver selects fake/model. Capture the same binding
			// identity a gateway call uses, and force failure within the same second.
			at := time.Now().Truncate(time.Second)
			a.agents.clock = func() time.Time { return at }
			if _, err := owner.Bindings.Upsert(a.ctx, "fake", integration.CapModel, "fake", `{"models":["model"]}`, false); err != nil {
				t.Fatal(err)
			}
			b, err := owner.Bindings.ByName(a.ctx, "fake")
			if err != nil {
				t.Fatal(err)
			}
			a.agents.capacity.Resources = &resources.Service{Bindings: owner}
			pi := installFakePi(a, func(n int, req execution.Request) execution.Outcome {
				piKeepsSession(t, req, "history")
				if n == 1 {
					if err := owner.MarkFailed(a.ctx, b.ID, b.Version, "out of credit", "model"); err != nil {
						t.Error(err)
					}
					if recoveredBeforeSettle {
						if _, err := owner.TestSaved(a.ctx, "fake", passingResourceCheck{at.Add(time.Microsecond)}); err != nil {
							t.Error(err)
						}
					}
					return execution.Outcome{Output: piRefuses("HTTP 402: out of credit")}
				}
				return execution.Outcome{Output: piSays("done")}
			})
			if err = a.work.ExecuteStep(a.ctx, id); err != nil {
				t.Fatal(err)
			}
			step, err := workflow.ReadStepIn(a.ctx, a.db, id)
			if err != nil {
				t.Fatal(err)
			}
			hasBlock := strings.Contains(string(step.Evidence), "blockedOn")
			if hasBlock == recoveredBeforeSettle {
				t.Fatalf("current health at settlement: %s", step.Evidence)
			}
			if recoveredBeforeSettle {
				return
			}
			if len(pi.requests()) != 1 {
				t.Fatal("provider refusal was retried during the same attempt")
			}
			if _, err = owner.TestSaved(a.ctx, "fake", passingResourceCheck{time.Now().Add(time.Second)}); err != nil {
				t.Fatal(err)
			}
			pass := ResourceRecovery{Resources: a.agents.capacity.Resources, Work: a.work, Integrations: owner}
			if err = pass.Run(a.ctx); err != nil {
				t.Fatal(err)
			}
			if err = a.work.ExecuteStep(a.ctx, id); err != nil {
				t.Fatal(err)
			}
			step, err = workflow.ReadStepIn(a.ctx, a.db, id)
			if err != nil || step.Status != workflow.StatusPass || len(pi.requests()) != 2 {
				t.Fatalf("recovery: %+v %v calls=%d", step, err, len(pi.requests()))
			}
			// Automatic retry uses the ordinary default retry session policy.
			if got := sessionIDOf(pi.requests()[1]); got != fmt.Sprintf("step-%d-a2", id) {
				t.Fatalf("retry session %q", got)
			}
		})
	}
}

func TestRecoveryReconsidersBlockedSiblingsAfterRunningStepFinishes(t *testing.T) {
	t.Parallel()
	spec := schema.Spec{Kind: "pipeline", Role: "working", Stages: []schema.Stage{{Name: "checks", Steps: []schema.Step{{Name: "one", Uses: "scan"}, {Name: "two", Uses: "scan"}}}}}
	a, _ := newTaskAppTown(t, "checks", spec)
	run := a.startChangeRun(t, "checks", a.ctx)
	snapshot, err := a.work.Snapshot(a.ctx, run.ID, workflow.DetailView)
	if err != nil {
		t.Fatal(err)
	}
	resource := resources.Binding("paid")
	a.scan = func(task *workflow.Execution) {
		if _, err := task.Claim(); err != nil {
			t.Error(err)
			return
		}
		task.Settle(task.ErrorOutcome(&resources.Blocked{Resource: resource, Cause: "out of credit"}, nil))
	}
	for _, step := range snapshot.Steps {
		if err := a.work.ExecuteStep(a.ctx, step.ID); err != nil {
			t.Fatal(err)
		}
	}
	blocked, err := a.work.BlockedSteps(a.ctx)
	if err != nil || len(blocked) != 2 {
		t.Fatalf("siblings not blocked: %+v %v", blocked, err)
	}
	reader := &diskResourceReading{at: time.Now().Add(time.Second)}
	pass := ResourceRecovery{Resources: &resources.Service{Bindings: reader}, Work: a.work, Integrations: integration.NewService(a.db, integration.Dependencies{})}
	if err = a.work.RetryBlocked(a.ctx, blocked[0]); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan error, 1)
	a.scan = func(task *workflow.Execution) {
		if _, err := task.Claim(); err != nil {
			t.Error(err)
			return
		}
		close(started)
		<-finish
		task.Settle(workflow.EncodeOutcome(workflow.StatusPass, map[string]any{}, nil))
	}
	go func() { done <- a.work.ExecuteStep(a.ctx, blocked[0].ID) }()
	<-started
	if err = pass.Resume(a.ctx); err != nil {
		t.Fatal(err)
	}
	got, err := workflow.ReadStepIn(a.ctx, a.db, blocked[1].ID)
	if err != nil || got.Status != workflow.StatusError {
		t.Fatalf("retry bypassed running sibling: %+v %v", got, err)
	}
	close(finish)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = pass.Resume(a.ctx); err != nil {
		t.Fatal(err)
	}
	a.scan = func(task *workflow.Execution) {
		if _, err := task.Claim(); err != nil {
			t.Error(err)
			return
		}
		task.Settle(workflow.EncodeOutcome(workflow.StatusPass, map[string]any{}, nil))
	}
	if err = a.work.ExecuteStep(a.ctx, blocked[1].ID); err != nil {
		t.Fatal(err)
	}
	for _, step := range snapshot.Steps {
		awaitStep(t, a, step.ID, workflow.StatusPass)
	}
}

type recoveryJobs struct{ requests []jobs.Request }

func (q *recoveryJobs) EnqueueIn(_ context.Context, _ *database.Tx, r jobs.Request) error {
	q.requests = append(q.requests, r)
	return nil
}

type failingResourceCheck struct{}

func (failingResourceCheck) CheckBinding(context.Context, integration.Binding) integration.Health {
	return integration.Health{Detail: "out of credit", FailedModel: "model"}.At(time.Now())
}

func TestFailedBindingsAreRecheckedOnEachSweepUntilPassing(t *testing.T) {
	t.Parallel()
	a, _, step := fakeTaskFixture(t, false)
	queue := &recoveryJobs{}
	owner := integration.NewService(a.db, integration.Dependencies{Jobs: queue})
	if _, err := owner.Bindings.Upsert(a.ctx, "paid", integration.CapModel, "custom", `{}`, false); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.TestSaved(a.ctx, "paid", failingResourceCheck{}); err != nil {
		t.Fatal(err)
	}
	a.scriptRunner = func(task *workflow.Execution) {
		if _, err := task.Claim(); err != nil {
			t.Error(err)
			return
		}
		task.Settle(task.ErrorOutcome(&resources.Blocked{Resource: resources.Binding("paid"), Cause: "out of credit"}, nil))
	}
	if err := a.work.ExecuteStep(a.ctx, step.ID); err != nil {
		t.Fatal(err)
	}
	pass := ResourceRecovery{Resources: &resources.Service{Bindings: owner}, Work: a.work, Integrations: owner}
	owner.OnRecovery(pass.Resume)
	queue.requests = nil
	for i := 1; i <= 2; i++ {
		if err := pass.Run(a.ctx); err != nil {
			t.Fatal(err)
		}
		if len(queue.requests) != i || queue.requests[i-1].Operation != integration.HealthObservationJob {
			t.Fatalf("sweep %d did not request failed binding: %+v", i, queue.requests)
		}
		if _, err := owner.TestSaved(a.ctx, "paid", failingResourceCheck{}); err != nil {
			t.Fatal(err)
		}
		// Other successful observations may reconsider steps, but do not add probes.
		if err := pass.Resume(a.ctx); err != nil {
			t.Fatal(err)
		}
		if len(queue.requests) != i {
			t.Fatal("recovery notification requested extra probes")
		}
	}
	if _, err := owner.TestSaved(a.ctx, "paid", passingResourceCheck{time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	got, err := workflow.ReadStepIn(a.ctx, a.db, step.ID)
	if err != nil || got.Status != workflow.StatusPending {
		t.Fatalf("passing observation did not resume: %+v %v", got, err)
	}
}
