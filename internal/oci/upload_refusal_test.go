package oci

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

func TestOnlyDestinationUploadAnswersAreResourceFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, host, path string
		status                   int
		blocked                  bool
	}{
		{"upload", "POST", "registry.example.com", "/v2/team/project/blobs/uploads/", 500, true},
		{"manifest", "PUT", "registry.example.com", "/v2/team/project/manifests/tag", 403, true},
		{"invalid manifest", "PUT", "registry.example.com", "/v2/team/project/manifests/tag", 400, false},
		{"layer too large", "PATCH", "registry.example.com", "/v2/team/project/blobs/uploads/abc", 413, false},
		{"source", "GET", "source.example.com", "/v2/team/project/blobs/sha256:abc", 500, false},
		{"same-host read", "GET", "registry.example.com", "/v2/team/project/blobs/sha256:abc", 500, false},
		{"other repository", "PUT", "registry.example.com", "/v2/other/manifests/tag", 500, false},
		{"auth", "GET", "registry.example.com", "/token", 401, false},
		{"transport", "POST", "registry.example.com", "/v2/team/project/blobs/uploads/", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := &transport.Error{StatusCode: tc.status, Request: &http.Request{Method: tc.method, URL: &url.URL{Scheme: "https", Host: tc.host, Path: tc.path}}}
			err := classify("publish", writeFailure("registry.example.com/team/project", upstream), nil)
			var refusal *UploadRefused
			if errors.As(err, &refusal) != tc.blocked {
				t.Fatalf("classification: %v", err)
			}
		})
	}
}
