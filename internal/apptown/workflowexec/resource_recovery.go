package workflowexec

import (
	"context"
	"errors"

	"github.com/flokkit/apptown/internal/access"

	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/resources"
	"github.com/flokkit/apptown/internal/apptown/workflow"
)

// ResourceRecovery revisits settled blocked attempts. Refused retries remain
// recorded for the next pass; no running or unknown task is replayed here.
type ResourceRecovery struct {
	Resources    *resources.Service
	Work         *workflow.Service
	Integrations *integration.Service
}

func (p ResourceRecovery) Run(ctx context.Context) error {
	ctx = recoveryContext(ctx)
	bindings, err := p.Integrations.Bindings.All(ctx)
	if err != nil {
		return err
	}
	readings, err := p.Integrations.RecordedHealths(ctx, bindings, nil)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range bindings {
		h := readings[b.Name]
		if h.StateLabel == integration.HealthFailed || h.LastResult == integration.HealthFailed {
			if err := p.Integrations.Bindings.RequestHealthObservation(ctx, b.Name); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := p.Resume(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Resume runs after successful observations without requesting further probes.
// Failed bindings are rechecked only by the five-minute pass.
func (p ResourceRecovery) Resume(ctx context.Context) error {
	ctx = recoveryContext(ctx)
	var errs []error
	blocked, err := p.Work.BlockedSteps(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, b := range blocked {
		recovered, err := p.Resources.Recovered(ctx, b.Block.Resource, b.At)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !recovered {
			continue
		}
		if err := p.Work.RetryBlocked(ctx, b); err != nil {
			var refused *workflow.RetryError
			if !errors.As(err, &refused) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func recoveryContext(ctx context.Context) context.Context {
	return access.WithCaller(ctx, access.Caller{Verified: true, Principal: access.Principal{Kind: "instrument", Name: "system", Instrument: access.SystemInstrument, Via: "resource-recovery"}})
}
