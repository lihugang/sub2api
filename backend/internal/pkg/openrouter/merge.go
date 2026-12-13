package openrouter

import (
	"errors"
	"fmt"
	"strings"
)

var (
	ErrPatchNotObject  = errors.New("merge patch must be a JSON object")
	ErrBaseNotObject   = errors.New("merge base must be a JSON object")
	ErrPatchOutOfScope = errors.New("merge patch attempted to modify a path outside allowedPatchPaths")
)

// ApplyScopedMergePatch applies an RFC 7396 merge patch to a deep clone of base
// while enforcing that every modified path falls strictly within allowedPatchPaths.
//
// Invariants:
//   - Strict RFC 7396 null semantics: setting a key to null deletes it.
//   - Untouched sibling keys preserve their exact order and original numeric lexemes.
//   - Arrays at an allowed target path are replaced wholesale.
//   - Any attempt to modify a path outside allowedPatchPaths is rejected immediately
//     with ErrPatchOutOfScope (there is NO whole-object validation shortcut).
func ApplyScopedMergePatch(base, patch *JSONValue, allowedPatchPaths []string) (*JSONValue, error) {
	if base == nil || base.Kind != JSONObject {
		return nil, ErrBaseNotObject
	}
	if patch == nil || patch.Kind != JSONObject {
		return nil, ErrPatchNotObject
	}
	if len(allowedPatchPaths) == 0 {
		return nil, fmt.Errorf("%w: no allowed patch paths", ErrPatchOutOfScope)
	}

	allowedSet := make(map[string]struct{}, len(allowedPatchPaths))
	for _, p := range allowedPatchPaths {
		if p != "" && strings.HasPrefix(p, "/") {
			allowedSet[p] = struct{}{}
		}
	}
	if len(allowedSet) == 0 {
		return nil, fmt.Errorf("%w: empty allowed patch paths", ErrPatchOutOfScope)
	}

	if err := validatePatchScope(patch, "", allowedSet); err != nil {
		return nil, err
	}

	merged := rfc7396Merge(base.Clone(), patch)
	return merged, nil
}

func validatePatchScope(patch *JSONValue, currentPath string, allowedSet map[string]struct{}) error {
	if patch == nil || patch.Kind != JSONObject {
		if _, ok := allowedSet[currentPath]; ok {
			return nil
		}
		return fmt.Errorf("%w: %q", ErrPatchOutOfScope, currentPath)
	}
	if len(patch.Object) == 0 {
		if _, ok := allowedSet[currentPath]; ok {
			return nil
		}
		return fmt.Errorf("%w: empty object at %q", ErrPatchOutOfScope, displayPath(currentPath))
	}

	for _, m := range patch.Object {
		childPath := JoinJSONPointer(currentPath, m.Key)
		if _, exact := allowedSet[childPath]; exact {
			// Exact allowed target path: replacing this scalar, array, or object subtree is permitted.
			continue
		}
		if m.Value != nil && m.Value.Kind == JSONObject && hasAllowedDescendant(childPath, allowedSet) {
			if err := validatePatchScope(m.Value, childPath, allowedSet); err != nil {
				return err
			}
			continue
		}
		return fmt.Errorf("%w: %q", ErrPatchOutOfScope, childPath)
	}
	return nil
}

func hasAllowedDescendant(prefix string, allowedSet map[string]struct{}) bool {
	needle := prefix + "/"
	for allowed := range allowedSet {
		if strings.HasPrefix(allowed, needle) {
			return true
		}
	}
	return false
}

// rfc7396Merge performs a pure RFC 7396 JSON Merge Patch on a mutable target clone.
func rfc7396Merge(target, patch *JSONValue) *JSONValue {
	if patch == nil || patch.Kind != JSONObject {
		return patch.Clone()
	}
	if target == nil || target.Kind != JSONObject {
		target = &JSONValue{Kind: JSONObject}
	}
	for _, m := range patch.Object {
		if m.Value == nil || m.Value.Kind == JSONNull {
			target.Delete(m.Key)
			continue
		}
		if m.Value.Kind == JSONObject {
			existing, ok := target.Get(m.Key)
			if ok && existing != nil && existing.Kind == JSONObject {
				target.Set(m.Key, rfc7396Merge(existing, m.Value))
			} else {
				// Strip nulls inside a freshly inserted object per RFC 7396.
				target.Set(m.Key, rfc7396Merge(&JSONValue{Kind: JSONObject}, m.Value))
			}
			continue
		}
		target.Set(m.Key, m.Value.Clone())
	}
	return target
}
