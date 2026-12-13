package auth

//go:generate go run ./generate/main.go

import (
	"fmt"
	"maps"
	"slices"

	"github.com/canonical/lxd/shared/entity"
)

// ValidateEntitlement returns an error if the given [Entitlement] cannot be granted against the given [entity.Type].
// Some inherited entitlements can be checkable but cannot be granted directly, see [ValidateEntitlementIsCheckable].
func ValidateEntitlement(entityType entity.Type, entitlement Entitlement) error {
	entitlements := EntitlementsByEntityType(entityType)
	if len(entitlements) == 0 {
		return fmt.Errorf("No entitlements can be granted against entities of type %q", entityType)
	}

	if !slices.Contains(entitlements, entitlement) {
		return fmt.Errorf("Entitlement %q not valid for entity type %q", entitlement, entityType)
	}

	return nil
}

// EntitlementsByEntityType returns a list of available Entitlement for the entity.Type.
func EntitlementsByEntityType(entityType entity.Type) []Entitlement {
	return EntityTypeToEntitlements[entityType]
}

// ValidateEntitlementIsCheckable returns an error if the given [Entitlement] is not defined against the given [entity.Type]
// in the authorization model.
func ValidateEntitlementIsCheckable(entityType entity.Type, entitlement Entitlement) error {
	if !slices.Contains(CheckableEntitlements()[entityType], entitlement) {
		return fmt.Errorf("Entitlement %q not valid for entity type %q", entitlement, entityType)
	}

	return nil
}

// CheckableEntitlements returns a map of all entitlements that can be checked.
// This includes inherited entitlements that cannot be granted directly.
func CheckableEntitlements() map[entity.Type][]Entitlement {
	checkableEntitlements := maps.Clone(EntityTypeToEntitlements)
	for entityType, inheritedEntitlements := range EntityTypeToInheritedEntitlements {
		for _, inheritedEntitlement := range inheritedEntitlements {
			if !slices.Contains(checkableEntitlements[entityType], inheritedEntitlement) {
				checkableEntitlements[entityType] = append(checkableEntitlements[entityType], inheritedEntitlement)
			}
		}
	}

	return checkableEntitlements
}
