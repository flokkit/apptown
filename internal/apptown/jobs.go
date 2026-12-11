package apptown

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/flokkit/apptown/internal/apptown/workflowexec"

	"github.com/flokkit/apptown/internal/apptown/dataprotection"
	"github.com/flokkit/apptown/internal/apptown/deployment"
	"github.com/flokkit/apptown/internal/apptown/identity"
	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/jobs"
	"github.com/flokkit/apptown/internal/apptown/maintenance"
	"github.com/flokkit/apptown/internal/apptown/preview"
	"github.com/flokkit/apptown/internal/database"
	"github.com/flokkit/apptown/internal/ids"
)

// Jobs: AppTown's own work (design/subsystems/jobs.md). River owns queue
// execution and retries; these handlers own domain outcomes and external-effect
// identity. A queue receipt is diagnostic, never authority to repeat a release.

// backupAfterRelease takes a set once a release is live on a Docker host,
// in the background: a release is the moment the data is worth keeping
// and the moment before the next change to it.
func (b backupRequests) AfterRelease(projectID ids.ID, deploymentName string) {
	// It follows a release that has happened, from callers with no context
	// to give: asked on the App's lifetime, though that ends.
	ctx := context.WithoutCancel(b.life)
	if err := b.RequestBackup(ctx, projectID.String()+"/"+deploymentName, "release"); err != nil {
		log.Printf("backup after release %d/%s: asking: %v", projectID, deploymentName, err)
	}
}

// Backup requests can be admitted before workers are constructed. Their durable
// format and one-attempt budget are identical to the scheduled backup job.
type backupRequests struct {
	db   *database.DB
	life context.Context // the App's lifetime, for AfterRelease
}

func (b backupRequests) RequestBackup(ctx context.Context, key, trigger string) error {
	_, err := database.Transact(ctx, b.db, func(tx *database.Tx) (bool, error) {
		on, err := identity.FeatureEnabledIn(ctx, tx, "backups")
		if err != nil || !on {
			return false, err
		}
		err = jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: "backup", Key: key, Values: map[string]any{"trigger": trigger}})
		return err == nil, err
	})
	return err
}

// All disk observation requests share one durable identity. River coalesces
// pending and running requests; handlers never collect disks on the read path.
type diskObservationRequests struct{ db *database.DB }

func (r diskObservationRequests) requestDiskObservation(ctx context.Context) error {
	return r.db.InTx(ctx, func(tx *database.Tx) error {
		return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: diskObservationJob, Key: "instance"})
	})
}

// Inventory observation shares the existing provider refresh operation and key.
type inventoryRequests struct{ db *database.DB }

func (r inventoryRequests) requestInventory(ctx context.Context, name string) error {
	return r.db.InTx(ctx, func(tx *database.Tx) error {
		return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: "inventory", Key: name})
	})
}

type capacityObservationRequests struct{ db *database.DB }

func (r capacityObservationRequests) requestCapacityObservation(ctx context.Context, id ids.ID, revision int64) error {
	return r.db.InTx(ctx, func(tx *database.Tx) error {
		return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: deployment.CapacityObservationJob, Key: id.String() + "/" + strconv.FormatInt(revision, 10)})
	})
}

type protectionObservationRequests struct{ db *database.DB }

func (r protectionObservationRequests) RequestProtectionObservation(ctx context.Context, id ids.ID, identity string) error {
	return r.db.InTx(ctx, func(tx *database.Tx) error {
		return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: dataprotection.ProtectionObservationJob, Key: id.String() + "/" + identity})
	})
}

// A configured worker's observations have one durable identity, including while
// running. A new endpoint never inherits an old endpoint's queued observation.
type workerObservationRequests struct{ db *database.DB }

func (r workerObservationRequests) RequestWorkerObservation(ctx context.Context, identity string) error {
	return r.db.InTx(ctx, func(tx *database.Tx) error {
		return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: workerObservationJob, Key: identity})
	})
}

// infrastructureChecks binds periodic and post-act admission to the owners it
// needs. Domain callbacks retain these collaborators, not the whole App.
type infrastructureChecks struct {
	recovery          workflowexec.ResourceRecovery
	worker            *maintenance.WorkerObserver
	targets           *deployment.Targets
	deployments       *deployment.Deployments
	deploymentService *deployment.Service
	protection        *dataprotection.ProtectionObserver
	integrations      *integration.Service
	inventory         *deployment.InventoryReadings
	db                *database.DB
	now               func() time.Time
	life              context.Context
}

func infrastructureChecksFor(a *App) infrastructureChecks {
	return infrastructureChecks{recovery: resourceRecoveryFor(a), worker: a.workerObserver, targets: a.targets, deployments: a.deployments, deploymentService: a.Deployment, protection: a.protectionObserver, inventory: a.inventory, integrations: a.Integrations, db: a.DB, life: a.life, now: a.cfg.clock.Now}
}

