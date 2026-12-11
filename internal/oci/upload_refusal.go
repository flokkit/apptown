package oci

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// UploadRefused is an answer from the destination to an upload or manifest
// write. Source reads and unanswered transports never acquire this type.
type UploadRefused struct{ Status int }

func (e *UploadRefused) Error() string {
	return fmt.Sprintf("the registry refused the upload (HTTP %d)", e.Status)
}
func writeFailure(destination string, err error) error {
	var answer *transport.Error
	if errors.As(err, &answer) && answer.Request != nil && registryWide(answer.StatusCode) {
		req := answer.Request
		repo, parseErr := repositoryOf(destination)
		if parseErr == nil && req.URL.Host == repo.RegistryStr() && strings.HasPrefix(req.URL.Path, "/v2/"+repo.RepositoryStr()+"/") &&
			(req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch) &&
			(strings.Contains(req.URL.Path, "/blobs/uploads/") || strings.Contains(req.URL.Path, "/manifests/")) {
			return &UploadRefused{Status: answer.StatusCode}
		}
	}
	return err
}

// registryWide answers describe the destination, not this upload. A malformed
// manifest, an unknown blob or an oversized layer (400, 404, 413, ...) would
// fail again on every retry, so it stays an ordinary failure of the step rather
// than marking the registry failed and cycling at each recovery check.
func registryWide(status int) bool {
	return status >= 500 && status <= 599 || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests
}
