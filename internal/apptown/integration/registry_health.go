package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// TestContainerRegistryBinding asks the registry's API with this connector's
// stored credential. It never retries anonymously or follows redirects.
func (s *Service) TestContainerRegistryBinding(ctx context.Context, config map[string]any) Health {
	return s.checkContainerRegistry(ctx, config, "")
}

// CheckContainerRegistryBinding tests uploads only in a repository this binding serves.
func (s *Service) CheckContainerRegistryBinding(ctx context.Context, b Binding) Health {
	var config map[string]any
	if err := json.Unmarshal([]byte(b.ConfigJSON), &config); err != nil {
		return Health{Detail: "The registry settings could not be read."}
	}
	repository := ""
	if s.projects != nil {
		projects, err := s.projects.All(ctx)
		if err != nil {
			return Health{Detail: "The registry repositories could not be read."}
		}
		for _, p := range projects {
			// The instance registry serves each ordinary project under its group.
			if !p.Purpose.Integrations() {
				continue
			}
			group, _ := config["group"].(string)
			repository = strings.Trim(strings.Trim(group, "/")+"/"+p.Slug, "/")
			break
		}
	}
	return s.checkContainerRegistry(ctx, config, repository)
}

func (s *Service) checkContainerRegistry(ctx context.Context, config map[string]any, repository string) Health {
	host, _ := config["url"].(string)
	username, _ := config["username"].(string)
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return Health{Detail: "Give the registry host without a scheme or path."}
	}
	// Docker's tools read docker.io as Docker Hub's API host; docker.io
	// itself only redirects to the website.
	if u.Host == "docker.io" {
		u.Host = "registry-1.docker.io"
	}
	token, err := s.registryToken(ctx, ConfigStrings(config["tokenFrom"]))
	if err != nil {
		return Health{Detail: "Registry credentials could not be read."}
	}
	if username == "" || token == "" {
		return Health{Detail: "Set the registry username and token secret before checking it."}
	}
	u.Path = "/v2/"
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Health{Detail: "The registry address could not be read."}
	}
	req.SetBasicAuth(username, token)
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return Health{Detail: "The registry could not be reached."}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return registryUploadCheck(ctx, client, u, username, token, repository)
	case http.StatusUnauthorized:
		if params := RegistryBearerChallenge(resp.Header.Values("WWW-Authenticate")); params != nil && params["realm"] != "" {
			h := checkRegistryTokenService(ctx, client, u, params, username, token)
			if !h.OK {
				return h
			}
			return registryUploadCheck(ctx, client, u, username, token, repository)
		}
		return Health{Detail: "Registry credentials were refused. Check the username and token secret."}
	default:
		return Health{Detail: fmt.Sprintf("Registry GET /v2/ returned %d.", resp.StatusCode)}
	}
}

// RegistryBearerChallenge is the parameters (realm, service, scope) of the
// first Bearer challenge among a registry's WWW-Authenticate headers, or nil.
// Auth parameters are parsed with the MIME quoted-string parser.
// Authentication uses commas between parameters where MIME uses semicolons;
// quoted commas stay intact.
func RegistryBearerChallenge(headers []string) map[string]string {
	for _, header := range headers {
		scheme, parameters, found := strings.Cut(strings.TrimSpace(header), " ")
		if !found || !strings.EqualFold(scheme, "Bearer") {
			continue
		}
		var normalized strings.Builder
		quoted, escaped := false, false
		for _, c := range parameters {
			if c == ',' && !quoted {
				c = ';'
			}
			normalized.WriteRune(c)
			if escaped {
				escaped = false
			} else if c == '\\' && quoted {
				escaped = true
			} else if c == '"' {
				quoted = !quoted
			}
		}
		_, params, err := mime.ParseMediaType("Bearer;" + normalized.String())
		if err == nil {
			return params
		}
	}
	return nil
}