// Run admits the same per-target jobs on every five-minute tick.
// The pass enumerates current targets, including the built-in local target.
func (c infrastructureChecks) Run(ctx context.Context, _ string, _ map[string]any) (map[string]any, error) {
	var errs []error
	if err := c.recovery.Run(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := c.worker.Request(ctx); err != nil {
		errs = append(errs, err)
	}
	targets, err := c.targets.All(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list targets: %w", err))
	}
	for _, target := range targets {
		if target.Status == deployment.TargetRetired {
			continue
		}
		if err := c.db.InTx(ctx, func(tx *database.Tx) error {
			return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: deployment.TargetObservationJob, Key: target.ID.String() + "/" + strconv.FormatInt(target.SettingsRevision, 10)})
		}); err != nil {
			errs = append(errs, err)
		}
		if target.Kind != deployment.KindDockerHost {
			if err := (inventoryRequests{db: c.db}).requestInventory(ctx, target.Name); err != nil {
				errs = append(errs, fmt.Errorf("%s inventory: %w", target.Name, err))
			}
			if err := (capacityObservationRequests{db: c.db}).requestCapacityObservation(ctx, target.ID, target.SettingsRevision); err != nil {
				errs = append(errs, fmt.Errorf("%s capacity: %w", target.Name, err))
			}
		}
	}
	deployments, err := c.deployments.All(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list deployments: %w", err))
	}
	// Every deployment's resources are read, a preview's too: it runs on
	// a host like any other.
	for _, dep := range deployments {
		key, err := c.deploymentService.DetailObservationKey(ctx, dep.ID)
		if err != nil {
			errs = append(errs, err)
		} else if err := c.db.InTx(ctx, func(tx *database.Tx) error {
			return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: deployment.DetailObservationJob, Key: key})
		}); err != nil {
			errs = append(errs, err)
		}
	}

	for _, kind := range []string{preview.ObservationJob, integration.ErrorObservationJob, dataprotection.StoreObservationJob} {
		if err := c.db.InTx(ctx, func(tx *database.Tx) error {
			return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: kind, Key: "instance"})
		}); err != nil {
			errs = append(errs, err)
		}
	}
	if err := (diskObservationRequests{db: c.db}).requestDiskObservation(ctx); err != nil {
		errs = append(errs, fmt.Errorf("instance disks: %w", err))
	}
	return nil, errors.Join(errs...)
}

// RunHourly checks protection and connection health, whose answers change over hours.
func (c infrastructureChecks) RunHourly(ctx context.Context, _ string, _ map[string]any) (map[string]any, error) {
	var errs []error
	deployments, err := c.deployments.All(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list deployments: %w", err))
	}
	for _, dep := range deployments {
		if dep.Kind != deployment.Standing {
			continue
		}
		if err := c.protection.Request(ctx, dep.ID); err != nil {
			errs = append(errs, fmt.Errorf("%s protection: %w", dep.ID, err))
		}
	}
	bindings, err := c.integrations.Bindings.All(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, b := range bindings {
		if !b.HasAutomaticCheck() {
			continue
		}
		if err := c.integrations.Bindings.RequestHealthObservation(ctx, b.Name); err != nil {
			errs = append(errs, err)
		}
	}

	return nil, errors.Join(errs...)
}

// Applied queues fresh detail and protection checks after every act,
// including a failed or uncertain deploy, which may have changed the target
// too. Other targets' inventory is marked out of date and read again; Docker
// inventory and capacity remain owned by the host reader loop.
func (c *infrastructureChecks) Applied(targetID, deploymentID ids.ID) {
	ctx := context.WithoutCancel(c.life)
	target, err := c.targets.ByID(ctx, targetID)
	if err != nil {
		log.Printf("infrastructure: finding changed target: %v", err)
		return
	}
	if target.Kind != deployment.KindDockerHost {
		if err := c.inventory.Invalidate(ctx, target.Name); err != nil {
			log.Printf("infrastructure: invalidating %s: %v", target.Name, err)
		}
		err = c.db.InTx(ctx, func(tx *database.Tx) error {
			return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: "inventory", Key: target.Name + "/act", Values: map[string]any{"target": target.Name}})
		})
		if err != nil {
			log.Printf("infrastructure: scheduling %s after an act: %v", target.Name, err)
		}

		if err := c.db.InTx(ctx, func(tx *database.Tx) error {
			key := target.ID.String() + "/" + strconv.FormatInt(target.SettingsRevision, 10) + "/" + ids.New(c.now()).String()
			return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: deployment.CapacityObservationJob, Key: key})
		}); err != nil {
			log.Printf("infrastructure: scheduling capacity after an act: %v", err)
		}
	}
	if !deploymentID.IsZero() {
		if err := c.deployments.OweChecks(ctx, deploymentID); err != nil {
			log.Printf("infrastructure: recording checks owed: %v", err)
			return
		}
		if err := c.requestDeployment(ctx, deploymentID); err != nil {
			log.Printf("infrastructure: checking changed deployment %s: %v", deploymentID, err)
		}
	}

}

// request starts collection without waiting for the first periodic tick.
func (c infrastructureChecks) request(ctx context.Context) error {
	return c.db.InTx(ctx, func(tx *database.Tx) error {
		for _, operation := range []string{infrastructureCheckJob, hourlyInfrastructureCheckJob} {
			if err := (jobQueue{}).EnqueueIn(ctx, tx, jobs.Request{Operation: operation, Key: passScheduledKey}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (c infrastructureChecks) requestDeployment(ctx context.Context, id ids.ID) error {
	key, err := c.deploymentService.DetailObservationKey(ctx, id)
	if err != nil {
		return err
	}
	err = c.db.InTx(ctx, func(tx *database.Tx) error {
		return jobQueue{}.EnqueueIn(ctx, tx, jobs.Request{Operation: deployment.DetailObservationJob, Key: key})
	})
	return errors.Join(err, c.protection.Request(ctx, id))
}

func resourceRecoveryFor(a *App) workflowexec.ResourceRecovery {
	return workflowexec.ResourceRecovery{Resources: a.capacity.Resources, Work: a.Work, Integrations: a.Integrations}
}
