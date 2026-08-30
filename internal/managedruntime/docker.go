package managedruntime

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimeinput"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	dockerSandboxPolicyVersion = "v3"
	dockerImageContractLabel   = "dev.yourown-chat.managed-runtime-contract"
	dockerImageContractVersion = "v1"
	dockerRuntimeEntrypoint    = "/usr/bin/tini"
	dockerRuntimeBinary        = "/usr/local/bin/client-local"
	managedLabel               = "dev.yourown-chat.managed"
	slotLabel                  = "dev.yourown-chat.slot"
	generationLabel            = "dev.yourown-chat.generation"
	activationLabel            = "dev.yourown-chat.activation"
	policyLabel                = "dev.yourown-chat.policy"
	readinessLabel             = "dev.yourown-chat.readiness-sha256"
	readinessContainer         = "8081/tcp"
	uncertainCreateReconcile   = 500 * time.Millisecond
)

func dockerRuntimeCommand() []string {
	return []string{
		"--", dockerRuntimeBinary, "managed", "runtime", "serve",
		"--listen", "0.0.0.0:8081", "--container",
	}
}

var containerIDPattern = regexp.MustCompile(`^[a-f0-9]{12,64}$`)

var dockerEnvironmentAllowlist = []string{
	"HOME", "PATH", "USER", "LOGNAME", "TMPDIR", "TMP", "TEMP",
	"XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"DOCKER_API_VERSION", "DOCKER_CONFIG", "DOCKER_CONTEXT", "DOCKER_DEFAULT_PLATFORM",
	"DOCKER_HOST", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH",
	"DOCKER_CONTENT_TRUST", "DOCKER_CONTENT_TRUST_SERVER", "DOCKER_CUSTOM_HEADERS",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

type dockerLauncher struct {
	config   Config
	executor runner.Executor
	probe    ReadinessProbe
	identity func() (string, string, error)
}

type dockerInstance struct {
	launcher        *dockerLauncher
	activation      managedherder.Activation
	name            string
	readinessToken  string
	endpoint        string
	createdHere     bool
	uncertainCreate bool

	mu      sync.Mutex
	stopped bool
	err     error
}

type containerInfo struct {
	id          string
	image       string
	state       string
	labels      map[string]string
	environment []string
	mounts      []containerMount
	tmpfs       map[string]string
	entrypoint  []string
	command     []string
}

type containerMount struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

func (launcher *dockerLauncher) Start(ctx context.Context, activation managedherder.Activation) (runtimeInstance, error) {
	if err := validateSlotFilesystem(launcher.config); err != nil {
		return nil, err
	}
	if _, _, err := launcher.currentIdentity(); err != nil {
		return nil, fmt.Errorf("resolve managed Docker runtime identity: %w", err)
	}
	if err := launcher.verifyLocalDaemon(ctx); err != nil {
		return nil, err
	}
	if err := launcher.drainStaleGenerationContainers(ctx); err != nil {
		return nil, err
	}
	lease, err := launcher.loadDockerLease(activation)
	if err != nil {
		return nil, err
	}
	name := containerName(launcher.config)
	existing, err := launcher.findContainer(ctx, name)
	if err != nil {
		return nil, err
	}
	readinessToken := ""
	createdHere := false
	if existing != nil {
		if lease == nil {
			return nil, fmt.Errorf("existing managed Docker container has no durable local launch lease and cannot be adopted")
		}
		if err := launcher.verifyContainer(*existing, activation, ""); err != nil {
			return nil, err
		}
		if lease.State == dockerLeaseCreated && lease.ContainerID != existing.id {
			return nil, fmt.Errorf("existing managed Docker container does not match the durable local launch lease")
		}
		readinessToken = lease.ReadinessToken
		if err := launcher.verifyContainer(*existing, activation, readinessToken); err != nil {
			return nil, err
		}
		if lease.State == dockerLeaseCreating {
			lease.State = dockerLeaseCreated
			lease.ContainerID = existing.id
			if err := launcher.writeDockerLease(*lease); err != nil {
				return &dockerInstance{
					launcher: launcher, activation: activation, name: name,
					readinessToken: readinessToken, uncertainCreate: true,
				}, err
			}
		}
	} else {
		if lease != nil {
			if lease.State == dockerLeaseCreating {
				return &dockerInstance{
					launcher: launcher, activation: activation, name: name,
					readinessToken: lease.ReadinessToken, uncertainCreate: true,
				}, ErrLifecycleUnknown
			}
			if err := launcher.cleanupDockerInput(launcher.config.Generation); err != nil {
				return nil, err
			}
			if err := launcher.removeDockerLease(launcher.config.Generation); err != nil {
				return nil, err
			}
		} else if err := launcher.cleanupDockerInput(launcher.config.Generation); err != nil {
			return nil, err
		}
		if err := launcher.verifyLocalImage(ctx, activation); err != nil {
			return nil, err
		}
		readinessToken, err = newReadinessToken()
		if err != nil {
			return nil, err
		}
		lease := newDockerLease(launcher.config, activation, readinessToken)
		paths, err := launcher.prepareDockerInput(activation, readinessToken, true, true)
		if err != nil {
			return nil, err
		}
		if err := launcher.writeDockerLease(lease); err != nil {
			cleanupErr := launcher.cleanupDockerInput(launcher.config.Generation)
			return nil, errors.Join(err, cleanupErr)
		}
		created, err := launcher.createContainer(ctx, name, activation, readinessToken, paths)
		if err != nil {
			uncertain := &dockerInstance{
				launcher: launcher, activation: activation, name: name,
				readinessToken: readinessToken, uncertainCreate: true,
			}
			reconciled, reconcileErr := launcher.reconcileContainerAfterCreateError(ctx, name)
			if reconcileErr != nil {
				return uncertain, fmt.Errorf("%w; reconcile create: %v", err, reconcileErr)
			}
			if reconciled == nil {
				return uncertain, err
			}
			if verifyErr := launcher.verifyContainer(*reconciled, activation, ""); verifyErr != nil {
				return uncertain, fmt.Errorf("%w; reconcile create ownership: %v", err, verifyErr)
			}
			if verifyErr := launcher.verifyContainer(*reconciled, activation, readinessToken); verifyErr != nil {
				return uncertain, fmt.Errorf("%w; reconcile create readiness ownership: %v", err, verifyErr)
			}
			existing = reconciled
		} else {
			createdHere = true
			existing, err = launcher.inspectContainer(ctx, created)
			if err != nil {
				return &dockerInstance{
					launcher: launcher, activation: activation, name: name,
					readinessToken: readinessToken, createdHere: true, uncertainCreate: true,
				}, err
			}
			if err := launcher.verifyContainer(*existing, activation, readinessToken); err != nil {
				return &dockerInstance{
					launcher: launcher, activation: activation, name: name,
					readinessToken: readinessToken, createdHere: true, uncertainCreate: true,
				}, err
			}
		}
		lease.State = dockerLeaseCreated
		lease.ContainerID = existing.id
		if err := launcher.writeDockerLease(lease); err != nil {
			return &dockerInstance{
				launcher: launcher, activation: activation, name: name,
				readinessToken: readinessToken, createdHere: createdHere, uncertainCreate: true,
			}, err
		}
	}

	instance := &dockerInstance{
		launcher: launcher, activation: activation, name: name,
		readinessToken: readinessToken, createdHere: createdHere,
	}
	requireToken := existing.state == "created" || existing.state == "exited"
	if _, err := launcher.prepareDockerInput(activation, readinessToken, requireToken, false); err != nil {
		return instance, err
	}
	switch existing.state {
	case "created", "exited":
		if _, err := launcher.run(ctx, "container", "start", existing.id); err != nil {
			return failedDockerStart(instance, fmt.Errorf("start managed Docker container: %w", err))
		}
	case "running":
		// Reconnect to an exact, already-running container.
	default:
		return instance, fmt.Errorf("managed Docker container is in an unsupported lifecycle state")
	}

	endpoint, err := launcher.readinessEndpoint(ctx, existing.id)
	if err != nil {
		return failedDockerStart(instance, err)
	}
	readyCtx, cancel := readinessContext(ctx)
	defer cancel()
	if err := launcher.probe.Wait(readyCtx, ReadinessExpectation{
		Endpoint: endpoint, ReadinessToken: readinessToken, TransportToken: readinessToken,
	}); err != nil {
		return failedDockerStart(instance, fmt.Errorf("managed Docker runtime readiness failed: %w", err))
	}
	if err := launcher.verifyDockerInput(activation, readinessToken, false); err != nil {
		return failedDockerStart(instance, err)
	}
	instance.endpoint = endpoint
	return instance, nil
}

// RecoverStop handles Terminate as the first call after process restart. The
// request authenticates the immutable termination projection while the private
// lease supplies the original full activation digest, launch nonce, and exact
// container identity that TerminateRequest cannot carry.
func (launcher *dockerLauncher) RecoverStop(ctx context.Context, activation managedherder.Activation) error {
	if err := validateSlotFilesystem(launcher.config); err != nil {
		return err
	}
	if err := launcher.verifyLocalDaemon(ctx); err != nil {
		return err
	}
	if err := launcher.drainStaleGenerationContainers(ctx); err != nil {
		return err
	}
	lease, err := launcher.loadDockerLeaseForTermination(activation)
	if err != nil {
		return err
	}
	name := containerName(launcher.config)
	container, err := launcher.findContainer(ctx, name)
	if err != nil {
		return err
	}
	if lease == nil {
		if container != nil {
			return fmt.Errorf("existing managed Docker container has no durable local launch lease and cannot be recovery-stopped")
		}
		return nil
	}
	if container == nil {
		if lease.State == dockerLeaseCreating {
			return ErrLifecycleUnknown
		}
		if err := launcher.cleanupDockerInput(launcher.config.Generation); err != nil {
			return err
		}
		return launcher.removeDockerLease(launcher.config.Generation)
	}
	if err := launcher.verifyRecoveredContainer(ctx, *container, activation, *lease); err != nil {
		return err
	}
	if err := launcher.stopRecoveredContainer(ctx, name, activation, *lease, lease.State == dockerLeaseCreating); err != nil {
		return err
	}
	if err := launcher.cleanupDockerInput(launcher.config.Generation); err != nil {
		return err
	}
	return launcher.removeDockerLease(launcher.config.Generation)
}

func (launcher *dockerLauncher) reconcileContainerAfterCreateError(ctx context.Context, name string) (*containerInfo, error) {
	timer := time.NewTimer(uncertainCreateReconcile)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		container, err := launcher.findContainer(ctx, name)
		if err != nil {
			return nil, err
		}
		if container != nil {
			return container, nil
		}
		select {
		case <-ctx.Done():
			return nil, ErrLifecycleUnknown
		case <-timer.C:
			return nil, nil
		case <-ticker.C:
		}
	}
}

