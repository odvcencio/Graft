package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/odvcencio/graft/pkg/repo"
)

// mcpSliceToolDefs returns Layer 1 MCP tools for virtual chunk slices and
// pure object-store chunk patchsets.
func mcpSliceToolDefs() []mcpTool {
	return []mcpTool{
		{
			Name:        "graft_slice_checkout",
			Description: "Assemble a token-budgeted virtual chunk slice directly from a commit ref or tree object hash without modifying the working tree. Returns target chunk bodies/hashes, 1-hop read-only contract signatures, and optional semantic exemplars.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"base_ref": map[string]any{
						"type":        "string",
						"description": "ref, commit hash, or tree hash to read from (default: HEAD)",
					},
					"base_tree": map[string]any{
						"type":        "string",
						"description": "explicit tree object hash to read from (overrides base_ref if set)",
					},
					"selectors": map[string]any{
						"type":        "array",
						"description": "list of selectors: <path::entityName>, <path::identityKey>, or <path> (required)",
						"items": map[string]any{
							"type": "string",
						},
					},
					"budget_tokens": map[string]any{
						"type":        "integer",
						"description": "approximate token budget for assembled contracts and exemplars (default: 4000)",
					},
					"include_exemplars": map[string]any{
						"type":        "boolean",
						"description": "include semantically related exemplar chunks from the GTQV vector index when available (default: false)",
					},
				},
				"required": []string{"selectors"},
			},
		},
		{
			Name:        "graft_slice_patch",
			Description: "Apply chunk-level patches (replace, delete, insert) purely in the repository object store against a base tree or ref. Enforces optional CAS body/signature hash checks and a post-patch tree-sitter syntax gate, returning a brand-new immutable TreeObj hash without touching disk or .graft/index.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"base_tree": map[string]any{
						"type":        "string",
						"description": "base tree object hash to patch against (overrides base_ref if set)",
					},
					"base_ref": map[string]any{
						"type":        "string",
						"description": "base ref or commit hash to patch against when base_tree is omitted (default: HEAD)",
					},
					"patches": map[string]any{
						"type":        "array",
						"description": "ordered list of chunk patches to apply atomically (required)",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"properties": map[string]any{
								"path": map[string]any{
									"type":        "string",
									"description": "repo-relative file path (required)",
								},
								"identity_key": map[string]any{
									"type":        "string",
									"description": "target entity identity key (or unique declaration name)",
								},
								"expected_body_hash": map[string]any{
									"type":        "string",
									"description": "optional optimistic CAS check against target body SHA-256",
								},
								"expected_signature_hash": map[string]any{
									"type":        "string",
									"description": "optional optimistic CAS check against target signature SHA-256",
								},
								"action": map[string]any{
									"type":        "string",
									"description": "patch action: replace, delete, or insert (required)",
								},
								"new_body": map[string]any{
									"type":        "string",
									"description": "new chunk source text for replace or insert",
								},
								"allow_syntax_errors": map[string]any{
									"type":        "boolean",
									"description": "allow post-patch tree-sitter syntax errors (default: false)",
								},
							},
							"required": []string{"path", "action"},
						},
					},
				},
				"required": []string{"patches"},
			},
		},
	}
}

func mcpDispatchSliceTool(name string, args map[string]any) (any, error) {
	switch name {
	case "graft_slice_checkout":
		return mcpToolSliceCheckout(args)
	case "graft_slice_patch":
		return mcpToolSlicePatch(args)
	default:
		return nil, fmt.Errorf("unknown slice tool %q", name)
	}
}

func mcpToolSliceCheckout(args map[string]any) (any, error) {
	selectors, err := mcpSliceArgStrings(args, "selectors")
	if err != nil {
		return nil, err
	}
	if len(selectors) == 0 {
		return nil, fmt.Errorf("selectors is required")
	}

	budgetTokens := 0
	if n, ok, err := mcpArgOptionalInt(args, "budget_tokens"); err != nil {
		return nil, err
	} else if ok {
		if n < 0 {
			return nil, fmt.Errorf("budget_tokens must be non-negative")
		}
		budgetTokens = n
	}

	includeExemplars := mcpArgBool(args, "include_exemplars")

	baseSpec := strings.TrimSpace(mcpArgString(args, "base_tree"))
	if baseSpec == "" {
		baseSpec = strings.TrimSpace(mcpArgString(args, "base_ref"))
	}
	if baseSpec == "" {
		baseSpec = "HEAD"
	}

	r, err := openRepo(".")
	if err != nil {
		return nil, fmt.Errorf("open repo: %w", err)
	}

	baseTree, err := r.ResolveTreeHash(baseSpec)
	if err != nil {
		return nil, err
	}

	slice, err := r.ReadSlice(context.Background(), baseTree, selectors, repo.SliceOptions{
		BudgetTokens:     budgetTokens,
		IncludeExemplars: includeExemplars,
	})
	if err != nil {
		return nil, err
	}

	return mcpVersionedMap(map[string]any{
		"base_tree":     slice.BaseTree,
		"selectors":     slice.Selectors,
		"targets":       slice.Targets,
		"contracts":     slice.Contracts,
		"exemplars":     slice.Exemplars,
		"budget_tokens": slice.BudgetTokens,
		"used_tokens":   slice.UsedTokens,
		"truncated":     slice.Truncated,
	}), nil
}

func mcpToolSlicePatch(args map[string]any) (any, error) {
	patches, err := mcpArgChunkPatches(args, "patches")
	if err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return nil, fmt.Errorf("patches is required")
	}

	baseSpec := strings.TrimSpace(mcpArgString(args, "base_tree"))
	if baseSpec == "" {
		baseSpec = strings.TrimSpace(mcpArgString(args, "base_ref"))
	}
	if baseSpec == "" {
		baseSpec = "HEAD"
	}

	r, err := openRepo(".")
	if err != nil {
		return nil, fmt.Errorf("open repo: %w", err)
	}

	baseTree, err := r.ResolveTreeHash(baseSpec)
	if err != nil {
		return nil, err
	}

	res, err := r.ApplyChunkPatchset(baseTree, patches)
	if err != nil {
		return nil, err
	}

	return mcpVersionedMap(map[string]any{
		"base_tree":         res.BaseTree,
		"new_tree_hash":     res.NewTreeHash,
		"modified_paths":    res.ModifiedPaths,
		"signature_changes": res.SignatureChanges,
		"diagnostics":       res.Diagnostics,
	}), nil
}

func mcpSliceArgStrings(args map[string]any, key string) ([]string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d] must be a string", key, i)
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, nil
		}
		return []string{trimmed}, nil
	default:
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
}

func mcpArgChunkPatches(args map[string]any, key string) ([]repo.ChunkPatch, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	if typed, ok := raw.([]repo.ChunkPatch); ok {
		return typed, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", key, err)
	}
	var patches []repo.ChunkPatch
	if err := json.Unmarshal(encoded, &patches); err != nil {
		return nil, fmt.Errorf("decode %s: %w", key, err)
	}
	return patches, nil
}
