package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type healthCheck func(context.Context, Binding) Health

func (f healthCheck) CheckBinding(ctx context.Context, b Binding) Health { return f(ctx, b) }

func TestIntegrationReadingsKeepResultAgeAndConfigurationIdentity(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	deps := Dependencies{Now: func() time.Time { return now }}
	s := NewService(db, deps)
	if _, err := s.Bindings.Upsert(t.Context(), "registry", CapContainerRegistry, "direct", `{"url":"https://packages.test"}`, false); err != nil {
		t.Fatal(err)
	}
	calls := 0
	check := healthCheck(func(context.Context, Binding) Health {
		calls++
		return Health{Detail: "Connection refused. Check credentials."}.At(now)
	})
	if err := s.observeHealth(t.Context(), "registry", check); err != nil {
		t.Fatal(err)
	}
	// Reconstruct the owner as a restart would. Reads never invoke the checker.
	s = NewService(db, deps)
	h, err := s.RecordedHealth(t.Context(), "registry")
	if err != nil || h.StateLabel != HealthFailed || h.CheckedAt != now.Format(time.RFC3339Nano) || calls != 1 {
		t.Fatalf("reading: %+v %v calls=%d", h, err, calls)
	}
	now = now.Add(50 * time.Minute)
	h, err = s.RecordedHealth(t.Context(), "registry")
	if err != nil || h.Stale || h.Expired || h.StateLabel != HealthFailed {
		t.Fatalf("hourly result is current: %+v %v", h, err)
	}
	now = now.Add(26 * time.Minute)
	h, err = s.RecordedHealth(t.Context(), "registry")
	if err != nil || !h.Stale || h.StateLabel != HealthFailed {
		t.Fatalf("old result: %+v %v", h, err)
	}
	now = now.Add(6 * time.Hour)
	h, err = s.RecordedHealth(t.Context(), "registry")
	if err != nil || h.StateLabel != HealthUnknown || h.CheckedAt == "" {
		t.Fatalf("expired: %+v %v", h, err)
	}
	// A provider answer that races a configuration edit cannot bless the new one.
	check = healthCheck(func(ctx context.Context, b Binding) Health {
		if _, err := s.Bindings.Upsert(ctx, b.Name, b.Capability, b.Provider, `{"url":"https://new.test"}`, false); err != nil {
			t.Fatal(err)
		}
		return Health{OK: true}.At(now)
	})
	if err := s.observeHealth(t.Context(), "registry", check); err != nil {
		t.Fatal(err)
	}
	h, err = s.RecordedHealth(t.Context(), "registry")
	if err != nil || h.StateLabel != HealthUnknown || h.CheckedAt != "" {
		t.Fatalf("new config inherited reading: %+v %v", h, err)
	}
}

func TestUnusedUnconfiguredIntegrationIsNotAFailure(t *testing.T) {
	t.Parallel()
	s := NewService(testDB(t), Dependencies{})
	if _, err := s.Bindings.Upsert(t.Context(), "infisical", CapSecrets, "infisical", `{}`, false); err != nil {
		t.Fatal(err)
	}
	if err := s.observeHealth(t.Context(), "infisical", healthCheck(func(context.Context, Binding) Health {
		return Health{NotSetUp: true, Detail: "An administrator adds the Infisical credentials."}.At(time.Now())
	})); err != nil {
		t.Fatal(err)
	}
	h, err := s.RecordedHealth(t.Context(), "infisical")
	if err != nil || h.StateLabel != HealthNotSetUp {
		t.Fatalf("unused setup: %+v %v", h, err)
	}
}

