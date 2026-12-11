package deployment

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flokkit/apptown/internal/apptown/scm"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/database"
	"github.com/flokkit/apptown/internal/ids"
	"github.com/flokkit/apptown/internal/oci"
	"github.com/google/go-containerregistry/pkg/registry"
)

type changeImageAbandonRecorder struct{}

func (changeImageAbandonRecorder) RecordAbandonIn(context.Context, *database.Tx, workflow.AbandonEffects) error {
	return nil
}

// Scratch publication may leave no bundle at all. The daily retention owner
// discovers its tags without local Docker, verifies their project's change
// state, and pauses the whole hub after its first refused delete.
func TestHubCleanupFindsClosedChangesWithoutBundlesAndReportsRefusal(t *testing.T) {
	t.Parallel()
	for _, noLocal := range []bool{false, true} {
		for _, refuses := range []bool{false, true} {
			t.Run(fmt.Sprintf("noLocal=%v/refuses=%v", noLocal, refuses), func(t *testing.T) {
				w := noLocalDockerWorld(t, multipartApp)
				s := w.service(noLocal)
				s.closedChanges = workflow.NewChanges(w.db, nil, nil)
				s.backupImages = keptImageBackups{}
				deletes := 0
				handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
				reg := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodDelete {
						deletes++
						if refuses {
							rw.WriteHeader(http.StatusMethodNotAllowed)
							return
						}
					}
					handler.ServeHTTP(rw, r)
				}))
				t.Cleanup(reg.Close)
				host := strings.TrimPrefix(reg.URL, "http://")
				if _, err := s.env.integrations.Bindings.Upsert(t.Context(), "hub", "container-registry", "direct", `{"url":"`+host+`","group":"team"}`, false); err != nil {
					t.Fatal(err)
				}
				repo, err := s.env.ReleaseRepository(t.Context(), w.project)
				if err != nil {
					t.Fatal(err)
				}
				for _, state := range []string{"shipped", "abandoned", "open"} {
					created, err := database.Transact(t.Context(), w.db, func(tx *database.Tx) (workflow.CreatedChange, error) {
						ch, err := workflow.CreateChangeIn(t.Context(), tx, workflow.ChangeDraft{ProjectID: w.project, Title: state}, "fixture", time.Now())
						if err == nil && state == "shipped" {
							_, err = workflow.TransitionChangeIn(t.Context(), tx, w.project, ch.Change.ID, workflow.ChangeMove{Action: workflow.ShipChange}, time.Now())
						}
						return ch, err
					})
					if err != nil {
						t.Fatal(err)
					}
					if state == "abandoned" {
						if _, err := workflow.NewAbandonments(w.db, changeImageAbandonRecorder{}, &scm.RepositoryLocks{}).Abandon(t.Context(), workflow.Abandonment{ChangeID: created.Change.ID, Who: "fixture", Reason: "no longer needed"}); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := oci.Publish(t.Context(), ociImage(t, state), repo, changeTag(created.Change.ID, ids.Nil, "part-web"), "linux/amd64"); err != nil {
						t.Fatal(err)
					}
				}
				pass, err := s.retainImages(t.Context())
				if err != nil || pass.Unknown != "" {
					t.Fatalf("retention: %+v %v", pass, err)
				}
				result := pass.Stores
				if refuses {
					if deletes != 1 || len(result) == 0 || result[0].Unknown == "" {
						t.Fatalf("refusal: deletes=%d result=%+v", deletes, result)
					}
					h, err := s.env.integrations.RecordedHealth(t.Context(), "hub")
					if err != nil || h.RegistryCleanupFailure == "" || h.OK {
						t.Fatalf("refusal hidden: %+v %v", h, err)
					}
					s.retainImages(t.Context())
					if deletes != 1 {
						t.Fatalf("refused registry retried: %d", deletes)
					}
				} else if deletes != 2 || len(result) != 1 || len(result[0].Deleted) != 2 || result[0].Unknown != "" {
					t.Fatalf("cleanup: deletes=%d result=%+v", deletes, result)
				}
			})
		}
	}
}