func checkRegistryTokenService(ctx context.Context, client *http.Client, registry *url.URL, params map[string]string, username, token string) Health {
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != "https" || realm.Hostname() == "" || realm.User != nil || realm.Fragment != "" {
		return Health{StateLabel: HealthUnknown, Detail: "Token service requires a valid HTTPS address; not checked."}
	}
	registryDomain, registryErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(registry.Hostname()))
	realmDomain, realmErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(realm.Hostname()))
	if registryErr != nil || realmErr != nil || registryDomain != realmDomain {
		return Health{StateLabel: HealthUnknown, Detail: "Token service on another domain; not checked."}
	}
	query := realm.Query()
	query.Set("service", params["service"])
	query.Set("account", username)
	realm.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return Health{Detail: "The token service address could not be read."}
	}
	req.SetBasicAuth(username, token)
	resp, err := client.Do(req)
	if err != nil {
		return Health{Detail: "The registry token service could not be reached."}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return Health{OK: true, Detail: "Registry token service reachable; credentials accepted."}
	case http.StatusUnauthorized, http.StatusForbidden:
		return Health{Detail: "Registry credentials were refused by the token service. Check the username and token secret."}
	default:
		return Health{Detail: fmt.Sprintf("Registry token service returned %d.", resp.StatusCode)}
	}
}

// registryUploadCheck starts and cancels an upload. A successful API ping alone
// cannot prove the operation builds need. Redirects never receive credentials.
func registryUploadCheck(ctx context.Context, client *http.Client, registry *url.URL, username, token, repository string) Health {
	if repository == "" {
		return Health{StateLabel: HealthUnknown, Detail: "Create a project so AppTown can test registry uploads"}
	}
	if _, err := registryDestination(registry.Host+"/"+repository, registry.Host); err != nil {
		return Health{Detail: "The registry repository is not valid."}
	}
	upload := *registry
	upload.Path = "/v2/" + repository + "/blobs/uploads/"
	request := func(method string, u *url.URL, bearer string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
		if err != nil {
			return nil, err
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		} else {
			req.SetBasicAuth(username, token)
		}
		return client.Do(req)
	}
	bearer := ""
	resp, err := request(http.MethodPost, &upload, bearer)
	if err != nil {
		return Health{Detail: "The registry upload check could not reach the registry."}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		params := RegistryBearerChallenge(resp.Header.Values("WWW-Authenticate"))
		resp.Body.Close()
		if params == nil {
			return Health{Detail: "The registry refused the upload (HTTP 401)."}
		}
		realm, err := url.Parse(params["realm"])
		if err != nil || !safeRegistryRealm(registry, realm) {
			return Health{StateLabel: HealthUnknown, Detail: "Token service on an unsafe address; uploads not checked."}
		}
		query := realm.Query()
		query.Set("service", params["service"])
		query.Set("account", username)
		query.Set("scope", "repository:"+repository+":pull,push")
		realm.RawQuery = query.Encode()
		auth, err := request(http.MethodGet, realm, "")
		if err != nil {
			return Health{Detail: "The registry token service could not be reached."}
		}
		var result struct {
			Token       string `json:"token"`
			AccessToken string `json:"access_token"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(auth.Body, 1<<20)).Decode(&result)
		auth.Body.Close()
		if auth.StatusCode != http.StatusOK || decodeErr != nil {
			return Health{Detail: fmt.Sprintf("Registry token service returned %d.", auth.StatusCode)}
		}
		bearer = result.Token
		if bearer == "" {
			bearer = result.AccessToken
		}
		if bearer == "" {
			return Health{Detail: "The registry token service returned no token."}
		}
		resp, err = request(http.MethodPost, &upload, bearer)
		if err != nil {
			return Health{Detail: "The registry upload check could not reach the registry."}
		}
	}
	location := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return Health{Detail: fmt.Sprintf("the registry refused the upload (HTTP %d)", resp.StatusCode)}
	}
	cancelURL, err := upload.Parse(location)
	if err != nil || location == "" || cancelURL.Scheme != registry.Scheme || cancelURL.Host != registry.Host || cancelURL.User != nil || cancelURL.Fragment != "" || !strings.HasPrefix(cancelURL.Path, upload.Path) {
		return Health{Detail: "The registry returned an unsafe upload location; cancellation could not be checked."}
	}
	resp, err = request(http.MethodDelete, cancelURL, bearer)
	if err != nil {
		return Health{Detail: "The test upload could not be cancelled."}
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return Health{Detail: fmt.Sprintf("Cancelling the test upload returned HTTP %d.", resp.StatusCode)}
	}
	return Health{OK: true, Detail: "Registry accepted and cancelled a test upload."}
}

func safeRegistryRealm(registry, realm *url.URL) bool {
	if realm.Scheme != "https" || realm.Hostname() == "" || realm.User != nil || realm.Fragment != "" {
		return false
	}
	registryDomain, registryErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(registry.Hostname()))
	realmDomain, realmErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(realm.Hostname()))
	return registryErr == nil && realmErr == nil && registryDomain == realmDomain
}