func (launcher *dockerLauncher) verifyLocalImage(ctx context.Context, activation managedherder.Activation) error {
	image := activation.Image
	result, err := launcher.run(ctx, "image", "inspect", "--format", "{{json .RepoDigests}}", image)
	if err != nil {
		return fmt.Errorf("inspect digest-pinned managed Docker image: %w", err)
	}
	var digests []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &digests); err != nil {
		return fmt.Errorf("inspect digest-pinned managed Docker image: invalid RepoDigests")
	}
	found := false
	for _, digest := range digests {
		if digest == image {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("managed Docker image is not present under the required digest")
	}
	volumesResult, err := launcher.run(ctx, "image", "inspect", "--format", "{{json .Config.Volumes}}", image)
	if err != nil {
		return fmt.Errorf("inspect managed Docker image volumes: %w", err)
	}
	var volumes map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(volumesResult.Stdout)), &volumes); err != nil {
		return fmt.Errorf("inspect managed Docker image volumes: invalid declaration")
	}
	if len(volumes) != 0 {
		return fmt.Errorf("managed Docker image declares unsupported writable volumes")
	}
	environmentResult, err := launcher.run(ctx, "image", "inspect", "--format", "{{json .Config.Env}}", image)
	if err != nil {
		return fmt.Errorf("inspect managed Docker image environment: %w", err)
	}
	var environment []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(environmentResult.Stdout)), &environment); err != nil {
		return fmt.Errorf("inspect managed Docker image environment: invalid environment")
	}
	if err := rejectManagedContainerEnvironment(environment); err != nil {
		return fmt.Errorf("managed Docker image environment is incompatible with fixed input: %w", err)
	}
	if err := rejectManagedContainerPayload(environment, activation, ""); err != nil {
		return fmt.Errorf("managed Docker image environment is incompatible with the exact activation: %w", err)
	}
	labelsResult, err := launcher.run(ctx, "image", "inspect", "--format", "{{json .Config.Labels}}", image)
	if err != nil {
		return fmt.Errorf("inspect managed Docker image contract: %w", err)
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(labelsResult.Stdout)), &labels); err != nil {
		return fmt.Errorf("inspect managed Docker image contract: invalid labels")
	}
	if labels[dockerImageContractLabel] != dockerImageContractVersion {
		return fmt.Errorf("managed Docker image does not declare the required runtime contract")
	}
	return nil
}

