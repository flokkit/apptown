// Package resources reads shared resource health and identifies work waiting on it.
// It owns no health records: integrations and the disk observer own those facts.
package resources

import (
	"context"
	"errors"
	"time"

	"github.com/flokkit/apptown/internal/diskspace"
)

type Resource struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

func Binding(name string) Resource        { return Resource{Kind: "binding", Name: name} }
func workerDisk(identity string) Resource { return Resource{Kind: "worker disk", Name: identity} }

// Blocked identifies a settled attempt waiting for a later successful reading.
type Blocked struct {
	Title    string   `json:"title,omitempty"`
	Resource Resource `json:"resource"`
	Cause    string   `json:"cause"`
}

func (b *Blocked) Error() string { return b.Cause }

// Reading is an owner's current fact. SuccessfulAt is zero for unknown or failed health.
type Reading struct {
	Title        string
	Failed       bool
	Cause        string
	SuccessfulAt time.Time
}
type reader interface {
	ResourceReading(context.Context, string) (Reading, error)
}
type Service struct {
	WorkerIdentity string
	Bindings       reader
	Disks          reader
}

func (s *Service) read(ctx context.Context, r Resource) (Reading, error) {
	if s == nil {
		return Reading{}, nil
	}
	switch r.Kind {
	case "binding":
		if s.Bindings != nil {
			return s.Bindings.ResourceReading(ctx, r.Name)
		}
	case "worker disk":
		if s.Disks != nil {
			return s.Disks.ResourceReading(ctx, r.Name)
		}
	}
	return Reading{}, nil
}

// Usable refuses only a current failed reading. Unknown, stale and expired health admit work.
func (s *Service) Usable(ctx context.Context, r Resource) (string, bool, error) {
	h, err := s.read(ctx, r)
	return h.Cause, !h.Failed, err
}
func (s *Service) Require(ctx context.Context, r Resource) error {
	h, err := s.read(ctx, r)
	if err != nil {
		return err
	}
	if h.Failed {
		return &Blocked{Resource: r, Cause: h.Cause, Title: h.Title}
	}
	return nil
}
func (s *Service) Recovered(ctx context.Context, r Resource, after time.Time) (bool, error) {
	h, err := s.read(ctx, r)
	return h.SuccessfulAt.After(after), err
}

// WorkerFailure preserves a worker's disk refusal, including an unreadable disk.
func (s *Service) WorkerFailure(err error) error {
	if s == nil || s.WorkerIdentity == "" || !errors.Is(err, diskspace.ErrRefused) {
		return err
	}
	return &Blocked{Resource: workerDisk(s.WorkerIdentity), Cause: err.Error()}
}
