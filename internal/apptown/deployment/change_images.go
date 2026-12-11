package deployment

import (
	"context"
	"errors"
	"strings"

	"github.com/flokkit/apptown/internal/apptown/deployment/internal/deploymentsql"
	"github.com/flokkit/apptown/internal/ids"
	"github.com/flokkit/apptown/internal/oci"
)

type closedChangeReader interface {
	ChangeClosed(context.Context, ids.ID, ids.ID) (bool, error)
}

// trimClosedChangeImages discovers scratch builds without a recorded bundle.
// Its keep set protects every recorded bundle (released or not yet: a landed
// bundle may be deployed later) and deployment digest; expiring recorded
// bundles is the configured release-expiry policy's job (trimHub), not this.
func (s *Service) trimClosedChangeImages(ctx context.Context, name string) []ImageStoreResult {
	hub, _, err := s.env.integrations.Hub(ctx)
	if err != nil || hub == nil {
		return []ImageStoreResult{{Hub: true, Store: "hub/" + name, Unknown: "the hub settings could not be read"}}
	}
	if s.closedChanges == nil {
		return []ImageStoreResult{{Hub: true, Store: "hub/" + name, Unknown: "closed changes could not be read"}}
	}
	health, err := s.env.integrations.RecordedHealth(ctx, name)
	if err != nil {
		return []ImageStoreResult{{Hub: true, Store: "hub/" + name, Unknown: err.Error()}}
	}
	if health.RegistryCleanupFailure != "" {
		return []ImageStoreResult{{Hub: true, Store: "hub/" + name, Unknown: health.RegistryCleanupFailure}}
	}
	projects, err := s.env.projects.All(ctx)
	if err != nil {
		return []ImageStoreResult{{Hub: true, Store: "hub/" + name, Unknown: err.Error()}}
	}
	var results []ImageStoreResult
	for _, project := range projects {
		entry := ImageStoreResult{Hub: true, Store: "hub/" + name + "/" + project.Slug}
		repo, err := s.env.ReleaseRepository(ctx, project.ID)
		if err != nil {
			entry.Unknown = err.Error()
			results = append(results, entry)
			continue
		}
		entry.Store = "hub/" + name + "/" + repo.Name
		entry.Deleted, err = oci.TrimTags(ctx, repo, func(tag string) (bool, error) {
			id := changeImageOwner(tag)
			if id.IsZero() {
				return false, nil
			}
			return s.closedChanges.ChangeClosed(ctx, project.ID, id)
		}, func() ([]string, error) { return s.registryProtectedImages(ctx) })
		if err != nil {
			entry.Unknown = err.Error()
			if errors.Is(err, oci.ErrDeleteRefused) {
				if saveErr := s.env.integrations.RegistryCleanupFailure(ctx, *hub, err); saveErr != nil {
					entry.Unknown += "; recording registry health: " + saveErr.Error()
				}
				results = append(results, entry)
				break // one refusal is enough; do not retry against other repositories
			}
		}
		results = append(results, entry)
	}
	return results
}

// Tags are change-<UUID>-part-<name> or change-<UUID>-init-<name>.
// Unknown names cannot authorize digest deletion.
func changeImageOwner(tag string) ids.ID {
	suffix, ok := strings.CutPrefix(tag, "change-")
	if !ok || len(suffix) <= 36 {
		return ids.Nil
	}
	rest := suffix[36:]
	if !(strings.HasPrefix(rest, "-part-") && len(rest) > 6) && !(strings.HasPrefix(rest, "-init-") && len(rest) > 6) {
		return ids.Nil
	}
	id, _ := ids.Parse(suffix[:36])
	return id
}

func (s *Service) registryProtectedImages(ctx context.Context) ([]string, error) {
	q := deploymentsql.New(s.db.SQL())
	rows, err := q.RetentionBundles(ctx)
	if err != nil {
		return nil, err
	}
	keep, err := q.RegistryProtectedDigests(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		b, err := bundleRecord(row, nil)
		if err != nil {
			return nil, err
		}
		keep = append(keep, bundleImages(b)...)
	}
	return keep, nil
}