func (launcher *dockerLauncher) verifyLocalDaemon(ctx context.Context) error {
	if dockerContext := strings.TrimSpace(os.Getenv("DOCKER_CONTEXT")); dockerContext != "" && dockerContext != "default" {
		return fmt.Errorf("managed Docker launcher does not accept an ambient non-default Docker context")
	}
	if dockerHost := strings.TrimSpace(os.Getenv("DOCKER_HOST")); dockerHost != "" {
		if err := validateLocalDockerEndpoint(dockerHost); err != nil {
			return err
		}
	}
	result, err := launcher.run(ctx, "context", "inspect", "--format", "{{json .Endpoints.docker.Host}}")
	if err != nil {
		return fmt.Errorf("inspect managed Docker daemon endpoint: %w", err)
	}
	var endpoint string
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &endpoint); err != nil {
		return fmt.Errorf("inspect managed Docker daemon endpoint: invalid endpoint")
	}
	return validateLocalDockerEndpoint(endpoint)
}

func validateLocalDockerEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "unix" || parsed.Host != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || !filepath.IsAbs(parsed.Path) {
		return fmt.Errorf("managed Docker launcher requires a local Unix-socket daemon")
	}
	return nil
}

func (launcher *dockerLauncher) createContainer(ctx context.Context, name string, activation managedherder.Activation, readinessToken string, paths dockerInputPaths) (string, error) {
	if err := validateDockerInputPaths(launcher.config, launcher.config.Generation, paths); err != nil {
		return "", err
	}
	uid, gid, err := launcher.currentIdentity()
	if err != nil {
		return "", fmt.Errorf("resolve managed Docker runtime identity: %w", err)
	}
	tmpfs := dockerTmpfsPolicyForIdentity(uid, gid)
	arguments := []string{"container", "create", "--name", name}
	labels := launcher.labels(activation, readinessToken)
	for _, key := range []string{managedLabel, slotLabel, generationLabel, activationLabel, policyLabel, readinessLabel} {
		arguments = append(arguments, "--label", key+"="+labels[key])
	}
	arguments = append(arguments,
		"--pull", "never",
		"--log-driver", "none",
		"--entrypoint", dockerRuntimeEntrypoint,
		"--read-only",
		"--user", uid+":"+gid,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"--pids-limit", "1024",
		"--tmpfs", "/tmp:"+tmpfs["/tmp"],
		"--tmpfs", "/home/agent/.cache:"+tmpfs["/home/agent/.cache"],
		"--network", launcher.config.Docker.Network,
		"--publish", "127.0.0.1::8081",
		"--mount", "type=bind,source="+paths.public+",destination="+managedruntimeinput.ContainerDirectory+",readonly",
		"--mount", "type=bind,source="+paths.secret+",destination="+managedruntimeinput.ContainerSecretDirectory,
	)
	if activation.CPUMillis > 0 {
		arguments = append(arguments, "--cpus", formatCPUs(activation.CPUMillis))
	}
	if activation.MemoryBytes > 0 {
		memory := strconv.FormatInt(activation.MemoryBytes, 10)
		arguments = append(arguments, "--memory", memory, "--memory-swap", memory)
	}
	arguments = append(arguments, activation.Image)
	arguments = append(arguments, dockerRuntimeCommand()...)
	result, err := launcher.run(ctx, arguments...)
	if err != nil {
		return "", fmt.Errorf("create managed Docker container: %w", err)
	}
	containerID := strings.TrimSpace(result.Stdout)
	if !containerIDPattern.MatchString(containerID) {
		return "", fmt.Errorf("create managed Docker container: invalid container ID")
	}
	return containerID, nil
}

