package inference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/usage"
	"github.com/flokkit/apptown/internal/clock"
	"github.com/flokkit/apptown/internal/trust"
)

// CheckModel checks a captured binding directly. Recovery must bypass Ask's
// refusal of failed bindings, and must test the model whose call failed.
func (catalog *Catalog) CheckModel(ctx context.Context, b integration.Binding, prior integration.Health) integration.Health {
	h := integration.Health{OK: true, Detail: "credentials resolved"}
	cfg, err := b.ModelConfig()
	if err != nil {
		return integration.Health{Detail: "The model settings could not be read."}.At(clock.Or(catalog.Now)())
	}
	secrets, err := catalog.secrets.WithContext(ctx)
	if err != nil {
		return integration.Health{Detail: "The model credentials could not be read."}.At(clock.Or(catalog.Now)())
	}
	p, err := resolveInferenceProvider(b.Name, cfg, secrets)
	if err != nil || p == nil {
		return integration.Health{Detail: "The model credentials could not be resolved."}.At(clock.Or(catalog.Now)())
	}
	client := &http.Client{Transport: trust.Transport(trust.Inference), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if b.Name == "openrouter" {
		var key struct {
			Data struct {
				Limit     *float64 `json:"limit"`
				Remaining *float64 `json:"limit_remaining"`
				Usage     *float64 `json:"usage"`
			} `json:"data"`
		}
		status, err := healthGET(ctx, client, p.baseURL+"/key", p.key, &key)
		at := clock.Or(catalog.Now)()
		switch {
		case status == 401:
			return integration.Health{Detail: "the key was refused", FailedModel: prior.FailedModel}.At(clock.Or(catalog.Now)())
		case err != nil || status != 200:
			// No usable answer says nothing about the key or credit. Unknown never
			// blocks work; a call that is refused marks the binding failed.
			detail := fmt.Sprintf("OpenRouter key check returned HTTP %d", status)
			if status == 0 {
				detail = "the OpenRouter key check got no answer"
			}
			return integration.Health{StateLabel: integration.HealthUnknown, Detail: detail}.At(clock.Or(catalog.Now)())
		case key.Data.Limit != nil && key.Data.Remaining != nil && *key.Data.Remaining <= 0:
			h.OK, h.Detail = false, "the key's spending limit is used up"
		}
		if key.Data.Usage != nil {
			digest := sha256.Sum256([]byte(p.key))
			h.ProviderUsage = &integration.ProviderUsage{Usage: *key.Data.Usage, At: at, Key: hex.EncodeToString(digest[:])}
			if old := prior.ProviderUsage; old != nil && old.Key == h.ProviderUsage.Key && *key.Data.Usage >= old.Usage {
				cost, known, err := usage.NewRequests(catalog.db).BindingSpend(ctx, b.Name, old.At, at)
				if err != nil || !known {
					h.Detail += " · unrecorded spend: not known"
				} else {
					delta := *key.Data.Usage - old.Usage
					if difference := delta - cost; difference > max(0.50, delta*0.10) {
						h.Warning = fmt.Sprintf("unrecorded spend: $%.2f since %s", difference, old.At.UTC().Format(time.RFC3339))
						h.Detail += " · " + h.Warning
					}
				}
			}
		}
		credit := "credit not known"
		balanceKey := ""
		for _, ref := range cfg.BalanceKeyFrom {
			if secrets[ref] != "" {
				balanceKey = secrets[ref]
				break
			}
		}
		if balanceKey != "" {
			var balance struct {
				Data struct {
					Credits *float64 `json:"total_credits"`
					Usage   *float64 `json:"total_usage"`
				} `json:"data"`
			}
			status, err := healthGET(ctx, client, p.baseURL+"/credits", balanceKey, &balance)
			if err == nil && status == 200 && balance.Data.Credits != nil && balance.Data.Usage != nil {
				remaining := *balance.Data.Credits - *balance.Data.Usage
				credit = fmt.Sprintf("credit remaining: $%.2f", remaining)
				if remaining < 5 {
					h.LowCredit = true
					h.Warning = strings.TrimSpace(h.Warning + " " + credit)
				}
			}
		}
		h.Detail += " · " + credit
	}
	if !h.OK {
		h.FailedModel = prior.FailedModel
		return h.At(clock.Or(catalog.Now)())
	}
	if prior.LastResult == integration.HealthFailed || prior.StateLabel == integration.HealthFailed {
		model := prior.FailedModel
		if model == "" {
			model = strings.TrimPrefix(cfg.Model, b.Name+"/")
		}
		if model == "" {
			h.OK = false
			h.Detail = "set a default model so AppTown can test this connection"
			return h.At(clock.Or(catalog.Now)())
		}
		route, body := completionRequest(p.api, model, "", "Hi")
		switch p.api {
		case "anthropic-messages", "openai-completions":
			body["max_tokens"] = 1
		case "openai-responses":
			body["max_output_tokens"] = 1
		case "google-generative-ai":
			body["generationConfig"] = map[string]any{"maxOutputTokens": 1}
		}
		path, _, _, err := p.inferencePath(route, nil, model)
		if err != nil {
			h.OK = false
			h.Detail = "the recovery request could not be prepared"
			h.FailedModel = model
			return h.At(clock.Or(catalog.Now)())
		}
		raw, _ := json.Marshal(body)
		g := Gateway{client: client}
		headers := http.Header{}
		if p.api == "anthropic-messages" {
			headers.Set("Anthropic-Version", "2023-06-01")
		}
		resp, err := g.dispatch(ctx, p, p.api, path, raw, "application/json", headers)
		if err != nil {
			h.OK = false
			h.FailedModel = model
			if refused, ok := err.(upstreamRejected); ok {
				switch refused.status {
				case 401:
					h.Detail = "the key was refused"
				case 402:
					h.Detail = "out of credit"
				default:
					h.Detail = fmt.Sprintf("the recovery call returned HTTP %d", refused.status)
				}
			} else {
				h.Detail = "the recovery call could not reach the provider"
			}
			return h.At(clock.Or(catalog.Now)())
		}
		_, readErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			h.OK = false
			h.Detail = "the recovery call's answer could not be read"
			h.FailedModel = model
			return h.At(clock.Or(catalog.Now)())
		}
		h.Detail = "model connection passed · " + h.Detail
	}
	return h.At(clock.Or(catalog.Now)())
}
func healthGET(ctx context.Context, client *http.Client, address, key string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
