package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/a2aproject/a2a-go/a2asrv"
)

const executionProfileExtensionURI = "https://yourown.chat/a2a/extensions/execution-profile/v1"

var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

type executionOptions struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	Speed  string `json:"speed,omitempty"`
}

type sessionProfile struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type modelProfile struct {
	Model   string   `json:"model"`
	Efforts []string `json:"efforts"`
	Speeds  []string `json:"speeds"`
}

type executionCatalog struct {
	Profiles []modelProfile `json:"profiles"`
}

type executionCatalogProvider interface {
	ExecutionCatalog() executionCatalog
}

func parseExecutionOptions(reqCtx *a2asrv.RequestContext) (executionOptions, bool, error) {
	if reqCtx.Message != nil && reqCtx.Message.Metadata != nil {
		if _, exists := reqCtx.Message.Metadata[executionProfileExtensionURI]; exists {
			return executionOptions{}, false, fmt.Errorf("execution profile must be provided in request metadata, not message metadata")
		}
	}
	if reqCtx.Metadata == nil {
		return executionOptions{}, false, nil
	}
	value, exists := reqCtx.Metadata[executionProfileExtensionURI]
	if !exists {
		return executionOptions{}, false, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return executionOptions{}, false, fmt.Errorf("encode execution profile: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var options executionOptions
	if err := decoder.Decode(&options); err != nil {
		return executionOptions{}, false, fmt.Errorf("execution profile must be an object with string model, effort, and speed fields: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return executionOptions{}, false, fmt.Errorf("execution profile must contain exactly one object")
	}
	options.Model = strings.TrimSpace(options.Model)
	options.Effort = strings.ToLower(strings.TrimSpace(options.Effort))
	options.Speed = strings.ToLower(strings.TrimSpace(options.Speed))
	if options.Model != "" && !modelIDPattern.MatchString(options.Model) {
		return executionOptions{}, false, fmt.Errorf("execution profile model has an invalid identifier")
	}
	if options.Speed != "" && options.Speed != "standard" && options.Speed != "fast" {
		return executionOptions{}, false, fmt.Errorf("execution profile speed must be standard or fast")
	}
	return options, true, nil
}

func (c executionCatalog) validate(options executionOptions) error {
	if options.Model == "" {
		if options.Effort != "" || options.Speed != "" {
			return fmt.Errorf("execution profile model is required when effort or speed is selected")
		}
		return nil
	}
	for _, profile := range c.Profiles {
		if profile.Model != options.Model {
			continue
		}
		if options.Effort != "" && !slices.Contains(profile.Efforts, options.Effort) {
			return fmt.Errorf("effort %q is not available for model %q", options.Effort, options.Model)
		}
		if options.Speed != "" && !slices.Contains(profile.Speeds, options.Speed) {
			return fmt.Errorf("speed %q is not available for model %q", options.Speed, options.Model)
		}
		return nil
	}
	return fmt.Errorf("model %q is not allowed by this agent", options.Model)
}

func (c executionCatalog) extensionParams(instanceID string, maxConcurrentTurns int) map[string]any {
	return map[string]any{
		"instanceId":         instanceID,
		"maxConcurrentTurns": maxConcurrentTurns,
		"scope": map[string]string{
			"model":  "context",
			"effort": "context",
			"speed":  "turn",
		},
		"profiles": c.Profiles,
	}
}

func (o executionOptions) sessionProfile() sessionProfile {
	return sessionProfile{Model: o.Model, Effort: o.Effort}
}

func (o executionOptions) metadata() map[string]any {
	metadata := map[string]any{}
	if o.Model != "" {
		metadata["model"] = o.Model
	}
	if o.Effort != "" {
		metadata["effort"] = o.Effort
	}
	if o.Speed != "" {
		metadata["speed"] = o.Speed
	}
	return metadata
}

func (p sessionProfile) apply(requested executionOptions) (executionOptions, error) {
	if requested.Model != "" && requested.Model != p.Model {
		return executionOptions{}, fmt.Errorf("model is fixed for this context; use a new context ID to change it")
	}
	if requested.Effort != "" && requested.Effort != p.Effort {
		return executionOptions{}, fmt.Errorf("effort is fixed for this context; use a new context ID to change it")
	}
	return executionOptions{Model: p.Model, Effort: p.Effort, Speed: requested.Speed}, nil
}

func filterCatalog(catalog executionCatalog, allowed []string, fallbackEfforts, fallbackSpeeds []string) executionCatalog {
	if len(allowed) == 0 {
		catalog.normalize()
		return catalog
	}
	byModel := make(map[string]modelProfile, len(catalog.Profiles))
	for _, profile := range catalog.Profiles {
		byModel[profile.Model] = profile
	}
	filtered := executionCatalog{}
	for _, model := range allowed {
		profile, exists := byModel[model]
		if !exists {
			profile = modelProfile{Model: model, Efforts: slices.Clone(fallbackEfforts), Speeds: slices.Clone(fallbackSpeeds)}
		}
		filtered.Profiles = append(filtered.Profiles, profile)
	}
	filtered.normalize()
	return filtered
}

func (c *executionCatalog) normalize() {
	for index := range c.Profiles {
		c.Profiles[index].Efforts = sortedUnique(c.Profiles[index].Efforts)
		c.Profiles[index].Speeds = sortedUnique(c.Profiles[index].Speeds)
	}
	sort.Slice(c.Profiles, func(i, j int) bool { return c.Profiles[i].Model < c.Profiles[j].Model })
}

func sortedUnique(values []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