func (launcher *dockerLauncher) findContainer(ctx context.Context, name string) (*containerInfo, error) {
	result, err := launcher.run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "name=^/"+name+"$", "--format", "{{.ID}}")
	if err != nil {
		return nil, fmt.Errorf("locate managed Docker container: %w", err)
	}
	fields := strings.Fields(result.Stdout)
	if len(fields) == 0 {
		return nil, nil
	}
	if len(fields) != 1 || !containerIDPattern.MatchString(fields[0]) {
		return nil, fmt.Errorf("locate managed Docker container: ambiguous container identity")
	}
	id := fields[0]
	return launcher.inspectContainer(ctx, id)
}

func (launcher *dockerLauncher) inspectContainer(ctx context.Context, id string) (*containerInfo, error) {
	if !containerIDPattern.MatchString(id) {
		return nil, fmt.Errorf("inspect managed Docker container: invalid container identity")
	}
	labels, err := launcher.inspectContainerLabels(ctx, id)
	if err != nil {
		return nil, err
	}
	imageResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{.Config.Image}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container image: %w", err)
	}
	stateResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{.State.Status}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container state: %w", err)
	}
	environmentResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{json .Config.Env}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container environment: %w", err)
	}
	var environment []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(environmentResult.Stdout)), &environment); err != nil {
		return nil, fmt.Errorf("inspect managed Docker container environment: invalid environment")
	}
	if err := rejectManagedContainerEnvironment(environment); err != nil {
		return nil, err
	}
	mountsResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{json .Mounts}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container mounts: %w", err)
	}
	var mounts []containerMount
	if err := json.Unmarshal([]byte(strings.TrimSpace(mountsResult.Stdout)), &mounts); err != nil {
		return nil, fmt.Errorf("inspect managed Docker container mounts: invalid mounts")
	}
	tmpfsResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{json .HostConfig.Tmpfs}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container tmpfs policy: %w", err)
	}
	tmpfs := map[string]string{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(tmpfsResult.Stdout)), &tmpfs); err != nil {
		return nil, fmt.Errorf("inspect managed Docker container tmpfs policy: invalid policy")
	}
	entrypointResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{json .Config.Entrypoint}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container entrypoint: %w", err)
	}
	var entrypoint []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(entrypointResult.Stdout)), &entrypoint); err != nil {
		return nil, fmt.Errorf("inspect managed Docker container entrypoint: invalid entrypoint")
	}
	commandResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{json .Config.Cmd}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container command: %w", err)
	}
	var command []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(commandResult.Stdout)), &command); err != nil {
		return nil, fmt.Errorf("inspect managed Docker container command: invalid command")
	}
	return &containerInfo{
		id: id, labels: labels, image: strings.TrimSpace(imageResult.Stdout), state: strings.TrimSpace(stateResult.Stdout),
		environment: slices.Clone(environment), mounts: slices.Clone(mounts), tmpfs: tmpfs,
		entrypoint: slices.Clone(entrypoint), command: slices.Clone(command),
	}, nil
}

func rejectManagedContainerEnvironment(environment []string) error {
	forbidden := map[string]struct{}{
		"KAGENT_CONFIG_JSON": {}, "KAGENT_AGENT_CARD_JSON": {},
		"YOUROWN_CHAT_MANAGED_ACTIVATION": {}, readinessEnvName: {},
	}
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return fmt.Errorf("existing managed Docker container environment is invalid")
		}
		if _, blocked := forbidden[name]; blocked {
			return fmt.Errorf("existing managed Docker container contains forbidden managed environment")
		}
	}
	return nil
}

