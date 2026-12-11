package apptown

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/flokkit/apptown/internal/apptown/agentenv"
	"github.com/flokkit/apptown/internal/apptown/deployment"
	"github.com/flokkit/apptown/internal/apptown/inference"
	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/verification"
	"github.com/flokkit/apptown/internal/clock"
	"github.com/flokkit/apptown/internal/deploy/digitalocean"
	"github.com/flokkit/apptown/internal/deploy/docker"
	"github.com/flokkit/apptown/internal/execution"
	"github.com/flokkit/apptown/internal/gitlab"
	"github.com/flokkit/apptown/internal/strs"

	"github.com/flokkit/apptown/internal/apptown/secret"
)

type connectorHealth struct {
	secrets      *secret.Service
	docker       *docker.Scope
	deployment   *deployment.Service
	providers    *deployment.Providers
	integrations *integration.Service
	inference    *inference.Catalog
	agentImage   string
	// With no local Docker, the worker answers for the agent image and
	// pulls a scanner's image.
	worker *execution.WorkerTasks
	images verification.CheckImage
	now    func() time.Time // AppTown's clock, which dates a reading
}

func connectorHealthFor(a *App) connectorHealth {
	return connectorHealth{secrets: a.Secrets, docker: &a.docker, deployment: a.Deployment, providers: a.targetProviders, integrations: a.Integrations, inference: a.providers, agentImage: a.cfg.agentImage,
		worker: a.cfg.worker, images: checksFor(a).Image, now: a.cfg.clock.Now}
}

// Health is an integration's reading: the kind's check, run now, or an
// unchecked reading for a kind AppTown has no check for.
func (h connectorHealth) Health(ctx context.Context, capability, provider string, cfgSecretEnv []string) integration.Health {
	return h.reading(h.check(ctx, capability, provider, cfgSecretEnv))
}

// Test runs a provider's connectivity/validity check against a DRAFT
// config — the Harness trick: find out before saving.
func (h connectorHealth) Test(ctx context.Context, capability, provider string, config map[string]any) integration.Health {
	return h.reading(h.test(ctx, capability, provider, config))
}

// reading stamps a check's result with the time it ran; a kind with no
// check gets an unchecked reading.
func (h connectorHealth) reading(got integration.Health, checked bool) integration.Health {
	if !checked {
		return integration.Health{}
	}
	return got.At(clock.Or(h.now)())
}

// check is the kind's live check; checked is false when there is none.
func (h connectorHealth) check(ctx context.Context, capability, provider string, cfgSecretEnv []string) (_ integration.Health, checked bool) {
	switch capability {
	case integration.CapSCM:
		gl, err := configuredGitLab(ctx, h.secrets)
		if err != nil {
			return integration.Health{NotSetUp: errors.Is(err, gitlab.ErrNotConfigured), OK: false, Detail: err.Error()}, true
		}
		var user struct {
			Username string `json:"username"`
		}
		if err := gl.Do(ctx, "GET", "/user", nil, &user); err != nil {
			return integration.Health{OK: false, Detail: strs.Truncate(err.Error(), 120)}, true
		}
		return integration.Health{OK: true, Detail: "authenticated as " + user.Username}, true
	case integration.CapSecrets:
		// Each store answers for itself: a count of everything AppTown
		// resolves said a store with no credentials was working.
		switch provider {
		case secret.StoreInfisical:
			if err := h.secrets.CheckInfisical(ctx); err != nil {
				return integration.Health{NotSetUp: errors.Is(err, secret.ErrInfisicalNotSetUp), OK: false, Detail: strs.Truncate(err.Error(), 200)}, true
			}
			return integration.Health{OK: true, Detail: "read its secrets just now"}, true
		case secret.StoreInternal:
			if err := h.secrets.CheckBuiltIn(ctx); err != nil {
				return integration.Health{OK: false, Detail: strs.Truncate(err.Error(), 200)}, true
			}
			return integration.Health{OK: true, Detail: "its key is readable in AppTown's own database"}, true
		}
		return integration.Health{}, false
	case integration.CapExecutor, integration.CapDeploy:
		if capability == integration.CapDeploy && provider != "docker" {
			// Another provider's deploys (Portainer) are not Docker's:
			// AppTown's daemon says nothing about them.
			return integration.Health{}, false
		}
		if h.docker.Absent() {
			return h.onWorker(ctx, capability), true
		}
		if _, err := exec.LookPath("docker"); err != nil || !h.docker.OK(ctx, "info", "--format", "ok") {
			return integration.Health{OK: false, Detail: "docker daemon unreachable"}, true
		}
		detail := "daemon ok"
		if capability == integration.CapExecutor {
			_, found, err := h.docker.Image(ctx, h.agentImage)
			if err != nil {
				return integration.Health{OK: false, Detail: err.Error()}, true
			}
			if !found {
				return integration.Health{OK: false, Detail: "image " + h.agentImage + " missing"}, true
			}
			detail = "daemon ok · image " + h.agentImage + " present"
		}
		return integration.Health{OK: true, Detail: detail}, true
	case integration.CapModel:
		if len(cfgSecretEnv) > 0 {
			return h.integrations.CheckModelCredentials(ctx, cfgSecretEnv), true
		}
		return integration.Health{OK: true, Detail: "pi default (no override)"}, true
	}
	return integration.Health{}, false
}

