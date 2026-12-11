package oci

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// The registry's digest deletion cannot distinguish tags. Both shared tags and
// untagged recorded digests must protect an image, including when the shared
// change tag is encountered before its release or open-change tag.
func TestChangeCleanupDeletesOnlyExclusivelyEligibleManifests(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"closed", "release", "run", "open", "unknown", "recorded", "unreadable", "refused", "unavailable", "read-failed"} {
		t.Run(scenario, func(t *testing.T) {
			deletes := 0
			cleaning := false
			host := newRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodDelete {
						deletes++
						if scenario == "unavailable" {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						if scenario == "refused" {
							w.WriteHeader(http.StatusMethodNotAllowed)
							return
						}
					}
					if cleaning && scenario == "read-failed" && r.Method == http.MethodHead {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			repo := Repository{Name: host + "/team/app"}
			img := newImage(t, "amd64", "cleanup "+scenario)
			if _, err := Publish(t.Context(), img.files, repo, "change-closed-part-web", "linux/amd64"); err != nil {
				t.Fatal(err)
			}
			if scenario == "release" || scenario == "run" || scenario == "open" || scenario == "unknown" {
				if err := Tag(t.Context(), repo, img.digest(), scenario+"-tag"); err != nil {
					t.Fatal(err)
				}
			}
			var keep []string
			if scenario == "recorded" {
				keep = []string{repo.Name + "@" + img.digest()}
			}
			cleaning = true
			deleted, err := TrimTags(context.Background(), repo, func(tag string) (bool, error) {
				if scenario == "unreadable" {
					return false, errors.New("change unavailable")
				}
				return strings.HasPrefix(tag, "change-closed-"), nil
			}, func() ([]string, error) { return keep, nil })
			wantDeletes := 0
			if scenario == "closed" || scenario == "refused" || scenario == "unavailable" {
				wantDeletes = 1
			}
			if deletes != wantDeletes {
				t.Fatalf("%d deletes, want %d", deletes, wantDeletes)
			}
			if scenario == "unreadable" || scenario == "refused" || scenario == "unavailable" || scenario == "read-failed" {
				if err == nil {
					t.Fatal("failure hidden")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if scenario == "refused" && !errors.Is(err, ErrDeleteRefused) {
				t.Fatalf("refusal unclassified: %v", err)
			}
			if scenario == "unavailable" && errors.Is(err, ErrDeleteRefused) {
				t.Fatalf("temporary failure blocked future cleanup: %v", err)
			}
			if scenario == "closed" && len(deleted) != 1 {
				t.Fatalf("removed %v", deleted)
			}
		})
	}
}