func (launcher *dockerLauncher) inspectContainerLabels(ctx context.Context, id string) (map[string]string, error) {
	labelsResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{json .Config.Labels}}", id)
	if err != nil {
		return nil, fmt.Errorf("inspect managed Docker container labels: %w", err)
	}
	labels := map[string]string{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(labelsResult.Stdout)), &labels); err != nil {
		return nil, fmt.Errorf("inspect managed Docker container labels: invalid labels")
	}
	return labels, nil
}

func (launcher *dockerLauncher) drainStaleGenerationContainers(ctx context.Context) error {
	result, err := launcher.run(ctx,
		"container", "ls", "--all", "--no-trunc",
		"--filter", "label="+managedLabel+"=true",
		"--filter", "label="+slotLabel+"="+launcher.config.SlotID,
		"--format", "{{.ID}}",
	)
	if err != nil {
		return fmt.Errorf("locate stale managed Docker generations: %w", err)
	}
	ids := strings.Fields(result.Stdout)
	if len(ids) > 256 {
		return fmt.Errorf("locate stale managed Docker generations: too many containers")
	}
	observed := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		if !containerIDPattern.MatchString(id) {
			return fmt.Errorf("locate stale managed Docker generations: invalid container identity")
		}
		labels, err := launcher.inspectContainerLabels(ctx, id)
		if err != nil {
			return err
		}
		if labels[managedLabel] != "true" || labels[slotLabel] != launcher.config.SlotID {
			return fmt.Errorf("stale managed Docker container ownership is invalid")
		}
		generation, err := strconv.ParseUint(labels[generationLabel], 10, 64)
		if err != nil || generation == 0 {
			return fmt.Errorf("stale managed Docker container generation is invalid")
		}
		nameResult, err := launcher.run(ctx, "container", "inspect", "--format", "{{.Name}}", id)
		if err != nil {
			return fmt.Errorf("inspect stale managed Docker container name: %w", err)
		}
		if strings.TrimSpace(nameResult.Stdout) != "/"+containerNameFor(launcher.config.SlotID, generation) {
			return fmt.Errorf("stale managed Docker container name is invalid")
		}
		if generation > launcher.config.Generation {
			return fmt.Errorf("managed Docker container belongs to a newer Broker session generation")
		}
		if generation == launcher.config.Generation {
			continue
		}
		if _, duplicate := observed[generation]; duplicate {
			return fmt.Errorf("stale managed Docker generation has multiple containers")
		}
		observed[generation] = struct{}{}
		lease, err := launcher.loadDockerLeaseGeneration(generation)
		if err != nil {
			return err
		}
		if lease == nil {
			return fmt.Errorf("stale managed Docker container has no durable local launch lease")
		}
		container, err := launcher.inspectContainer(ctx, id)
		if err != nil {
			return err
		}
		if err := launcher.verifyLeaseContainer(ctx, *container, *lease); err != nil {
			return err
		}
		if err := launcher.stopLeasedContainer(ctx, containerNameFor(launcher.config.SlotID, generation), *lease, lease.State == dockerLeaseCreating); err != nil {
			return err
		}
		if err := launcher.cleanupDockerInput(generation); err != nil {
			return err
		}
		if err := launcher.removeDockerLease(generation); err != nil {
			return err
		}
	}
	leaseGenerations, err := dockerLeaseGenerations(launcher.config)
	if err != nil {
		return err
	}
	for _, generation := range leaseGenerations {
		if generation > launcher.config.Generation {
			return fmt.Errorf("managed Docker lease belongs to a newer Broker session generation")
		}
		if generation == launcher.config.Generation {
			continue
		}
		if _, found := observed[generation]; found {
			continue
		}
		lease, err := launcher.loadDockerLeaseGeneration(generation)
		if err != nil {
			return err
		}
		if lease == nil {
			return fmt.Errorf("managed Docker stale lease disappeared during reconciliation")
		}
		if lease.State == dockerLeaseCreating {
			return ErrLifecycleUnknown
		}
		if err := launcher.cleanupDockerInput(generation); err != nil {
			return err
		}
		if err := launcher.removeDockerLease(generation); err != nil {
			return err
		}
	}
	return nil
}

func (launcher *dockerLauncher) verifyContainer(container containerInfo, activation managedherder.Activation, readinessToken string) error {
	if container.image != activation.Image {
		return fmt.Errorf("existing managed Docker container image does not match the activation")
	}
	for key, value := range launcher.baseLabels(activation) {
		if container.labels[key] != value {
			return fmt.Errorf("existing managed Docker container ownership does not match the slot activation")
		}
	}
	readinessDigest := container.labels[readinessLabel]
	if !readinessTokenPattern.MatchString(readinessDigest) {
		return fmt.Errorf("existing managed Docker container readiness ownership is invalid")
	}
	if readinessToken != "" && readinessDigest != readinessTokenDigest(readinessToken) {
		return fmt.Errorf("existing managed Docker container readiness ownership does not match")
	}
	if err := rejectManagedContainerPayload(container.environment, activation, readinessToken); err != nil {
		return err
	}
	if err := verifyContainerCommand(container); err != nil {
		return err
	}
	return launcher.verifyContainerMounts(container, launcher.config.Generation)
}

func (launcher *dockerLauncher) verifyRecoveredContainer(ctx context.Context, container containerInfo, activation managedherder.Activation, lease dockerLease) error {
	if container.image != activation.Image {
		return fmt.Errorf("existing managed Docker container image does not match the termination identity")
	}
	return launcher.verifyLeaseContainer(ctx, container, lease)
}

