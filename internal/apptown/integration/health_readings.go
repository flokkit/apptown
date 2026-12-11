package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/flokkit/apptown/internal/apptown/integration/internal/integrationsql"
	"github.com/flokkit/apptown/internal/apptown/jobs"
	"github.com/flokkit/apptown/internal/apptown/resources"
	"github.com/flokkit/apptown/internal/ids"
)

const HealthObservationJob = "integration-health"

const healthStaleAfter = 75 * time.Minute

// HealthChecker runs only in a collection job, never while a page reads.
// Binding configuration and version are captured before the check starts.
type HealthChecker interface {
	CheckBinding(context.Context, Binding) Health
}

// observeHealth records only a result for the binding version it checked.
// Reconfiguration while a provider is answering cannot renew the new binding.
func (s *Service) observeHealth(ctx context.Context, name string, checker HealthChecker) error {
	b, err := s.Bindings.ByName(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrNoBinding, name)
	}
	if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, b.HealthCheckTimeout())
	defer stop()
	h := checker.CheckBinding(ctx, *b).ForDisplay()
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && b.HasAutomaticCheck() {
		h = Health{Detail: "The connection check timed out."}.At(s.now())
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.saveHealth(finish, *b, h)
}

// TestSaved runs the observation operation immediately for the saved settings.
// The periodic job uses the same checker and version-fenced write.
func (s *Service) TestSaved(ctx context.Context, name string, checker HealthChecker) (Health, error) {
	if err := s.observeHealth(ctx, name, checker); err != nil {
		return Health{}, err
	}
	return s.RecordedHealth(ctx, name)
}