func TestScratchCleanupProtectsRecordedDigestsWhileHubExpiryStillApplies(t *testing.T) {
	for _, source := range []string{"release part", "release init", "deployment", "attempt digest", "attempt bundle", "landed bundle"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			w := noLocalDockerWorld(t, multipartApp)
			s := w.service(true)
			s.closedChanges = workflow.NewChanges(w.db, nil, nil)
			reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
			t.Cleanup(reg.Close)
			host := strings.TrimPrefix(reg.URL, "http://")
			if _, err := s.env.integrations.Bindings.Upsert(t.Context(), "hub", "container-registry", "direct", `{"url":"`+host+`","group":"team"}`, false); err != nil {
				t.Fatal(err)
			}
			repo, err := s.env.ReleaseRepository(t.Context(), w.project)
			if err != nil {
				t.Fatal(err)
			}
			change := shippedChangeFixture(t, w.db, w.project)
			image, err := oci.Publish(t.Context(), ociImage(t, source), repo, changeTag(change, ids.Nil, "part-web"), "linux/amd64")
			if err != nil {
				t.Fatal(err)
			}
			ref := repo.Name + "@" + image.Digest
			dep := w.deployment(t, s, "main", w.remote)
			var bundle *ReleaseBundle
			if source == "attempt digest" {
				if _, _, err := s.Outcomes.Admit(t.Context(), Start{DeploymentID: dep.ID, TargetID: dep.TargetID, Key: "recorded", Inputs: Inputs{ImageDigest: ref}}); err != nil {
					t.Fatal(err)
				}
			} else if source == "deployment" {
				// Import an observed historical digest without running an external provider.
				// sql-guarantee: cleanup protects persisted observations independently of bundles.
				if _, err := w.db.SQL().ExecContext(t.Context(), `UPDATE deployments SET image_digest=$1 WHERE id=$2`, ref, dep.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				claim := &claimedAttempt{db: w.db, project: w.project, run: ids.New(time.Now()), step: ids.New(time.Now()), at: 1}
				origin := digestOrigin(claim)
				origin.Registry = repo.Name
				parts, init := map[string]string{}, map[string]string{}
				if source == "release part" {
					parts["web"] = ref
				} else {
					init["seed"] = ref
				}
				id, err := s.Bundles.Cut(t.Context(), w.project, w.revision, parts, init, []byte(multipartApp), origin)
				if err != nil {
					t.Fatal(err)
				}
				if source == "attempt bundle" {
					if _, _, err := s.Outcomes.Admit(t.Context(), Start{DeploymentID: dep.ID, TargetID: dep.TargetID, Key: "recorded", Inputs: Inputs{BundleID: id}}); err != nil {
						t.Fatal(err)
					}
				} else if source == "landed bundle" {
					// A landed change's bundle may be deployed later; nothing names it yet.
				} else if _, err := s.Releases.Start(t.Context(), ReleaseDraft{Source: ReleaseFromBundle, ProjectID: w.project, DeploymentID: dep.ID, Deployment: dep.Name, BundleID: id}, "fixture"); err != nil {
					t.Fatal(err)
				}
				bundle, err = s.Bundles.ByID(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
			}
			result := s.trimClosedChangeImages(t.Context(), "hub")
			if len(result) != 1 || result[0].Unknown != "" || len(result[0].Deleted) != 0 {
				t.Fatalf("protected digest: %+v", result)
			}
			if err := oci.CheckManifest(t.Context(), oci.Source{Reference: ref}); err != nil {
				t.Fatalf("rollback image missing: %v", err)
			}
			if bundle != nil {
				// Explicit release expiry still owns deletion of expired recorded images.
				result = s.trimHub(t.Context(), "hub", []*ReleaseBundle{bundle}, nil)
				if len(result) != 1 || len(result[0].Deleted) != 1 || result[0].Unknown != "" {
					t.Fatalf("hub expiry disabled: %+v", result)
				}
			}
		})
	}
}