func (launcher *dockerLauncher) verifyLeaseContainer(_ context.Context, container containerInfo, lease dockerLease) error {
	if container.image != lease.Image {
		return fmt.Errorf("existing managed Docker container image does not match the durable local launch lease")
	}
	if lease.State == dockerLeaseCreated && container.id != lease.ContainerID {
		return fmt.Errorf("existing managed Docker container does not match the durable local launch lease")
	}
	expected := launcher.config
	expected.Generation = lease.Generation
	for key, value := range map[string]string{
		managedLabel: "true", slotLabel: expected.SlotID,
		generationLabel: strconv.FormatUint(expected.Generation, 10),
		activationLabel: lease.Activation, policyLabel: policyDigest(expected),
		readinessLabel: readinessTokenDigest(lease.ReadinessToken),
	} {
		if container.labels[key] != value {
			return fmt.Errorf("existing managed Docker container ownership does not match the recovery lease")
		}
	}
	if err := rejectManagedEnvironmentValues(container.environment, lease.Activation, lease.ReadinessToken); err != nil {
		return err
	}
	if err := verifyContainerCommand(container); err != nil {
		return err
	}
	return launcher.verifyContainerMounts(container, lease.Generation)
}

func verifyContainerCommand(container containerInfo) error {
	if !slices.Equal(container.entrypoint, []string{dockerRuntimeEntrypoint}) || !slices.Equal(container.command, dockerRuntimeCommand()) {
		return fmt.Errorf("existing managed Docker container command does not match the fixed runtime contract")
	}
	return nil
}

func rejectManagedContainerPayload(environment []string, activation managedherder.Activation, token string) error {
	values := []string{string(activation.ConfigJSON), string(activation.AgentCardJSON), activation.Digest()}
	if token != "" {
		values = append(values, token)
	}
	return rejectManagedEnvironmentValues(environment, values...)
}

func rejectManagedEnvironmentValues(environment []string, values ...string) error {
	for _, entry := range environment {
		for _, value := range values {
			if value != "" && strings.Contains(entry, value) {
				return fmt.Errorf("existing managed Docker container environment contains managed activation data")
			}
		}
	}
	return nil
}

func (launcher *dockerLauncher) verifyContainerMounts(container containerInfo, generation uint64) error {
	paths := inputPaths(launcher.config, generation)
	if err := validateDockerInputPaths(launcher.config, generation, paths); err != nil {
		return err
	}
	want := map[string]containerMount{
		managedruntimeinput.ContainerDirectory: {
			Type: "bind", Source: paths.public, Destination: managedruntimeinput.ContainerDirectory, RW: false,
		},
		managedruntimeinput.ContainerSecretDirectory: {
			Type: "bind", Source: paths.secret, Destination: managedruntimeinput.ContainerSecretDirectory, RW: true,
		},
	}
	uid, gid, err := launcher.currentIdentity()
	if err != nil {
		return fmt.Errorf("resolve managed Docker runtime identity: %w", err)
	}
	wantTmpfs := dockerTmpfsPolicyForIdentity(uid, gid)
	if len(container.tmpfs) != len(wantTmpfs) {
		return fmt.Errorf("existing managed Docker container has an invalid tmpfs policy")
	}
	for destination, options := range wantTmpfs {
		if container.tmpfs[destination] != options {
			return fmt.Errorf("existing managed Docker container has an invalid tmpfs policy")
		}
	}
	seen := make(map[string]struct{}, len(container.mounts))
	bindCount := 0
	tmpfsCount := 0
	for _, mount := range container.mounts {
		if mount.Type == "tmpfs" {
			if _, ok := wantTmpfs[mount.Destination]; !ok || mount.Source != "" || !mount.RW {
				return fmt.Errorf("existing managed Docker container has an invalid tmpfs mount")
			}
			if _, duplicate := seen["tmpfs:"+mount.Destination]; duplicate {
				return fmt.Errorf("existing managed Docker container has a duplicate tmpfs mount")
			}
			seen["tmpfs:"+mount.Destination] = struct{}{}
			tmpfsCount++
			continue
		}
		expected, ok := want[mount.Destination]
		if !ok || mount != expected {
			return fmt.Errorf("existing managed Docker container mount policy does not match the exact slot generation")
		}
		if _, duplicate := seen[mount.Destination]; duplicate {
			return fmt.Errorf("existing managed Docker container has a duplicate managed mount")
		}
		seen[mount.Destination] = struct{}{}
		bindCount++
	}
	if bindCount != len(want) {
		return fmt.Errorf("existing managed Docker container has an invalid bind mount set")
	}
	if tmpfsCount != 0 && tmpfsCount != len(wantTmpfs) {
		return fmt.Errorf("existing managed Docker container has an incomplete tmpfs mount set")
	}
	return nil
}

func dockerTmpfsPolicy() (map[string]string, error) {
	uid, gid, err := currentUserDockerIdentity()
	if err != nil {
		return nil, fmt.Errorf("resolve managed Docker runtime identity: %w", err)
	}
	return dockerTmpfsPolicyForIdentity(uid, gid), nil
}

