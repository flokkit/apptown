package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/resources"
	"github.com/flokkit/apptown/internal/apptown/secret"
	"github.com/flokkit/apptown/internal/apptown/usage"
)

// A refusal records the captured version and failed model for recovery; a
// rate limit remains a call failure and never poisons the shared binding.
func TestProviderRefusalsMarkOnlyTheBindingVersionUsed(t *testing.T) {
	t.Parallel()
	for _, status := range []int{401, 402, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			g, _ := inferenceFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
			owner := integration.NewService(databaseSuite.New(t), integration.Dependencies{})
			_, err := owner.Bindings.Upsert(t.Context(), "paid", integration.CapModel, "paid", `{}`, false)
			if err != nil {
				t.Fatal(err)
			}
			b, err := owner.Bindings.ByName(t.Context(), "paid")
			if err != nil {
				t.Fatal(err)
			}
			providers, err := g.providers(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			p := providers["paid"]
			p.bindingID = b.ID
			p.version = b.Version
			g.providers = func(context.Context) (map[string]*inferenceProvider, error) { return providers, nil }
			g.health = owner
			call := func() {
				t.Helper()
				rw := httptest.NewRecorder()
				g.ServeHTTP(rw, inferenceRequest("/providers/paid/chat/completions", `{"model":"allowed"}`))
				if rw.Code != status {
					t.Fatalf("status %d: %s", rw.Code, rw.Body.String())
				}
			}
			call()
			h, err := owner.RecordedHealth(t.Context(), "paid")
			if err != nil {
				t.Fatal(err)
			}
			if status == 429 {
				if h.StateLabel != integration.HealthUnknown {
					t.Fatalf("rate limit marked binding: %+v", h)
				}
				return
			}
			want := "out of credit"
			if status == 401 {
				want = "the key was refused"
			}
			if h.Detail != want || h.FailedModel != "allowed" || h.StateLabel != integration.HealthFailed {
				t.Fatalf("failure: %+v", h)
			}
			if _, err = owner.Bindings.Upsert(t.Context(), "paid", integration.CapModel, "paid", `{"model":"paid/new"}`, false); err != nil {
				t.Fatal(err)
			}
			call()
			h, err = owner.RecordedHealth(t.Context(), "paid")
			if err != nil || h.StateLabel != integration.HealthUnknown {
				t.Fatalf("old call poisoned new version: %+v %v", h, err)
			}
		})
	}
}

func TestAskFailedBindingMakesNoProviderCall(t *testing.T) {
	t.Parallel()
	w := newAskWorld(t, "openai-completions", answering(`{}`))
	owner := integration.NewService(w.db, integration.Dependencies{})
	b, err := owner.Bindings.ByName(t.Context(), "native")
	if err != nil {
		t.Fatal(err)
	}
	w.g.health = owner
	w.g.resources = &resources.Service{Bindings: owner}
	if err = owner.MarkFailed(t.Context(), b.ID, b.Version, "out of credit", "judge"); err != nil {
		t.Fatal(err)
	}
	_, _, err = w.g.Ask(t.Context(), narrative)
	var blocked *resources.Blocked
	if !errors.As(err, &blocked) || blocked.Cause != "out of credit" || w.sent.Load() != 0 {
		t.Fatalf("call: %v sent=%d", err, w.sent.Load())
	}
}

func TestModelRecoveryTestsTheFailedModelWithoutADefault(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"openrouter", "openai", "anthropic", "custom"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			status := 402
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/key" {
					fmt.Fprint(w, `{"data":{"limit":null,"limit_remaining":null,"usage":3}}`)
					return
				}
				calls++
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body["model"] != "failed/model" {
					t.Errorf("probed another model: %v", body["model"])
				}
				if body["max_tokens"] != float64(1) && body["max_output_tokens"] != float64(1) {
					t.Errorf("unbounded probe: %v", body)
				}
				w.WriteHeader(status)
				fmt.Fprint(w, `{}`)
			}))
			defer server.Close()
			db := databaseSuite.New(t)
			c := NewCatalog(db, secret.NewService(db, secret.Config{DataDir: t.TempDir()}))
			cfg, _ := json.Marshal(map[string]any{"baseUrl": server.URL, "models": []string{"failed/model"}, "providerDef": map[string]any{"apiKey": "fixture"}})
			b := integration.Binding{Name: provider, Capability: integration.CapModel, ConfigJSON: string(cfg)}
			prior := integration.Health{FailedModel: "failed/model", Detail: "out of credit"}.At(time.Now())
			got := c.CheckModel(t.Context(), b, prior)
			if got.OK || got.Detail != "out of credit" || got.FailedModel != "failed/model" || calls != 1 {
				t.Fatalf("failed probe: %+v calls=%d", got, calls)
			}
			status = 200
			got = c.CheckModel(t.Context(), b, got)
			if !got.OK || calls != 2 {
				t.Fatalf("recovered: %+v calls=%d", got, calls)
			}
			prior.FailedModel = ""
			got = c.CheckModel(t.Context(), b, prior)
			if got.OK || got.Detail != "set a default model so AppTown can test this connection" || calls != 2 {
				t.Fatalf("invented a probe model: %+v calls=%d", got, calls)
			}
		})
	}
}

