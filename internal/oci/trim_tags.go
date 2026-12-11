package oci

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// ErrDeleteRefused means the registry refused a manifest deletion.
var ErrDeleteRefused = errors.New("registry refused image deletion")

// TrimTags deletes a manifest only when every tag naming it is eligible and
// no recorded digest protects it. Distribution deletes by digest, including
// all of its tags. Every tag is resolved before any deletion; failed reads
// authorize no deletion. The caller decides eligibility from domain records.
// keep is read after every tag's eligibility, so a digest recorded before its
// tag became eligible (a release bundle committed before its change ships) is
// always in it.
func TrimTags(ctx context.Context, repository Repository, eligible func(string) (bool, error), keep func() ([]string, error)) ([]string, error) {
	repo, err := name.NewRepository(repository.Name, name.StrictValidation)
	if err != nil {
		return nil, err
	}
	opts := options(ctx, repository.Credential)
	tags, err := remote.List(repo, opts...)
	if err != nil {
		var response *transport.Error
		if errors.As(err, &response) {
			for _, detail := range response.Errors {
				if string(detail.Code) == "NAME_UNKNOWN" {
					return nil, nil
				}
			}
		}
		return nil, err
	}
	protected := map[string]bool{}
	candidates := map[string]bool{}
	for _, tag := range tags {
		ref := repo.Tag(tag)
		manifest, err := remote.Head(ref, opts...)
		if err != nil {
			return nil, fmt.Errorf("reading registry tag %s: %w", tag, err)
		}
		digest := manifest.Digest.String()
		ok, err := eligible(tag)
		if err != nil {
			return nil, err
		}
		if !ok {
			protected[digest] = true
		}
		candidates[digest] = true
	}
	kept, err := keep()
	if err != nil {
		return nil, err
	}
	for _, ref := range kept {
		protected[imageDigest(ref)] = true
	}
	var deleted []string
	for _, digest := range slices.Sorted(maps.Keys(candidates)) {
		if protected[digest] {
			continue
		}
		if err := Delete(ctx, repository, digest); err != nil {
			var response *transport.Error
			if deleteUnsupported(err) || (errors.As(err, &response) && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden)) {
				return deleted, fmt.Errorf("%w: %w", ErrDeleteRefused, err)
			}
			return deleted, err
		}
		deleted = append(deleted, repository.Name+"@"+digest)
	}
	return deleted, nil
}