func dockerTmpfsPolicyForIdentity(uid, gid string) map[string]string {
	return map[string]string{
		"/tmp":               "rw,nosuid,nodev,size=536870912,uid=" + uid + ",gid=" + gid + ",mode=1777",
		"/home/agent/.cache": "rw,nosuid,nodev,size=268435456,uid=" + uid + ",gid=" + gid + ",mode=0700",
	}
}

func (launcher *dockerLauncher) currentIdentity() (string, string, error) {
	if launcher.identity != nil {
		return launcher.identity()
	}
	return currentUserDockerIdentity()
}

func dockerIdentity(uid, gid int) (string, string, error) {
	if uid <= 0 || gid < 0 {
		return "", "", fmt.Errorf("current user identity is unavailable or is root")
	}
	return strconv.Itoa(uid), strconv.Itoa(gid), nil
}

func (launcher *dockerLauncher) readinessEndpoint(ctx context.Context, id string) (string, error) {
	result, err := launcher.run(ctx, "container", "port", id, readinessContainer)
	if err != nil {
		return "", fmt.Errorf("resolve managed Docker readiness endpoint: %w", err)
	}
	lines := []string{}
	scanner := bufio.NewScanner(strings.NewReader(result.Stdout))
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" {
			lines = append(lines, line)
		}
	}
	if scanner.Err() != nil || len(lines) != 1 {
		return "", fmt.Errorf("resolve managed Docker readiness endpoint: ambiguous port mapping")
	}
	host, port, err := net.SplitHostPort(lines[0])
	parsed := net.ParseIP(host)
	if err != nil || parsed == nil || !parsed.Equal(net.IPv4(127, 0, 0, 1)) {
		return "", fmt.Errorf("resolve managed Docker readiness endpoint: non-loopback mapping")
	}
	if parsedPort, err := strconv.ParseUint(port, 10, 16); err != nil || parsedPort == 0 {
		return "", fmt.Errorf("resolve managed Docker readiness endpoint: invalid port")
	}
	return "http://127.0.0.1:" + port + readinessPath, nil
}

func (launcher *dockerLauncher) baseLabels(activation managedherder.Activation) map[string]string {
	return map[string]string{
		managedLabel:    "true",
		slotLabel:       launcher.config.SlotID,
		generationLabel: strconv.FormatUint(launcher.config.Generation, 10),
		activationLabel: activation.Digest(),
		policyLabel:     policyDigest(launcher.config),
	}
}

func (launcher *dockerLauncher) labels(activation managedherder.Activation, readinessToken string) map[string]string {
	labels := launcher.baseLabels(activation)
	labels[readinessLabel] = readinessTokenDigest(readinessToken)
	return labels
}

func readinessTokenDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func (launcher *dockerLauncher) run(ctx context.Context, arguments ...string) (runner.CommandResult, error) {
	executable, err := launcher.executor.LookPath(launcher.config.Docker.Executable)
	if err != nil {
		return runner.CommandResult{}, fmt.Errorf("resolve Docker executable: %w", err)
	}
	return launcher.executor.Run(ctx, runner.Command{
		Path:        executable,
		Arguments:   slices.Clone(arguments),
		Environment: dockerEnvironment(),
	})
}