func TestRequiredMissingIntegrationFollowsCurrentAttachments(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	s := NewService(db, Dependencies{})
	if _, err := s.Bindings.Upsert(t.Context(), "infisical", CapSecrets, "infisical", `{}`, false); err != nil {
		t.Fatal(err)
	}
	if err := s.observeHealth(t.Context(), "infisical", healthCheck(func(context.Context, Binding) Health { return Health{NotSetUp: true}.ForDisplay() })); err != nil {
		t.Fatal(err)
	}
	project := createTestProject(t, db, "calendar", "Calendar")
	if err := s.Attachments.Attach(t.Context(), project, CapSecrets, "infisical", `{}`, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	h, err := s.RecordedHealth(t.Context(), "infisical")
	if err != nil || h.StateLabel != HealthFailed {
		t.Fatalf("required: %+v %v", h, err)
	}
	if err := s.Attachments.Detach(t.Context(), project, CapSecrets, "fixture"); err != nil {
		t.Fatal(err)
	}
	h, err = s.RecordedHealth(t.Context(), "infisical")
	if err != nil || h.StateLabel != HealthNotSetUp {
		t.Fatalf("unused again: %+v %v", h, err)
	}
}

type savedHealthTest func(context.Context, Binding) Health

func (f savedHealthTest) CheckBinding(ctx context.Context, b Binding) Health { return f(ctx, b) }

func TestSavedConnectionUsesTheObservationCheckAndExpires(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	s := NewService(db, Dependencies{Now: func() time.Time { return now }})
	if _, err := s.Bindings.Upsert(t.Context(), "cloud", "cloud-account", "provider", `{"revision":1}`, false); err != nil {
		t.Fatal(err)
	}
	h, err := s.RecordedHealth(t.Context(), "cloud")
	if err != nil || h.StateLabel != HealthUnknown {
		t.Fatalf("initial: %+v %v", h, err)
	}
	tester := savedHealthTest(func(_ context.Context, b Binding) Health {
		if b.Name != "cloud" || !sameJSON(b.ConfigJSON, `{"revision":1}`) {
			t.Fatalf("test did not use saved configuration: %+v", b)
		}
		return Health{Detail: "Connection refused. Check its settings."}.At(now)
	})
	if _, err := s.TestSaved(t.Context(), "cloud", tester); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	if err := s.observeHealth(t.Context(), "cloud", healthCheck(func(context.Context, Binding) Health { return Health{} })); err != nil {
		t.Fatal(err)
	}
	h, err = s.RecordedHealth(t.Context(), "cloud")
	if err != nil || h.StateLabel != HealthUnknown || !h.Stale || h.CheckedAt != "2026-11-01T00:00:00Z" {
		t.Fatalf("manual result erased or renewed: %+v %v", h, err)
	}
	h, err = s.TestSaved(t.Context(), "cloud", savedHealthTest(func(context.Context, Binding) Health { return Health{OK: true}.At(now) }))
	if err != nil || h.StateLabel != HealthPassed {
		t.Fatalf("repair: %+v %v", h, err)
	}
	// The named test uses the same version fence as collection jobs.
	h, err = s.TestSaved(t.Context(), "cloud", savedHealthTest(func(ctx context.Context, b Binding) Health {
		if _, err := s.Bindings.Upsert(ctx, b.Name, b.Capability, b.Provider, `{"revision":2}`, false); err != nil {
			t.Fatal(err)
		}
		return Health{OK: true}.At(now)
	}))
	if err != nil || h.StateLabel != HealthUnknown || h.CheckedAt != "" {
		t.Fatalf("late saved test renewed new settings: %+v %v", h, err)
	}
}

func TestFailedBackgroundCheckKeepsLastGoodResultAcrossRestart(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	deps := Dependencies{Now: func() time.Time { return now }}
	s := NewService(db, deps)
	if _, err := s.Bindings.Upsert(t.Context(), "models", CapLLM, "openrouter", `{}`, false); err != nil {
		t.Fatal(err)
	}
	checks := 0
	checker := healthCheck(func(context.Context, Binding) Health {
		checks++
		if checks == 1 {
			return Health{OK: true, Detail: "key accepted"}.At(now)
		}
		return Health{Detail: "allowance service refused the key"}.At(now)
	})
	if err := s.observeHealth(t.Context(), "models", checker); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if _, err := s.TestSaved(t.Context(), "models", checker); err != nil {
		t.Fatal(err)
	}
	s = NewService(db, deps)
	h, err := s.RecordedHealth(t.Context(), "models")
	if err != nil || !h.Automatic || h.StateLabel != HealthFailed || h.LastGood == nil || !h.LastGood.OK || h.LastGood.Detail != "key accepted" || h.LastGood.CheckedAt != "2026-11-01T00:00:00Z" || h.Failure != "allowance service refused the key" || h.FailedAt != now.Format(time.RFC3339) || checks != 2 {
		t.Fatalf("retained failure: %+v err=%v calls=%d", h, err, checks)
	}
}

func TestEveryMeaningfulIntegrationCheckIsAutomatic(t *testing.T) {
	t.Parallel()
	for _, cap := range []string{CapFeedback, CapRegistry, CapSCM, CapSecrets, CapModel, CapExecutor, CapDeploy, CapLLM, CapErrors, CapContainerRegistry, "scanner", "cloud-account"} {
		if !(Binding{Capability: cap, Provider: "docker"}).HasAutomaticCheck() {
			t.Errorf("%s has no automatic check", cap)
		}
	}
	for _, cap := range []string{"custom-service"} {
		if (Binding{Capability: cap}).HasAutomaticCheck() {
			t.Errorf("%s claims an automatic check", cap)
		}
	}
}

func TestShutdownDoesNotReplaceAConnectionReading(t *testing.T) {
	s := NewService(testDB(t), Dependencies{})
	if _, err := s.Bindings.Upsert(t.Context(), "feedback", CapFeedback, "feedback", `{}`, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	check := healthCheck(func(context.Context, Binding) Health { return Health{OK: true}.At(now) })
	if _, err := s.TestSaved(t.Context(), "feedback", check); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	err := s.observeHealth(ctx, "feedback", healthCheck(func(context.Context, Binding) Health { cancel(); return Health{}.At(now.Add(time.Minute)) }))
	if err != context.Canceled {
		t.Fatalf("shutdown: %v", err)
	}
	h, err := s.RecordedHealth(t.Context(), "feedback")
	if err != nil || !h.OK || h.CheckedAt != now.Format(time.RFC3339Nano) {
		t.Fatalf("shutdown changed reading: %+v %v", h, err)
	}
}
func TestScannerChecksAllowFirstPullForBackgroundAndTestConnection(t *testing.T) {
	t.Parallel()
	s := NewService(testDB(t), Dependencies{})
	_, err := s.Bindings.Upsert(t.Context(), "scanner", "scanner", "trivy", `{}`, false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Bindings.ByName(t.Context(), "scanner")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	checker := healthCheck(func(ctx context.Context, _ Binding) Health {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 90*time.Second {
			t.Errorf("scanner cannot finish its first pull: %v", deadline)
		}
		calls++
		return Health{OK: true}.At(s.now())
	})
	if err := s.RunHealthObservation(t.Context(), b.healthObservationKey(), checker); err != nil {
		t.Fatal(err)
	}
	if h, err := s.TestSaved(t.Context(), b.Name, checker); err != nil || !h.OK || calls != 2 {
		t.Fatalf("shared scanner check: %+v %v calls=%d", h, err, calls)
	}
}

// A scanner that runs inside the app's own image has no image of its own,
// so it has no connection check: it reads as not checked, never as a
// failed check, and gives Attention nothing to report. A scanner with its
// own image keeps its check.
func TestAScannerInsideTheAppImageHasNoAutomaticCheck(t *testing.T) {
	t.Parallel()
	s := NewService(testDB(t), Dependencies{})
	for name, config := range map[string]string{"inside": `{"target":"exec-image","command":["sh"]}`, "own": `{"image":"scanner:1","target":"source"}`} {
		if _, err := s.Bindings.Upsert(t.Context(), name, "scanner", "tool", config, true); err != nil {
			t.Fatal(err)
		}
	}
	inside, err := s.Bindings.ByName(t.Context(), "inside")
	if err != nil {
		t.Fatal(err)
	}
	if inside.HasAutomaticCheck() {
		t.Fatal("a scanner inside the app image claims an automatic check")
	}
	h, err := s.RecordedHealth(t.Context(), "inside")
	if err != nil || h.Automatic || h.Checked || h.OK || h.StateLabel != HealthUnknown || h.Detail != "No automatic check." {
		t.Fatalf("a scanner inside the app image: %+v err=%v", h, err)
	}
	own, err := s.Bindings.ByName(t.Context(), "own")
	if err != nil || !own.HasAutomaticCheck() {
		t.Fatalf("a scanner with its own image lost its check (err=%v)", err)
	}
}

func TestHealthHelpUsesItsFreshnessOwner(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(Health{StateLabel: HealthUnknown})
	if err != nil {
		t.Fatal(err)
	}
	var h Health
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	if h.FreshnessHelp != "Connection readings are marked old after 75 minutes." {
		t.Fatalf("help: %s", raw)
	}
}

// One owner read preserves result, attachment and age classifications while
// rejecting evidence for a different binding version, even with an old list.
func TestRecordedHealthBatchKeepsClassificationsAndVersionFence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	db := testDB(t)
	s := NewService(db, Dependencies{Now: func() time.Time { return now }})
	for _, name := range []string{"failed", "unset", "stale", "expired"} {
		if _, err := s.Bindings.Upsert(t.Context(), name, CapSecrets, "infisical", `{}`, false); err != nil {
			t.Fatal(err)
		}
		at := now
		if name == "stale" {
			at = now.Add(-2 * time.Hour)
		}
		if name == "expired" {
			at = now.Add(-7 * time.Hour)
		}
		h := Health{Detail: "Connection refused."}.At(at)
		if name == "unset" {
			h = Health{NotSetUp: true}.ForDisplay()
		}
		b, _ := s.Bindings.ByName(t.Context(), name)
		if err := s.saveHealth(t.Context(), *b, h); err != nil {
			t.Fatal(err)
		}
	}
	bindings, err := s.Bindings.All(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	attachments := map[string][]AttachedProject{"unset": {{Slug: "app"}}}
	count, stop := db.CountStatements("")
	got, err := s.RecordedHealths(t.Context(), bindings, attachments)
	stop()
	if err != nil || count() != 1 {
		t.Fatalf("batch: %v, %d queries", err, count())
	}
	if got["failed"].StateLabel != HealthFailed || got["unset"].StateLabel != HealthFailed || !got["stale"].Stale || got["stale"].Expired || !got["expired"].Expired || got["expired"].LastResult != HealthFailed {
		t.Fatalf("classifications: %+v", got)
	}
	if got["stale"].CheckedAt != now.Add(-2*time.Hour).Format(time.RFC3339) {
		t.Fatal("evidence time changed")
	}
	if _, err := s.Bindings.Upsert(t.Context(), "failed", CapSecrets, "infisical", `{"changed":true}`, false); err != nil {
		t.Fatal(err)
	}
	got, err = s.RecordedHealths(t.Context(), bindings, attachments)
	if err != nil || got["failed"].CheckedAt != "" || got["failed"].StateLabel != HealthUnknown {
		t.Fatalf("old binding inherited evidence: %+v %v", got["failed"], err)
	}
}

func TestRegistryDeletionRefusalSurvivesProbesAndRestartUntilSettingsChange(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	now := time.Now()
	s := NewService(db, Dependencies{Now: func() time.Time { return now }})
	if _, err := s.Bindings.Upsert(t.Context(), "hub", CapContainerRegistry, "direct", `{"url":"registry.test"}`, false); err != nil {
		t.Fatal(err)
	}
	b, err := s.Bindings.ByName(t.Context(), "hub")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegistryCleanupFailure(t.Context(), *b, fmt.Errorf("DELETE returned 405")); err != nil {
		t.Fatal(err)
	}
	s = NewService(db, Dependencies{Now: func() time.Time { return now }})
	if err := s.observeHealth(t.Context(), "hub", healthCheck(func(context.Context, Binding) Health { return Health{OK: true}.At(now) })); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	h, err := s.RecordedHealth(t.Context(), "hub")
	if err != nil || h.OK || h.StateLabel != HealthFailed || !strings.Contains(h.Detail, "DELETE returned 405") {
		t.Fatalf("refusal lost: %+v %v", h, err)
	}
	if _, err := s.Bindings.Upsert(t.Context(), "hub", CapContainerRegistry, "direct", `{"url":"registry.test","username":"fixed"}`, false); err != nil {
		t.Fatal(err)
	}
	h, err = s.RecordedHealth(t.Context(), "hub")
	if err != nil || h.RegistryCleanupFailure != "" {
		t.Fatalf("new configuration blocked: %+v %v", h, err)
	}
	// A late refusal from the old configuration cannot block the new one.
	if err := s.RegistryCleanupFailure(t.Context(), *b, fmt.Errorf("old failure")); err != nil {
		t.Fatal(err)
	}
	h, err = s.RecordedHealth(t.Context(), "hub")
	if err != nil || h.RegistryCleanupFailure != "" {
		t.Fatalf("stale refusal blocked new config: %+v %v", h, err)
	}
}
