package integration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestFailuresKeepUsageBaselineAndFenceRecoveryNotifications(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 11, 0, 0, 0, 123456000, time.UTC)
	s := NewService(testDB(t), Dependencies{Now: func() time.Time { return at }})
	if _, err := s.Bindings.Upsert(t.Context(), "model", CapModel, "custom", `{}`, false); err != nil {
		t.Fatal(err)
	}
	b, err := s.Bindings.ByName(t.Context(), "model")
	if err != nil {
		t.Fatal(err)
	}
	notifications := 0
	s.OnRecovery(func(context.Context) error { notifications++; return nil })
	usage := &ProviderUsage{Usage: 2, At: at, Key: "key-identity"}
	if err := s.saveHealth(t.Context(), *b, Health{OK: true, ProviderUsage: usage}.At(at)); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFailed(t.Context(), b.ID, b.Version, "out of credit", "the/model"); err != nil {
		t.Fatal(err)
	}
	h, err := s.RecordedHealth(t.Context(), b.Name)
	if err != nil || h.ProviderUsage == nil || *h.ProviderUsage != *usage || h.FailedModel != "the/model" || h.CheckedAt != at.Format(time.RFC3339Nano) {
		t.Fatalf("lost failure facts: %+v %v", h, err)
	}
	r, err := s.ResourceReading(t.Context(), b.Name)
	if err != nil || !r.Failed || r.Cause != "out of credit" {
		t.Fatalf("gate: %+v %v", r, err)
	}
	if _, err = s.Bindings.Upsert(t.Context(), b.Name, CapModel, "custom", `{"model":"model/default"}`, false); err != nil {
		t.Fatal(err)
	}
	if err = s.saveHealth(t.Context(), *b, Health{OK: true}.At(at)); err != nil {
		t.Fatal(err)
	}
	if notifications != 1 {
		t.Fatalf("old version emitted recovery: %d", notifications)
	}
	r, err = s.ResourceReading(t.Context(), b.Name)
	if err != nil || r.Failed || !r.SuccessfulAt.IsZero() {
		t.Fatalf("unchecked new version: %+v %v", r, err)
	}
	current, err := s.Bindings.ByName(t.Context(), b.Name)
	if err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Microsecond)
	if err = s.saveHealth(t.Context(), *current, Health{OK: true}.At(at)); err != nil {
		t.Fatal(err)
	}
	h, err = s.RecordedHealth(t.Context(), b.Name)
	if err != nil || h.ProviderUsage != nil || notifications != 2 {
		t.Fatalf("new version reused baseline: %+v notifications=%d %v", h, notifications, err)
	}
}

func TestRegistryUploadMustBeAcceptedAndCancelled(t *testing.T) {
	t.Parallel()
	for _, code := range []int{202, 500, 401} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			deletes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, password, ok := r.BasicAuth()
				if !ok || user != "robot" || password != "fixture" {
					t.Error("missing registry credential")
				}
				switch r.Method {
				case "POST":
					if r.URL.Path != "/v2/team/project/blobs/uploads/" {
						t.Errorf("wrong repository: %s", r.URL.Path)
					}
					w.Header().Set("Location", r.URL.Path+"test-upload")
					w.WriteHeader(code)
				case "DELETE":
					deletes++
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected method: %s", r.Method)
				}
			}))
			defer server.Close()
			address, _ := url.Parse(server.URL)
			h := registryUploadCheck(t.Context(), server.Client(), address, "robot", "fixture", "team/project")
			if h.OK != (code == 202) || deletes != map[bool]int{true: 1, false: 0}[code == 202] {
				t.Fatalf("upload reading: %+v deletes=%d", h, deletes)
			}
		})
	}
}

func TestRegistryWithoutARepositoryDoesNotClaimUploadsWork(t *testing.T) {
	t.Parallel()
	address, _ := url.Parse("https://registry.example.com/v2/")
	h := registryUploadCheck(t.Context(), http.DefaultClient, address, "robot", "fixture", "")
	if h.OK || h.StateLabel != HealthUnknown || h.Detail != "Create a project so AppTown can test registry uploads" {
		t.Fatalf("unproven uploads: %+v", h)
	}
}

func TestRegistryNeverSendsUploadCredentialToAnotherDestination(t *testing.T) {
	t.Parallel()
	for _, location := range []string{"https://elsewhere.example.com/upload", "/v2/other/blobs/uploads/test", ""} {
		t.Run(location, func(t *testing.T) {
			t.Parallel()
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Location", location)
				w.WriteHeader(202)
			}))
			defer server.Close()
			address, _ := url.Parse(server.URL)
			h := registryUploadCheck(t.Context(), server.Client(), address, "robot", "fixture", "team/project")
			if h.OK || requests != 1 || !strings.Contains(h.Detail, "unsafe upload location") {
				t.Fatalf("unsafe cancellation: %+v requests=%d", h, requests)
			}
		})
	}
}

// A passing reading stands even when resuming waiting work fails; the
// five-minute pass is the backstop, and Test connection reports the check.
func TestAFailedRecoveryPromptDoesNotFailThePassingCheck(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	s := NewService(testDB(t), Dependencies{Now: func() time.Time { return at }})
	if _, err := s.Bindings.Upsert(t.Context(), "model", CapModel, "custom", `{}`, false); err != nil {
		t.Fatal(err)
	}
	b, err := s.Bindings.ByName(t.Context(), "model")
	if err != nil {
		t.Fatal(err)
	}
	s.OnRecovery(func(context.Context) error { return errors.New("one step could not be retried") })
	if err := s.saveHealth(t.Context(), *b, Health{OK: true}.At(at)); err != nil {
		t.Fatalf("passing check reported as failed: %v", err)
	}
	if h, err := s.RecordedHealth(t.Context(), b.Name); err != nil || h.StateLabel != HealthPassed {
		t.Fatalf("reading: %+v %v", h, err)
	}
}

// An old failed reading is no longer a known failure: unknown health never
// holds work back, so a stalled check cannot block work indefinitely.
func TestAnOldFailedReadingNoLongerBlocksWork(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	s := NewService(testDB(t), Dependencies{Now: func() time.Time { return at }})
	if _, err := s.Bindings.Upsert(t.Context(), "model", CapModel, "custom", `{}`, false); err != nil {
		t.Fatal(err)
	}
	b, err := s.Bindings.ByName(t.Context(), "model")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFailed(t.Context(), b.ID, b.Version, "out of credit", "the/model"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.ResourceReading(t.Context(), b.Name); err != nil || !r.Failed {
		t.Fatalf("current failure: %+v %v", r, err)
	}
	at = at.Add(healthStaleAfter + time.Minute)
	if r, err := s.ResourceReading(t.Context(), b.Name); err != nil || r.Failed || !r.SuccessfulAt.IsZero() {
		t.Fatalf("old failure still blocks or proves recovery: %+v %v", r, err)
	}
}