func dockerEnvironment() []string {
	environment := make([]string, 0, len(dockerEnvironmentAllowlist))
	for _, name := range dockerEnvironmentAllowlist {
		if value, ok := os.LookupEnv(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	return environment
}

func formatCPUs(millis int64) string {
	whole := millis / 1000
	fraction := millis % 1000
	if fraction == 0 {
		return strconv.FormatInt(whole, 10)
	}
	return strconv.FormatInt(whole, 10) + "." + strings.TrimRight(fmt.Sprintf("%03d", fraction), "0")
}

func containerName(config Config) string {
	return containerNameFor(config.SlotID, config.Generation)
}

func containerNameFor(slotID string, generation uint64) string {
	return "yourown-chat-" + slotID + "-g" + strconv.FormatUint(generation, 10)
}

func (instance *dockerInstance) Stop(ctx context.Context) error {
	instance.mu.Lock()
	defer instance.mu.Unlock()
	if instance.stopped {
		return instance.err
	}
	requiredToken := instance.readinessToken
	requirePresent := false
	if instance.uncertainCreate {
		requirePresent = true
	}
	instance.err = instance.launcher.stopContainer(ctx, instance.name, instance.activation, requiredToken, requirePresent)
	if instance.err == nil {
		instance.err = instance.launcher.cleanupDockerInput(instance.launcher.config.Generation)
	}
	if instance.err == nil {
		instance.err = instance.launcher.removeDockerLease(instance.launcher.config.Generation)
	}
	if instance.err == nil {
		instance.stopped = true
	}
	return instance.err
}

func (instance *dockerInstance) Check(ctx context.Context) error {
	if err := instance.launcher.verifyLocalDaemon(ctx); err != nil {
		return err
	}
	container, err := instance.launcher.findContainer(ctx, instance.name)
	if err != nil {
		return err
	}
	if container == nil {
		return fmt.Errorf("managed Docker runtime no longer exists")
	}
	if err := instance.launcher.verifyContainer(*container, instance.activation, instance.readinessToken); err != nil {
		return err
	}
	if container.state != "running" {
		return fmt.Errorf("managed Docker runtime is no longer running")
	}
	endpoint, err := instance.launcher.readinessEndpoint(ctx, container.id)
	if err != nil {
		return err
	}
	if endpoint != instance.endpoint {
		return fmt.Errorf("managed Docker runtime endpoint changed after activation")
	}
	readyCtx, cancel := readinessContext(ctx)
	defer cancel()
	if err := instance.launcher.probe.Wait(readyCtx, ReadinessExpectation{
		Endpoint: endpoint, ReadinessToken: instance.readinessToken, TransportToken: instance.readinessToken,
	}); err != nil {
		return fmt.Errorf("managed Docker runtime readiness recheck failed: %w", err)
	}
	return nil
}

func (instance *dockerInstance) Route() runtimeRoute {
	return runtimeRoute{
		slotID: instance.launcher.config.SlotID, generation: instance.launcher.config.Generation,
		activation: instance.activation.Digest(), endpoint: instance.endpoint, transportToken: instance.readinessToken,
	}
}

func (launcher *dockerLauncher) stopContainer(parent context.Context, name string, activation managedherder.Activation, readinessToken string, requirePresent bool) error {
	return launcher.stopContainerMatching(parent, name, requirePresent, func(ctx context.Context, container containerInfo) error {
		return launcher.verifyContainer(container, activation, readinessToken)
	})
}

func (launcher *dockerLauncher) stopRecoveredContainer(parent context.Context, name string, activation managedherder.Activation, lease dockerLease, requirePresent bool) error {
	return launcher.stopContainerMatching(parent, name, requirePresent, func(ctx context.Context, container containerInfo) error {
		return launcher.verifyRecoveredContainer(ctx, container, activation, lease)
	})
}

func (launcher *dockerLauncher) stopLeasedContainer(parent context.Context, name string, lease dockerLease, requirePresent bool) error {
	return launcher.stopContainerMatching(parent, name, requirePresent, func(ctx context.Context, container containerInfo) error {
		return launcher.verifyLeaseContainer(ctx, container, lease)
	})
}

func (launcher *dockerLauncher) stopContainerMatching(parent context.Context, name string, requirePresent bool, verify func(context.Context, containerInfo) error) error {
	ctx, cancel := stopContext(parent, launcher.config.Docker.StopTimeout)
	defer cancel()
	if err := launcher.verifyLocalDaemon(ctx); err != nil {
		return err
	}
	container, err := launcher.findContainer(ctx, name)
	if err != nil {
		return err
	}
	if container == nil {
		if requirePresent {
			// An already-issued create can materialize after the CLI transport
			// fails. Absence is therefore not proof of cleanup; keep the exact
			// activation fenced until it appears and can be removed.
			return ErrLifecycleUnknown
		}
		return nil
	}
	if err := verify(ctx, *container); err != nil {
		return err
	}
	switch container.state {
	case "running":
		seconds := int64(math.Ceil(launcher.config.Docker.StopTimeout.Seconds()))
		if _, err := launcher.run(ctx, "container", "stop", "--time", strconv.FormatInt(seconds, 10), container.id); err != nil {
			if ctx.Err() == nil {
				return fmt.Errorf("stop managed Docker container: %w", err)
			}
		}
	case "created", "exited", "dead", "restarting", "paused":
	default:
		return fmt.Errorf("managed Docker container is in an unsupported lifecycle state")
	}
	removeCtx := ctx
	removeCancel := func() {}
	if ctx.Err() != nil {
		removeCtx, removeCancel = context.WithTimeout(context.Background(), 10*time.Second)
	}
	defer removeCancel()
	if _, err := launcher.run(removeCtx, "container", "rm", "--force", "--volumes", container.id); err != nil {
		return fmt.Errorf("remove managed Docker container: %w", err)
	}
	return nil
}

func failedDockerStart(instance *dockerInstance, cause error) (runtimeInstance, error) {
	if !instance.createdHere {
		return instance, cause
	}
	if cleanupErr := instance.cleanup(); cleanupErr != nil {
		return instance, fmt.Errorf("%w; cleanup is uncertain: %v", cause, cleanupErr)
	}
	return nil, cause
}

func (instance *dockerInstance) cleanup() error {
	if err := instance.launcher.cleanupContainer(instance.name, instance.activation, instance.readinessToken); err != nil {
		return err
	}
	if err := instance.launcher.cleanupDockerInput(instance.launcher.config.Generation); err != nil {
		return err
	}
	return instance.launcher.removeDockerLease(instance.launcher.config.Generation)
}

func (launcher *dockerLauncher) cleanupContainer(name string, activation managedherder.Activation, readinessToken string) error {
	ctx, cancel := context.WithTimeout(context.Background(), launcher.config.Docker.StopTimeout+10*time.Second)
	defer cancel()
	return launcher.stopContainer(ctx, name, activation, readinessToken, false)
}

var _ launcher = (*dockerLauncher)(nil)
var _ runtimeInstance = (*dockerInstance)(nil)
var _ healthRuntime = (*dockerInstance)(nil)
var _ routedRuntime = (*dockerInstance)(nil)