func (s *Service) saveHealth(ctx context.Context, b Binding, h Health) error {
	// An unsupported automatic check cannot erase a real manual result.
	if !h.Checked && !h.NotSetUp {
		return nil
	}
	priorRaw, err := integrationsql.New(s.Bindings.db.SQL()).BindingHealth(ctx, b.Name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var prior Health
	if err == nil {
		if err := json.Unmarshal(priorRaw, &prior); err != nil {
			return err
		}
	}
	if h.ProviderUsage == nil {
		h.ProviderUsage = prior.ProviderUsage
	}
	if h.StateLabel == HealthFailed && h.FailedModel == "" {
		h.FailedModel = prior.FailedModel
	}
	if h.StateLabel == HealthPassed {
		good := h
		good.LastGood = nil
		h.LastGood = &good
	} else {
		h.LastGood = prior.LastGood
		if h.StateLabel == HealthFailed {
			h.FailedAt, h.Failure = h.CheckedAt, h.Detail
		}
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	n, err := integrationsql.New(s.Bindings.db.SQL()).SaveBindingHealth(ctx, integrationsql.SaveBindingHealthParams{ID: b.ID, Version: int64(b.Version), Payload: raw})
	if err == nil && n > 0 && h.StateLabel == HealthPassed && s.recovered != nil {
		// The reading is recorded; resuming waiting work is a prompt, not part of
		// it. A failed prompt must not make the check or Test connection fail.
		// The five-minute pass reconsiders the same blocked steps.
		if notifyErr := s.recovered(ctx); notifyErr != nil {
			log.Printf("integration %s: resuming waiting work after a passing check: %v", b.Name, notifyErr)
		}
	}
	return err
}

// RecordedHealth is the sole reading used by the integration list and Attention.
// Results older than seventy-five minutes show their age. Automatic results expire
// after six hours, including explicit tests. Kinds without an automatic
// check supply no Attention coverage.
func (s *Service) RecordedHealth(ctx context.Context, name string) (Health, error) {
	b, err := s.Bindings.ByName(ctx, name)
	if err != nil {
		return Health{}, err
	}
	uses, err := s.Attachments.ProjectsByBinding(ctx)
	if err != nil {
		return Health{}, err
	}
	health, err := s.RecordedHealths(ctx, []Binding{*b}, uses)
	return health[name], err
}

// RecordedHealths classifies current-version evidence using the caller's bindings and attachments.
func (s *Service) RecordedHealths(ctx context.Context, bindings []Binding, uses map[string][]AttachedProject) (map[string]Health, error) {
	rows, err := integrationsql.New(s.Bindings.db.SQL()).BindingHealths(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Health, len(bindings))
	for _, b := range bindings {
		h := Health{Automatic: b.HasAutomaticCheck(), StateLabel: HealthUnknown, Detail: "Waiting for the first background check."}
		if !h.Automatic {
			h.Detail = "No automatic check."
			out[b.Name] = h
			continue
		}
		for _, row := range rows {
			if row.ID == b.ID && row.Version == int64(b.Version) {
				if err := json.Unmarshal(row.Payload, &h); err != nil {
					return nil, err
				}
				h.Automatic = true
				break
			}
		}
		if h.StateLabel == HealthNotSetUp {
			h.NotSetUp = true
			if len(uses[b.Name]) > 0 {
				h.NotSetUp = false
				h.StateLabel = HealthFailed
				h.Detail = "A required integration is not set up. An administrator must add its configuration."
			}
		}
		h.LastResult = h.StateLabel
		if at, err := time.Parse(time.RFC3339, h.CheckedAt); err == nil {
			age := s.now().Sub(at)
			h.Stale = age > healthStaleAfter
			if age > 6*time.Hour {
				h.StateLabel = HealthUnknown
				h.Expired = true
				h.Detail = "The last check is more than six hours old. An administrator can test this connection."
			}
		}
		if h.RegistryCleanupFailure != "" {
			h.OK, h.StateLabel, h.LastResult, h.Expired = false, HealthFailed, HealthFailed, false
			h.Detail = h.RegistryCleanupFailure
		}
		out[b.Name] = h
	}
	return out, nil
}

// healthObservationKey coalesces work only for the same binding settings.
func (b Binding) healthObservationKey() string { return b.Name + "/" + strconv.Itoa(b.Version) }

func (s *Service) RunHealthObservation(ctx context.Context, key string, checker HealthChecker) error {
	name, version, ok := strings.Cut(key, "/")
	if !ok {
		return jobs.Permanent(errors.New("invalid integration observation identity"))
	}
	b, err := s.Bindings.ByName(ctx, name)
	if err != nil {
		return err
	}
	if strconv.Itoa(b.Version) != version {
		return nil
	}
	return s.observeHealth(ctx, name, checker)
}

// MarkFailed records the settings and model actually used by a refused operation.
// A later configuration version cannot inherit this failure.
func (s *Service) MarkFailed(ctx context.Context, id ids.ID, version int, cause, model string) error {
	b, err := s.Bindings.ByID(ctx, id)
	if err != nil {
		return err
	}
	b.Version = version
	h := Health{Detail: cause, FailedModel: model}.At(s.now())
	return s.saveHealth(ctx, *b, h)
}

// ResourceReading supplies the shared gate from the same health used by Attention.
func (s *Service) ResourceReading(ctx context.Context, name string) (resources.Reading, error) {
	h, err := s.RecordedHealth(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return resources.Reading{}, nil
	}
	if err != nil {
		return resources.Reading{}, err
	}
	if h.Stale || h.Expired {
		return resources.Reading{}, nil
	}
	if h.StateLabel == HealthFailed {
		b, err := s.Bindings.ByName(ctx, name)
		if err != nil {
			return resources.Reading{}, err
		}
		return resources.Reading{Failed: true, Cause: h.Detail, Title: b.DisplayLabel}, nil
	}
	if h.StateLabel == HealthPassed {
		at, err := time.Parse(time.RFC3339Nano, h.CheckedAt)
		return resources.Reading{SuccessfulAt: at}, err
	}
	return resources.Reading{}, nil
}
