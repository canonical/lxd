package util

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// ChangedConfigKeys returns the keys whose value differs between oldConfig and newConfig.
// A key missing from a config counts as set to an empty value.
func ChangedConfigKeys(oldConfig map[string]string, newConfig map[string]string) []string {
	changed := []string{}
	for key, value := range oldConfig {
		if newConfig[key] != value {
			changed = append(changed, key)
		}
	}

	for key, value := range newConfig {
		_, found := oldConfig[key]
		if !found && value != "" {
			changed = append(changed, key)
		}
	}

	return changed
}

// CompareConfigs compares two config maps and returns an error if they differ.
func CompareConfigs(config1, config2 map[string]string, exclude []string) error {
	delta := slices.DeleteFunc(ChangedConfigKeys(config1, config2), func(key string) bool {
		return slices.Contains(exclude, key)
	})

	sort.Strings(delta)
	if len(delta) > 0 {
		return fmt.Errorf("different values for keys: %s", strings.Join(delta, ", "))
	}

	return nil
}

// CopyConfig creates a new map with a copy of the given config.
func CopyConfig(config map[string]string) map[string]string {
	copy := make(map[string]string, len(config))
	for key, value := range config {
		copy[key] = value
	}

	return copy
}
