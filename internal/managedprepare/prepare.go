// Package managedprepare materializes only the local directories selected by
// an explicit managed capacity config and runtime policy. It has no cluster
// desired-state input and never opens files inside provider homes.
package managedprepare

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
)

// Result is the non-sensitive summary of one successful prepare operation.
type Result struct {
	Capacities  int
	Slots       int
	Directories int
}

type directoryKind uint8

const (
	directoryPrivate directoryKind = iota + 1
	directoryWorkspace
)

type directorySpec struct {
	path  string
	label string
	kind  directoryKind
}

// filesystemHooks are deliberately private test seams around the descriptor-
// relative filesystem implementation. Production always supplies zero hooks.
type filesystemHooks struct {
	beforeMkdir        func(string) error
	afterDirectoryOpen func(string) error
	beforeVerification func() error
}

// Prepare binds the exact owner plan and runtime policy before touching the
// filesystem, then creates or validates the directories needed by the first
// managed Run. It does not inspect executables, contact a cluster, or read,
// copy, validate, or otherwise inspect provider credentials.
func Prepare(ctx context.Context, plan managed.Plan, policy managedruntimepolicy.Policy) (Result, error) {
	return prepareWithHooks(ctx, plan, policy, filesystemHooks{})
}

func prepareWithHooks(ctx context.Context, plan managed.Plan, policy managedruntimepolicy.Policy, hooks filesystemHooks) (Result, error) {
	if ctx == nil {
		return Result{}, fmt.Errorf("managed prepare context is required")
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	bound, err := managedruntimepolicy.Bind(policy, plan)
	if err != nil {
		return Result{}, fmt.Errorf("bind managed prepare owner plan and runtime policy: %w", err)
	}
	specs, err := directorySpecs(bound)
	if err != nil {
		return Result{}, err
	}
	if err := prepareDirectories(ctx, specs, hooks); err != nil {
		return Result{}, err
	}
	return Result{Capacities: plan.Capacities, Slots: len(bound.Slots), Directories: len(specs)}, nil
}

func directorySpecs(bound managedruntimepolicy.BoundPlan) ([]directorySpec, error) {
	if len(bound.Slots) == 0 {
		return nil, fmt.Errorf("managed prepare bound plan has no slots")
	}

	byPath := make(map[string]directorySpec)
	add := func(path, label string, kind directoryKind) error {
		if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
			path == string(filepath.Separator) || strings.ContainsRune(path, '\x00') {
			return fmt.Errorf("%s must be an absolute normalized non-root path", label)
		}
		if existing, ok := byPath[path]; ok {
			if existing.kind != kind {
				return fmt.Errorf("managed prepare owner paths assign incompatible permissions to one directory")
			}
			return nil
		}
		byPath[path] = directorySpec{path: path, label: label, kind: kind}
		return nil
	}

	for _, slot := range bound.Slots {
		capacityRoot := filepath.Dir(filepath.Dir(slot.SlotDirectory))
		providerRoot := filepath.Dir(slot.ProviderHome)
		if slot.SlotDirectory != filepath.Join(capacityRoot, "slots", slot.ID) ||
			slot.WorkspaceDirectory != filepath.Join(capacityRoot, "workspaces", slot.ID) ||
			slot.ProviderHome != filepath.Join(providerRoot, slot.ID) {
			return nil, fmt.Errorf("managed prepare slot %q does not use the bound owner directory layout", slot.ID)
		}
		for _, spec := range []directorySpec{
			{path: capacityRoot, label: "managed capacity root", kind: directoryPrivate},
			{path: filepath.Join(capacityRoot, "slots"), label: "managed capacity slots root", kind: directoryPrivate},
			{path: filepath.Join(capacityRoot, "workspaces"), label: "managed capacity workspaces root", kind: directoryPrivate},
			{path: slot.SlotDirectory, label: "managed slot directory", kind: directoryPrivate},
			{path: filepath.Join(slot.SlotDirectory, "home"), label: "managed slot home", kind: directoryPrivate},
			{path: slot.WorkspaceDirectory, label: "managed workspace", kind: directoryWorkspace},
			{path: providerRoot, label: "managed provider-home root", kind: directoryPrivate},
			{path: slot.ProviderHome, label: "managed per-slot provider home", kind: directoryPrivate},
		} {
			if err := add(spec.path, spec.label, spec.kind); err != nil {
				return nil, err
			}
		}
	}

	specs := make([]directorySpec, 0, len(byPath))
	for _, spec := range byPath {
		specs = append(specs, spec)
	}
	sort.Slice(specs, func(left, right int) bool {
		leftDepth := pathDepth(specs[left].path)
		rightDepth := pathDepth(specs[right].path)
		if leftDepth != rightDepth {
			return leftDepth < rightDepth
		}
		return specs[left].path < specs[right].path
	})
	return specs, nil
}

func pathDepth(path string) int {
	cleaned := strings.TrimPrefix(filepath.Clean(path), string(filepath.Separator))
	if cleaned == "" {
		return 0
	}
	return strings.Count(cleaned, string(filepath.Separator)) + 1
}
