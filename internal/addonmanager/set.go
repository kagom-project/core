package addonmanager

import (
	"context"
	"fmt"
	"sort"

	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/core/internal/execution"
)

func validateDependencies(m Manifest) error {
	if len(m.Requires) > 64 {
		return fmt.Errorf("too many addon dependencies")
	}
	seen := map[string]bool{}
	for _, d := range m.Requires {
		if !addonIDPattern.MatchString(d.AddonID) || d.AddonID == m.AddonID || d.Version == "" || len(d.Version) > 128 || seen[d.AddonID] {
			return fmt.Errorf("invalid addon dependency")
		}
		seen[d.AddonID] = true
	}
	return nil
}

// orderManifests resolves an explicitly selected, exact-version set. It never
// installs a dependency, grants permissions or performs a network lookup.
func orderManifests(manifests []Manifest) ([]string, error) {
	if len(manifests) == 0 || len(manifests) > 64 {
		return nil, fmt.Errorf("invalid addon set size")
	}
	byID := map[string]Manifest{}
	for _, m := range manifests {
		if !addonIDPattern.MatchString(m.AddonID) || m.Version == "" || m.ProtocolVersion != registration.RuntimeVersion || byID[m.AddonID].AddonID != "" {
			return nil, fmt.Errorf("invalid or duplicate typed addon")
		}
		if err := validateDependencies(m); err != nil {
			return nil, err
		}
		byID[m.AddonID] = m
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	visiting, done := map[string]bool{}, map[string]bool{}
	var order []string
	var visit func(string) error
	visit = func(id string) error {
		if visiting[id] {
			return fmt.Errorf("addon dependency cycle")
		}
		if done[id] {
			return nil
		}
		visiting[id] = true
		for _, d := range byID[id].Requires {
			provider, ok := byID[d.AddonID]
			if !ok || provider.Version != d.Version {
				return fmt.Errorf("missing exact addon dependency %s@%s", d.AddonID, d.Version)
			}
			if err := visit(d.AddonID); err != nil {
				return err
			}
		}
		visiting[id] = false
		done[id] = true
		order = append(order, id)
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

type SetEntry struct {
	ManifestPath string
	Policy       execution.Policy
}

// StartSet admits all selected typed packages, resolves their dependencies
// before launching any process and tears down a partially started set.
func StartSet(ctx context.Context, entries []SetEntry) (managers []*Manager, err error) {
	if len(entries) == 0 || len(entries) > 64 {
		return nil, fmt.Errorf("invalid addon set size")
	}
	type candidate struct {
		manifest Manifest
		path     string
		policy   execution.Policy
	}
	candidates := map[string]candidate{}
	manifests := make([]Manifest, 0, len(entries))
	for _, e := range entries {
		m, bin, err := validateManifest(e.ManifestPath)
		if err != nil {
			return nil, err
		}
		// A prerequisite cannot be satisfied by an implicitly disabled or
		// under-granted package; each host grant is explicit and independent.
		granted := map[string]bool{}
		for _, cap := range e.Policy.Granted {
			granted[cap] = true
		}
		for _, cap := range m.Capabilities {
			if !e.Policy.Enabled || !granted[cap] {
				return nil, fmt.Errorf("addon %s missing explicit grant", m.AddonID)
			}
		}
		manifests = append(manifests, m)
		candidates[m.AddonID] = candidate{m, bin, execution.Policy{Enabled: true, Granted: append([]string(nil), e.Policy.Granted...)}}
	}
	order, err := orderManifests(manifests)
	if err != nil {
		return nil, err
	}
	// A separate slice survives named-return cleanup on error.
	var started []*Manager
	defer func() {
		if err != nil {
			for i := len(started) - 1; i >= 0; i-- {
				started[i].Close()
			}
		}
	}()
	for _, id := range order {
		c := candidates[id]
		m, err := startValidated(ctx, c.manifest, c.path, c.policy)
		if err != nil {
			return nil, err
		}
		started = append(started, m)
	}
	return started, nil
}