func TestOpenRouterKeyAllowanceAndOptionalBalance(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, key, credits, want string
		status                   int
		ok, low                  bool
	}{
		{"refused", `{}`, `{}`, "the key was refused", 401, false, false},
		{"limit", `{"data":{"limit":5,"limit_remaining":0,"usage":5}}`, `{}`, "spending limit", 200, false, false},
		{"unknown", `{"data":{"limit":null,"limit_remaining":null,"usage":5}}`, `{}`, "credit not known", 200, true, false},
		{"low", `{"data":{"limit":null,"usage":5}}`, `{"data":{"total_credits":10,"total_usage":7}}`, "credit remaining: $3.00", 200, true, true},
		// An unanswered key check is not evidence the binding is broken; unknown never blocks work.
		{"unanswered", `{}`, `{}`, "OpenRouter key check returned HTTP 503", 503, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			creditCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/credits" {
					creditCalls++
					fmt.Fprint(w, tc.credits)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.key)
			}))
			defer server.Close()
			db := databaseSuite.New(t)
			dir := t.TempDir()
			secrets := secret.NewService(db, secret.Config{DataDir: dir})
			// The secret owner's file is the ordinary daemon test configuration.
			if err := secrets.SetInstance(t.Context(), "BALANCE", "fixture-management", "fixture"); err != nil {
				t.Fatal(err)
			}
			c := NewCatalog(db, secrets)
			cfg := map[string]any{"baseUrl": server.URL, "providerDef": map[string]any{"apiKey": "fixture"}}
			if tc.low {
				cfg["balanceKeyFrom"] = []string{"BALANCE"}
			}
			raw, _ := json.Marshal(cfg)
			got := c.CheckModel(t.Context(), integration.Binding{Name: "openrouter", ConfigJSON: string(raw)}, integration.Health{})
			if got.OK != tc.ok || got.LowCredit != tc.low || !strings.Contains(got.Detail, tc.want) || tc.low && got.Warning == "" {
				t.Fatalf("reading: %+v", got)
			}
			if (tc.status == 503) != (got.StateLabel == integration.HealthUnknown) {
				t.Fatalf("state: %+v", got)
			}
			if !tc.low && creditCalls != 0 {
				t.Fatal("read account credit without a management key")
			}
		})
	}
}

func TestOpenRouterUsageDifferenceUsesOnlyCompleteBindingSpend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		delta      float64
		incomplete string
		unpriced   int64
		want       string
	}{
		{"difference", 5, "", 0, "unrecorded spend: $3.00"},
		{"tolerance", 2.10, "", 0, ""},
		{"incomplete", 5, "transcript unreadable", 0, "unrecorded spend: not known"},
		{"unpriced", 5, "", 1, "unrecorded spend: not known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			value := 10.0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"data":{"usage":%f}}`, value) }))
			defer server.Close()
			db := databaseSuite.New(t)
			c := NewCatalog(db, secret.NewService(db, secret.Config{DataDir: t.TempDir()}))
			at := time.Now().Add(-time.Minute)
			c.Now = func() time.Time { return at }
			raw, _ := json.Marshal(map[string]any{"baseUrl": server.URL, "providerDef": map[string]any{"apiKey": "fixture"}})
			b := integration.Binding{Name: "openrouter", ConfigJSON: string(raw)}
			prior := c.CheckModel(t.Context(), b, integration.Health{})
			if err := usage.New(db).Record(t.Context(), usage.Entry{Actor: "system", Kind: "step", Provider: "openrouter"}, usage.Totals{Total: 20, CostMicros: 2_000_000, Unpriced: tc.unpriced}, tc.incomplete); err != nil {
				t.Fatal(err)
			}
			value += tc.delta
			at = time.Now().Add(time.Minute)
			got := c.CheckModel(t.Context(), b, prior)
			if tc.want == "" && got.Warning != "" || tc.want != "" && !strings.Contains(got.Detail, tc.want) {
				t.Fatalf("comparison: %+v", got)
			}
			// Replacing the credential starts a fresh baseline even for this version.
			raw, _ = json.Marshal(map[string]any{"baseUrl": server.URL, "providerDef": map[string]any{"apiKey": "replacement"}})
			b.ConfigJSON = string(raw)
			got = c.CheckModel(t.Context(), b, prior)
			if strings.Contains(got.Detail, "unrecorded spend") {
				t.Fatalf("key change reused baseline: %+v", got)
			}
		})
	}
}

func TestRecoveryAndUsageReadingsAreDatedWhenTheirAnswersArrive(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	var seconds atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seconds.Add(1)
		if r.URL.Path == "/key" {
			fmt.Fprint(w, `{"data":{"usage":3}}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	db := databaseSuite.New(t)
	c := NewCatalog(db, secret.NewService(db, secret.Config{DataDir: t.TempDir()}))
	c.Now = func() time.Time { return start.Add(time.Duration(seconds.Load()) * time.Second) }
	raw, _ := json.Marshal(map[string]any{"baseUrl": server.URL, "providerDef": map[string]any{"apiKey": "fixture"}})
	h := c.CheckModel(t.Context(), integration.Binding{Name: "openrouter", ConfigJSON: string(raw)}, integration.Health{FailedModel: "failed/model"}.At(start))
	at, err := time.Parse(time.RFC3339Nano, h.CheckedAt)
	if err != nil || !h.OK || !at.Equal(start.Add(2*time.Second)) || h.ProviderUsage == nil || !h.ProviderUsage.At.Equal(start.Add(time.Second)) {
		t.Fatalf("reading dated before its answer: %+v %v", h, err)
	}
}
