// Package managedherder implements the ExternalSlot subset of Substrate's
// AteomHerder service. It translates cluster-owned cold Run/Terminate calls to
// one owner-selected local runtime slot and rejects snapshot lifecycle calls.
package managedherder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
	"github.com/google/uuid"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedconfig"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	configEnvironmentName    = "KAGENT_CONFIG_JSON"
	cardEnvironmentName      = "KAGENT_AGENT_CARD_JSON"
	codingContainerName      = "kagent"
	readinessTimeoutSeconds  = 30
	portableConfigVersion    = "v2"
	maximumConfigBytes       = 96 << 10
	maximumAgentCardBytes    = 64 << 10
	maximumContainerImageLen = 4096
)

var (
	pinnedImagePattern = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	objectNamePattern  = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]{0,251}[a-z0-9])?$`)
	// ErrRuntimeLifecycleUnknown tells Service that a failed Start still owns
	// local lifecycle state and must remain terminable by the exact Actor.
	ErrRuntimeLifecycleUnknown = errors.New("managed ExternalSlot runtime lifecycle is uncertain")
)

// RuntimeController owns the local native process or Docker container for one
// advertised slot. Implementations must make Start and Stop join an in-flight
// operation. A Start that cannot prove cleanup must wrap
// ErrRuntimeLifecycleUnknown so Service retains exact termination authority.
// RecoverStop is invoked when a newly constructed Service receives Terminate
// before Run; it must recover and stop only the exact termination identity or
// fail closed rather than treating missing in-memory state as proof of absence.
type RuntimeController interface {
	Start(context.Context, Activation) error
	Stop(context.Context, Activation) error
	RecoverStop(context.Context, Activation) error
}

// Activation is the strictly validated, credential-free declarative payload
// for one Actor incarnation. The local controller chooses the launcher and
// executable; neither can be supplied by the cluster payload.
type Activation struct {
	TargetWorkerUID   string
	Atespace          string
	ActorName         string
	ActorUID          string
	TemplateNamespace string
	TemplateName      string
	Runtime           materialize.Provider
	Image             string
	ConfigJSON        []byte
	AgentCardJSON     []byte
	CPUMillis         int64
	MemoryBytes       int64
	digest            string
	terminationDigest string
}

// Digest returns the immutable activation identity without exposing its
// instructions, model, skills, or public card.
func (activation Activation) Digest() string { return activation.digest }

// TerminationDigest identifies exactly the immutable fields carried by both
// RunRequest and TerminateRequest. Resource limits remain part of Digest, but
// TerminateRequest does not carry them and therefore cannot authenticate them.
func (activation Activation) TerminationDigest() string { return activation.terminationDigest }

// Format prevents declarative JSON and local scheduling details from entering
// generic logs.
func (Activation) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed ExternalSlot activation [declarative payload redacted]")
}

// MarshalJSON blocks accidental serialization of the instruction and Agent
// Card payloads. activationDigest uses its own narrow private projection.
func (Activation) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed ExternalSlot activation cannot be JSON encoded")
}

// Service is bound to exactly one advertised slot and its owner-selected
// runtime. Do not copy a Service after first use.
type Service struct {
	ateletpb.UnimplementedAteomHerderServer

	runtime    materialize.Provider
	contract   managedruntimecontract.Contract
	controller RuntimeController

	mu         sync.Mutex
	current    *Activation
	knownEmpty bool
}

// NewService creates one slot-local AteomHerder endpoint.
func NewService(runtime materialize.Provider, controller RuntimeController) (*Service, error) {
	return NewServiceWithContract(runtime, managedruntimecontract.ClientLocalV2, controller)
}

// NewServiceWithContract binds config validation to the owner-selected local
// runtime ABI. WorkloadSpec cannot choose or override this value.
func NewServiceWithContract(runtime materialize.Provider, contract managedruntimecontract.Contract, controller RuntimeController) (*Service, error) {
	if runtime != materialize.ProviderCodex && runtime != materialize.ProviderClaude {
		return nil, fmt.Errorf("managed ExternalSlot runtime must be codex or claude")
	}
	normalized, err := managedruntimecontract.Normalize(contract)
	if err != nil {
		return nil, err
	}
	if (normalized == managedruntimecontract.KagentCodexV1 && runtime != materialize.ProviderCodex) ||
		(normalized == managedruntimecontract.KagentClaudeV1 && runtime != materialize.ProviderClaude) {
		return nil, fmt.Errorf("managed kagent external contract does not match the selected runtime")
	}
	if controller == nil {
		return nil, fmt.Errorf("managed ExternalSlot runtime controller is required")
	}
	return &Service{runtime: runtime, contract: normalized, controller: controller}, nil
}

// Run cold-starts one Actor. An exact retry is idempotent; a slot cannot be
// rebound to another Actor until the current incarnation is terminated.
func (service *Service) Run(ctx context.Context, request *ateletpb.RunRequest) (*ateletpb.RunResponse, error) {
	if service == nil || service.controller == nil {
		return nil, status.Error(codes.FailedPrecondition, "managed ExternalSlot service is unavailable")
	}
	activation, err := activationFromRunForContract(request, service.runtime, service.contract)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid managed ExternalSlot Run request")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	service.mu.Lock()
	defer service.mu.Unlock()
	if service.current != nil {
		if sameActivation(*service.current, activation) {
			// Re-enter the controller on an exact retry. The controller joins or
			// reuses a healthy activation, and can recover a runtime whose direct
			// child exited after the original Run response.
			if err := service.controller.Start(ctx, *service.current); err != nil {
				if ctx.Err() != nil {
					return nil, status.FromContextError(ctx.Err()).Err()
				}
				return nil, status.Error(codes.Unavailable, "managed ExternalSlot runtime retry failed")
			}
			return &ateletpb.RunResponse{}, nil
		}
		return nil, status.Error(codes.FailedPrecondition, "managed ExternalSlot is already assigned")
	}
	if err := service.controller.Start(ctx, activation); err != nil {
		if errors.Is(err, ErrRuntimeLifecycleUnknown) {
			owned := cloneActivation(activation)
			service.current = &owned
			service.knownEmpty = false
		}
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, "managed ExternalSlot runtime start failed")
	}
	owned := cloneActivation(activation)
	service.current = &owned
	service.knownEmpty = false
	return &ateletpb.RunResponse{}, nil
}

// Terminate stops the exact active Actor. Repeating termination after a
// completed stop is safe; a different active incarnation is never affected.
func (service *Service) Terminate(ctx context.Context, request *ateletpb.TerminateRequest) (*ateletpb.TerminateResponse, error) {
	if service == nil || service.controller == nil {
		return nil, status.Error(codes.FailedPrecondition, "managed ExternalSlot service is unavailable")
	}
	activation, err := activationFromTerminateForContract(request, service.runtime, service.contract)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid managed ExternalSlot Terminate request")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	service.mu.Lock()
	defer service.mu.Unlock()
	if service.current == nil {
		if service.knownEmpty {
			return &ateletpb.TerminateResponse{}, nil
		}
		if err := service.controller.RecoverStop(ctx, activation); err != nil {
			if ctx.Err() != nil {
				return nil, status.FromContextError(ctx.Err()).Err()
			}
			return nil, status.Error(codes.Unavailable, "managed ExternalSlot runtime recovery stop failed")
		}
		service.knownEmpty = true
		return &ateletpb.TerminateResponse{}, nil
	}
	if !sameTermination(*service.current, activation) {
		return nil, status.Error(codes.FailedPrecondition, "managed ExternalSlot termination does not match the active assignment")
	}
	if err := service.controller.Stop(ctx, *service.current); err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, "managed ExternalSlot runtime stop failed")
	}
	service.current = nil
	service.knownEmpty = true
	return &ateletpb.TerminateResponse{}, nil
}

func (service *Service) Checkpoint(context.Context, *ateletpb.CheckpointRequest) (*ateletpb.CheckpointResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ExternalSlot snapshot lifecycle is not supported")
}

func (service *Service) Restore(context.Context, *ateletpb.RestoreRequest) (*ateletpb.RestoreResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ExternalSlot snapshot lifecycle is not supported")
}

func (service *Service) UploadPausedCheckpoint(context.Context, *ateletpb.UploadPausedCheckpointRequest) (*ateletpb.UploadPausedCheckpointResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ExternalSlot snapshot lifecycle is not supported")
}

func activationFromRun(request *ateletpb.RunRequest, expected materialize.Provider) (Activation, error) {
	return activationFromRunForContract(request, expected, managedruntimecontract.ClientLocalV2)
}

func activationFromRunForContract(request *ateletpb.RunRequest, expected materialize.Provider, contract managedruntimecontract.Contract) (Activation, error) {
	if request == nil || hasUnknownProtoFields(request) || request.GetSandboxAssets() != nil || request.GetEgressGateway() != nil {
		return Activation{}, fmt.Errorf("cold external Run without sandbox or egress gateway is required")
	}
	return activationFromSpec(
		request.GetTargetAteomUid(), request.GetAtespace(), request.GetActorName(), request.GetActorUid(),
		request.GetActorTemplateNamespace(), request.GetActorTemplateName(), request.GetSpec(),
		request.GetCpuMilli(), request.GetMemoryBytes(), expected, contract,
	)
}

func activationFromTerminate(request *ateletpb.TerminateRequest, expected materialize.Provider) (Activation, error) {
	return activationFromTerminateForContract(request, expected, managedruntimecontract.ClientLocalV2)
}

func activationFromTerminateForContract(request *ateletpb.TerminateRequest, expected materialize.Provider, contract managedruntimecontract.Contract) (Activation, error) {
	if request == nil || hasUnknownProtoFields(request) {
		return Activation{}, fmt.Errorf("termination request is required")
	}
	return activationFromSpec(
		request.GetTargetAteomUid(), request.GetAtespace(), request.GetActorName(), request.GetActorUid(),
		request.GetActorTemplateNamespace(), request.GetActorTemplateName(), request.GetSpec(), 0, 0, expected, contract,
	)
}

func activationFromSpec(targetUID, atespace, actorName, actorUID, templateNamespace, templateName string, spec *ateletpb.WorkloadSpec, cpuMillis, memoryBytes int64, expected materialize.Provider, contract managedruntimecontract.Contract) (Activation, error) {
	identity := Activation{
		TargetWorkerUID: targetUID, Atespace: atespace, ActorName: actorName, ActorUID: actorUID,
		TemplateNamespace: templateNamespace, TemplateName: templateName, Runtime: expected,
	}
	if err := validateActivationIdentity(identity); err != nil {
		return Activation{}, err
	}
	if cpuMillis < 0 || memoryBytes < 0 {
		return Activation{}, fmt.Errorf("resource limits must not be negative")
	}
	if spec == nil || hasUnknownProtoFields(spec) || len(spec.GetContainers()) != 1 || len(spec.GetVolumes()) != 0 {
		return Activation{}, fmt.Errorf("exactly one volume-free coding container is required")
	}
	container := spec.GetContainers()[0]
	if container == nil || hasUnknownProtoFields(container) || container.GetName() != codingContainerName {
		return Activation{}, fmt.Errorf("coding container identity is invalid")
	}
	if len(container.GetImage()) > maximumContainerImageLen || !pinnedImagePattern.MatchString(container.GetImage()) {
		return Activation{}, fmt.Errorf("container image must be digest-pinned")
	}
	if len(container.GetCommand()) != 0 || len(container.GetArgs()) != 0 || len(container.GetVolumeMounts()) != 0 || container.GetSecurityContext() != nil {
		return Activation{}, fmt.Errorf("container command, arguments, mounts, and security context must be empty")
	}
	if ready := container.GetReadyz(); ready == nil || hasUnknownProtoFields(ready) || ready.GetHttpGet() == nil || hasUnknownProtoFields(ready.GetHttpGet()) || ready.GetHttpGet().GetPath() != "/readyz" || ready.GetHttpGet().GetPort() != 8081 || ready.GetTimeoutSeconds() != readinessTimeoutSeconds {
		return Activation{}, fmt.Errorf("coding container readiness contract is invalid")
	}
	if container.GetResources() != nil {
		return Activation{}, fmt.Errorf("container-local resource limits are not part of the coding runtime contract")
	}
	for _, entry := range container.GetEnv() {
		if entry == nil || hasUnknownProtoFields(entry) {
			return Activation{}, fmt.Errorf("coding container environment is invalid")
		}
	}
	environment, err := exactEnvironment(container.GetEnv())
	if err != nil {
		return Activation{}, err
	}
	configJSON := []byte(environment[configEnvironmentName])
	cardJSON := []byte(environment[cardEnvironmentName])
	runtime, err := validateRuntimeConfig(configJSON, expected, contract)
	if err != nil || runtime != expected {
		return Activation{}, fmt.Errorf("coding config does not match the owner-selected runtime contract")
	}
	if err := validateAgentCard(cardJSON); err != nil {
		return Activation{}, err
	}

	activation := identity
	activation.Runtime = runtime
	activation.Image = container.GetImage()
	activation.ConfigJSON = slices.Clone(configJSON)
	activation.AgentCardJSON = slices.Clone(cardJSON)
	activation.CPUMillis = cpuMillis
	activation.MemoryBytes = memoryBytes
	digest, err := activationDigest(activation)
	if err != nil {
		return Activation{}, err
	}
	activation.digest = digest
	terminationDigest, err := activationTerminationDigest(activation)
	if err != nil {
		return Activation{}, err
	}
	activation.terminationDigest = terminationDigest
	return activation, nil
}

func validateRuntimeConfig(raw []byte, expected materialize.Provider, contract managedruntimecontract.Contract) (materialize.Provider, error) {
	normalized, err := managedruntimecontract.Normalize(contract)
	if err != nil {
		return "", err
	}
	switch normalized {
	case managedruntimecontract.ClientLocalV2:
		return validatePortableConfig(raw)
	case managedruntimecontract.KagentCodexV1:
		if expected != materialize.ProviderCodex {
			return "", fmt.Errorf("kagent Codex config requires the codex runtime")
		}
		if err := managedconfig.ValidateKagentCodexPortableV2(raw); err != nil {
			return "", err
		}
		return materialize.ProviderCodex, nil
	case managedruntimecontract.KagentClaudeV1:
		if expected != materialize.ProviderClaude {
			return "", fmt.Errorf("kagent Claude config requires the claude runtime")
		}
		if err := managedconfig.ValidateKagentClaudePortableV2(raw); err != nil {
			return "", err
		}
		return materialize.ProviderClaude, nil
	default:
		return "", fmt.Errorf("managed runtime contract is unsupported")
	}
}

type reflectedProtoMessage interface {
	ProtoReflect() protoreflect.Message
}

func hasUnknownProtoFields(message reflectedProtoMessage) bool {
	return len(message.ProtoReflect().GetUnknown()) != 0
}

func validateActivationIdentity(activation Activation) error {
	if parsed, err := uuid.Parse(activation.TargetWorkerUID); err != nil || parsed.String() != activation.TargetWorkerUID {
		return fmt.Errorf("target Worker UID must be a canonical UUID")
	}
	if parsed, err := uuid.Parse(activation.ActorUID); err != nil || parsed.String() != activation.ActorUID {
		return fmt.Errorf("Actor UID must be a canonical UUID")
	}
	for label, value := range map[string]string{
		"atespace": activation.Atespace, "actor name": activation.ActorName, "template namespace": activation.TemplateNamespace, "template name": activation.TemplateName,
	} {
		if len(value) > 253 || !objectNamePattern.MatchString(value) {
			return fmt.Errorf("%s is invalid", label)
		}
	}
	return nil
}

func exactEnvironment(entries []*ateletpb.EnvEntry) (map[string]string, error) {
	if len(entries) != 2 {
		return nil, fmt.Errorf("coding container requires exactly two declarative environment entries")
	}
	result := make(map[string]string, 2)
	for _, entry := range entries {
		if entry == nil || (entry.GetName() != configEnvironmentName && entry.GetName() != cardEnvironmentName) {
			return nil, fmt.Errorf("coding container contains a forbidden environment entry")
		}
		if _, duplicate := result[entry.GetName()]; duplicate {
			return nil, fmt.Errorf("coding container contains a duplicate environment entry")
		}
		result[entry.GetName()] = entry.GetValue()
	}
	return result, nil
}

func validatePortableConfig(raw []byte) (materialize.Provider, error) {
	if len(raw) == 0 || len(raw) > maximumConfigBytes || !utf8.Valid(raw) {
		return "", fmt.Errorf("portable coding config is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var envelope struct {
		Version string          `json:"version"`
		Runtime string          `json:"runtime"`
		Root    json.RawMessage `json:"root"`
	}
	if err := decoder.Decode(&envelope); err != nil {
		return "", fmt.Errorf("portable coding config is invalid")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF || envelope.Version != portableConfigVersion || len(envelope.Root) == 0 || string(envelope.Root) == "null" {
		return "", fmt.Errorf("portable coding config is invalid")
	}
	runtime := materialize.Provider(envelope.Runtime)
	if runtime != materialize.ProviderCodex && runtime != materialize.ProviderClaude {
		return "", fmt.Errorf("portable coding runtime is invalid")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(envelope.Root, &root); err != nil || len(root) == 0 {
		return "", fmt.Errorf("portable coding root is invalid")
	}
	canonical, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(raw, canonical) {
		return "", fmt.Errorf("portable coding config must be canonical JSON")
	}
	return runtime, nil
}

func validateAgentCard(raw []byte) error {
	if len(raw) == 0 || len(raw) > maximumAgentCardBytes || !utf8.Valid(raw) {
		return fmt.Errorf("coding Agent Card is invalid")
	}
	var object map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&object); err != nil || object == nil || len(object) == 0 {
		return fmt.Errorf("coding Agent Card is invalid")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("coding Agent Card is invalid")
	}
	return nil
}

func activationDigest(activation Activation) (string, error) {
	raw, err := json.Marshal(struct {
		TargetWorkerUID   string               `json:"targetWorkerUid"`
		Atespace          string               `json:"atespace"`
		ActorName         string               `json:"actorName"`
		ActorUID          string               `json:"actorUid"`
		TemplateNamespace string               `json:"templateNamespace"`
		TemplateName      string               `json:"templateName"`
		Runtime           materialize.Provider `json:"runtime"`
		Image             string               `json:"image"`
		ConfigJSON        json.RawMessage      `json:"config"`
		AgentCardJSON     json.RawMessage      `json:"agentCard"`
		CPUMillis         int64                `json:"cpuMillis"`
		MemoryBytes       int64                `json:"memoryBytes"`
	}{
		TargetWorkerUID: activation.TargetWorkerUID, Atespace: activation.Atespace, ActorName: activation.ActorName, ActorUID: activation.ActorUID,
		TemplateNamespace: activation.TemplateNamespace, TemplateName: activation.TemplateName, Runtime: activation.Runtime,
		Image: activation.Image, ConfigJSON: activation.ConfigJSON, AgentCardJSON: activation.AgentCardJSON,
		CPUMillis: activation.CPUMillis, MemoryBytes: activation.MemoryBytes,
	})
	if err != nil {
		return "", fmt.Errorf("encode managed ExternalSlot activation: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func activationTerminationDigest(activation Activation) (string, error) {
	raw, err := json.Marshal(struct {
		TargetWorkerUID   string               `json:"targetWorkerUid"`
		Atespace          string               `json:"atespace"`
		ActorName         string               `json:"actorName"`
		ActorUID          string               `json:"actorUid"`
		TemplateNamespace string               `json:"templateNamespace"`
		TemplateName      string               `json:"templateName"`
		Runtime           materialize.Provider `json:"runtime"`
		Image             string               `json:"image"`
		ConfigJSON        json.RawMessage      `json:"config"`
		AgentCardJSON     json.RawMessage      `json:"agentCard"`
	}{
		TargetWorkerUID: activation.TargetWorkerUID, Atespace: activation.Atespace, ActorName: activation.ActorName, ActorUID: activation.ActorUID,
		TemplateNamespace: activation.TemplateNamespace, TemplateName: activation.TemplateName, Runtime: activation.Runtime,
		Image: activation.Image, ConfigJSON: activation.ConfigJSON, AgentCardJSON: activation.AgentCardJSON,
	})
	if err != nil {
		return "", fmt.Errorf("encode managed ExternalSlot termination identity: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func sameActor(left, right Activation) bool {
	return left.TargetWorkerUID == right.TargetWorkerUID && left.Atespace == right.Atespace && left.ActorName == right.ActorName && left.ActorUID == right.ActorUID && left.TemplateNamespace == right.TemplateNamespace && left.TemplateName == right.TemplateName
}

func sameActivation(left, right Activation) bool {
	return sameActor(left, right) && left.digest == right.digest
}

func sameTermination(left, right Activation) bool {
	return sameActor(left, right) && left.terminationDigest == right.terminationDigest
}

func cloneActivation(activation Activation) Activation {
	activation.ConfigJSON = slices.Clone(activation.ConfigJSON)
	activation.AgentCardJSON = slices.Clone(activation.AgentCardJSON)
	return activation
}

var (
	_ ateletpb.AteomHerderServer = (*Service)(nil)
	_ fmt.Formatter              = Activation{}
	_ json.Marshaler             = Activation{}
)