// onWorker is the executor's and Docker deploys' health on an AppTown with no
// Docker of its own: the worker reports the agent image, and Docker
// deploys are as healthy as the attached Docker hosts they go to.
func (h connectorHealth) onWorker(ctx context.Context, capability string) integration.Health {
	if capability == integration.CapDeploy {
		attached := h.deployment.AttachedDockerHostsHealth(ctx)
		return integration.Health{OK: attached.OK, Detail: attached.Detail}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	image, err := h.worker.AgentImage(ctx)
	if err != nil {
		return integration.Health{OK: false, Detail: "the worker did not report its agent image: " + strs.Truncate(err.Error(), 120)}
	}
	return integration.Health{OK: true, Detail: "worker · image " + image.Name + " present"}
}

// test is the draft config's check; checked is false when the kind has none.
func (h connectorHealth) test(ctx context.Context, capability, provider string, config map[string]any) (_ integration.Health, checked bool) {
	if !draftTested[capability] {
		return h.check(ctx, capability, provider, nil)
	}
	switch capability {
	case digitalocean.CapCloudAccount:
		if provider == "aws" {
			r := h.providers.CheckAWSAccount(ctx, config)
			return integration.Health{OK: r.OK, Detail: r.Detail}, true
		}
		if provider == "fly" {
			h := h.providers.CheckFlyAccount(ctx, config)
			return integration.Health{OK: h.OK, Detail: h.Detail}, true
		}
		h := h.providers.CheckCloudAccount(ctx, config)
		return integration.Health{OK: h.OK, Detail: h.Detail}, true
	case integration.CapContainerRegistry:
		return h.integrations.TestContainerRegistryBinding(ctx, config), true
	case integration.CapErrors:
		return h.integrations.TestErrorsBinding(ctx, config), true
	case integration.CapLLM:
		return h.integrations.TestLLMBinding(ctx, config), true
	case integration.CapFeedback:
		return integration.TestFeedbackBinding(ctx, config), true
	case integration.CapRegistry:
		format, _ := config["format"].(string)
		url, _ := config["url"].(string)
		return agentenv.ProbeRegistry(format, url), true
	case verification.ScannerCapability:
		if integration.ScannerRunsInAppImage(config) {
			return integration.Health{}, false
		}
		image, _ := config["image"].(string)
		return verification.TestScannerImage(ctx, image, h.docker, h.images), true
	case integration.CapModel:
		credentials := h.integrations.TestModelBinding(ctx, config)
		if !credentials.OK {
			return credentials, true
		}
		model, _ := config["model"].(string)
		name, _, _ := strings.Cut(model, "/")
		if name == "openai" {
			ids, err := h.inference.Discover(ctx, name, config)
			if err != nil {
				return integration.Health{Detail: err.Error()}, true
			}
			return integration.Health{OK: true, Detail: fmt.Sprintf("OpenAI listed %d models", len(ids))}, true
		}
		return credentials, true
	}
	return integration.Health{}, false
}

// draftTested are the kinds whose Test connection asks the service with
// the configuration given; any other kind's test is its live check. A kind
// here uses this same configured check in the background. Draft tests do not
// publish saved-binding readings.
var draftTested = map[string]bool{
	digitalocean.CapCloudAccount: true, integration.CapErrors: true, integration.CapLLM: true,
	integration.CapContainerRegistry: true, integration.CapFeedback: true, integration.CapRegistry: true, verification.ScannerCapability: true, integration.CapModel: true,
}

// Testable says whether Test connection asks a kind's service with its
// configuration.
func (h connectorHealth) Testable(capability string) bool { return draftTested[capability] }

// CheckBinding runs in the integration observation job. Reads use its stored result.
func (h connectorHealth) CheckBinding(ctx context.Context, b integration.Binding) integration.Health {
	if !b.HasAutomaticCheck() {
		return integration.Health{}.ForDisplay()
	}
	return h.checkBinding(ctx, b)
}

func (h connectorHealth) checkBinding(ctx context.Context, b integration.Binding) integration.Health {
	var config map[string]any
	if err := json.Unmarshal([]byte(b.ConfigJSON), &config); err != nil {
		return integration.Health{Detail: "The integration configuration could not be read."}.At(clock.Or(h.now)())
	}
	if b.Capability == integration.CapContainerRegistry {
		return h.integrations.CheckContainerRegistryBinding(ctx, b).At(clock.Or(h.now)())
	}
	if b.Capability == integration.CapModel {
		prior, err := h.integrations.RecordedHealth(ctx, b.Name)
		if err != nil {
			return integration.Health{Detail: "The last model reading could not be read."}.At(clock.Or(h.now)())
		}
		return h.inference.CheckModel(ctx, b, prior)
	}
	if draftTested[b.Capability] {
		return h.Test(ctx, b.Capability, b.Provider, config)
	}
	var se []string
	if raw, ok := config["secretEnv"].([]any); ok {
		for _, v := range raw {
			if name, ok := v.(string); ok {
				se = append(se, name)
			}
		}
	}
	return h.Health(ctx, b.Capability, b.Provider, se)
}
