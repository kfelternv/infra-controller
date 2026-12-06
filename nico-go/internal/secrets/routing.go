package secrets

import (
	"fmt"
	"sort"
	"strings"
)

// Port of crates/api-core/src/secrets/routing.rs.

// SecretRouting maps secret path prefixes to the KEK that encrypts new
// writes under them, longest prefix winning. Reads never consult it: every
// stored row records the KEK that wrapped it.
type SecretRouting struct {
	// routes are (prefix, kek_id) sorted longest-prefix-first, with the "/"
	// catch-all stored as the empty prefix.
	routes [][2]string
}

const routingCatchAll = "/"

func normalizeRoutingPrefix(prefix string) string {
	if prefix == routingCatchAll {
		return ""
	}
	if strings.HasSuffix(prefix, "/") {
		return prefix
	}
	return prefix + "/"
}

func routingConfigError(format string, args ...any) error {
	return &PgSecretsError{Kind: PgRoutingConfig, Msg: fmt.Sprintf(format, args...)}
}

// SecretRoutingFromConfig builds routing from the `[secrets.routing]` config
// map. It requires a "/" catch-all entry and rejects empty prefixes, empty
// kek_ids, leading-slash prefixes, and prefixes that collide once
// normalized.
func SecretRoutingFromConfig(routing map[string]string) (*SecretRouting, error) {
	if _, ok := routing[routingCatchAll]; !ok {
		return nil, routingConfigError("routing must include a %s catch-all entry; without one, "+
			"writes to unrouted paths have no key and fail at runtime", rustDebugString(routingCatchAll))
	}
	// Sorted so that which entry an error names does not depend on map
	// iteration order.
	prefixes := make([]string, 0, len(routing))
	for prefix := range routing {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	seen := map[string]string{}
	routes := make([][2]string, 0, len(routing))
	for _, prefix := range prefixes {
		kekID := routing[prefix]
		if prefix == "" {
			return nil, routingConfigError("empty routing prefix; use \"/\" for the catch-all")
		}
		if kekID == "" {
			return nil, routingConfigError("empty kek_id for prefix %s", rustDebugString(prefix))
		}
		if prefix != routingCatchAll && strings.HasPrefix(prefix, "/") {
			return nil, routingConfigError("routing prefix %s starts with '/' but credential paths do not; "+
				"use \"/\" only for the catch-all", rustDebugString(prefix))
		}
		normalized := normalizeRoutingPrefix(prefix)
		if other, ok := seen[normalized]; ok {
			return nil, routingConfigError("routing prefixes %s and %s are the same route",
				rustDebugString(other), rustDebugString(prefix))
		}
		seen[normalized] = prefix
		routes = append(routes, [2]string{prefix, kekID})
	}
	return NewSecretRouting(routes), nil
}

// NewSecretRouting builds routing from (prefix, kek_id) entries without
// requiring a catch-all or rejecting collisions (Rust: SecretRouting::new).
func NewSecretRouting(routes [][2]string) *SecretRouting {
	normalized := make([][2]string, len(routes))
	for i, r := range routes {
		normalized[i] = [2]string{normalizeRoutingPrefix(r[0]), r[1]}
	}
	// Longest prefix first; the prefix itself breaks length ties.
	sort.SliceStable(normalized, func(i, j int) bool {
		a, b := normalized[i][0], normalized[j][0]
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
	return &SecretRouting{routes: normalized}
}

// ActiveKekForPath returns the kek_id that encrypts a new write at path,
// using the longest matching prefix.
func (r *SecretRouting) ActiveKekForPath(path string) (string, error) {
	for _, route := range r.routes {
		if strings.HasPrefix(path, route[0]) {
			return route[1], nil
		}
	}
	return "", routingConfigError("no routing prefix matches path %s", rustDebugString(path))
}

// Routes returns the configured (prefix, kek_id) routes, normalized and in
// matching order.
func (r *SecretRouting) Routes() [][2]string {
	out := make([][2]string, len(r.routes))
	copy(out, r.routes)
	return out
}
