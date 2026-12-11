package integration

import (
	"context"
	"fmt"
)

// RegistryCleanupFailure records a refused cleanup for the exact settings
// used. Connection probes cannot erase it. Editing the connector permits a
// new cleanup attempt after an administrator fixes deletion at the registry.
func (s *Service) RegistryCleanupFailure(ctx context.Context, b Binding, why error) error {
	if b.Capability != CapContainerRegistry {
		return fmt.Errorf("cleanup requires the hub registry")
	}
	return s.saveHealth(ctx, b, Health{RegistryCleanupFailure: "Registry image cleanup failed. Check that image deletion is enabled and allowed, then update the registry settings to try again. " + why.Error()}.At(s.now()))
}
