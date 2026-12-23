package docker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"

	"api-pacs/infrastructures/providers/sdk/docker/types"
)

const (
	dockerHubDomain        = "docker.io"
	dockerHubServerAddress = "https://index.docker.io/v1/"

	// modelContainerMemoryLimit caps a model container's host memory, so one
	// request cannot exhaust the host and the other services on it. Docker
	// applies no cgroup limit when Memory is 0.
	modelContainerMemoryLimit int64 = 16 << 30
)

// ModelControlTokenEnv holds the credential a model's lifecycle routes require.
// Every container gets its own value, so a model on the shared network that
// reads its own environment still cannot drive another model's lifecycle.
const ModelControlTokenEnv = "PACS_AI_MODEL_CONTROL_TOKEN"

func withModelControlToken(envs []string) []string {
	kept := make([]string, 0, len(envs)+1)
	for _, env := range envs {
		if env != ModelControlTokenEnv && !strings.HasPrefix(env, ModelControlTokenEnv+"=") {
			kept = append(kept, env)
		}
	}
	return append(kept, ModelControlTokenEnv+"="+rand.Text())
}

// ModelControlToken returns the lifecycle credential of the named container. It
// is empty for a container created before credentials were issued.
func (d *DockerSDK) ModelControlToken(ctx context.Context, containerName string) (string, error) {
	inspected, err := d.Client.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	if inspected.Container.Config == nil {
		return "", nil
	}
	for _, env := range inspected.Container.Config.Env {
		if token, ok := strings.CutPrefix(env, ModelControlTokenEnv+"="); ok {
			return token, nil
		}
	}
	return "", nil
}

var shortContainerID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ModelAddress returns the address of the container with exactly this name or
// verified short ID on the model network, where it serves HTTP on port 80.
// Short IDs let pinned deployment reads survive a container rename without
// allowing an arbitrary Docker reference to retarget the request.
func (d *DockerSDK) ModelAddress(ctx context.Context, containerReference string) (netip.AddrPort, error) {
	inspected, err := d.Client.ContainerInspect(ctx, containerReference, client.ContainerInspectOptions{})
	if err != nil {
		return netip.AddrPort{}, err
	}
	exactName := inspected.Container.Name == "/"+containerReference
	verifiedShortID := shortContainerID.MatchString(containerReference) &&
		strings.HasPrefix(inspected.Container.ID, containerReference)
	if !exactName && !verifiedShortID {
		return netip.AddrPort{}, fmt.Errorf("no container matches verified reference %q", containerReference)
	}
	address, ok := d.modelNetworkAddress(inspected.Container)
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("container %q has no address on network %q", containerReference, d.Network)
	}
	return address, nil
}

func (d *DockerSDK) modelNetworkAddress(inspected container.InspectResponse) (netip.AddrPort, bool) {
	if d.Network == "" || inspected.NetworkSettings == nil {
		return netip.AddrPort{}, false
	}
	endpoint := inspected.NetworkSettings.Networks[d.Network]
	if endpoint == nil || !endpoint.IPAddress.IsValid() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(endpoint.IPAddress, 80), true
}

// DockerSDK docker sdk
type DockerSDK struct {
	Client         *client.Client
	AuthStr        string
	Network        string
	GPUDefaultUUID string
	GPUAssignments map[string]string
}

// NewClient creates a new docker client instance
func NewClient(config types.Config) (*DockerSDK, error) {
	client, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation(), client.WithHTTPResponseHook(recordStartStatus))
	if err != nil {
		return nil, err
	}

	assignments, err := parseGPUAssignments(config.GPUDefaultUUID, config.GPUAssignmentsJSON)
	if err != nil {
		return nil, err
	}
	// docker registry credentials
	authConfig := registry.AuthConfig{
		Username:      config.Username,
		Password:      config.Password,
		ServerAddress: dockerHubServerAddress,
	}
	encodedJSON, err := json.Marshal(authConfig)
	if err != nil {
		log.Println("[docker] error:", err)
		return nil, err
	}
	authStr := base64.URLEncoding.EncodeToString(encodedJSON)

	return &DockerSDK{
		Client:         client,
		AuthStr:        authStr,
		Network:        config.Network,
		GPUDefaultUUID: config.GPUDefaultUUID,
		GPUAssignments: assignments,
	}, nil
}

// CreateContainer creates a new container
func (d *DockerSDK) CreateContainer(ctx context.Context, config types.CreateContainer) (string, error) {
	gpuUUID := d.gpuForContainer(config.Name)
	// define container config
	containerConfig := &container.Config{
		Image:  config.Image,
		Env:    withModelControlToken(config.Envs),
		Labels: map[string]string{gpuPlacementNameLabel: config.Name},
		ExposedPorts: network.PortSet{
			network.MustParsePort("80/tcp"): struct{}{}, // expose port 80 (nginx)
		},
	}

	// define host config
	hostConfig := &container.HostConfig{
		ShmSize: 2 * 1024 * 1024 * 1024, // 2GB in bytes
	}
	hostConfig.Memory = modelContainerMemoryLimit
	// Swap is capped at the same value so the limit cannot spill into swap.
	hostConfig.MemorySwap = modelContainerMemoryLimit

	// try to use NVIDIA runtime if available
	isNvidiaSupported, err := d.checkNvidiaRuntime(ctx)
	if err != nil {
		return "", err
	}

	if gpuUUID != "" && !isNvidiaSupported {
		return "", fmt.Errorf("configured GPU placement requires NVIDIA runtime")
	}
	if isNvidiaSupported {
		hostConfig.Runtime = "nvidia"
		hostConfig.DeviceRequests = gpuDeviceRequests(gpuUUID)

	} else {
		log.Println("[docker] NVIDIA runtime not available")
	}

	// define network config
	networkConfig := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			d.Network: {}, // external network
		},
	}

	// override with DNS settings to block internet access
	hostConfig.DNS = []netip.Addr{netip.IPv4Unspecified()} // invalid DNS to prevent resolution
	hostConfig.DNSSearch = []string{""}                    // empty DNS search

	// create container
	resp, err := d.Client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: containerConfig, HostConfig: hostConfig, NetworkingConfig: networkConfig, Name: config.Name})
	if err != nil {
		log.Println("[docker] error:", err)
		return "", err
	}

	return resp.ID, nil
}

// CreateCandidateContainer stages a uniquely named container beside the active
// deployment. It preserves runtime requirements while removing settings that
// could claim the active container's identity or host ports.
func (d *DockerSDK) CreateCandidateContainer(ctx context.Context, config types.CreateCandidateContainer) (string, error) {
	config.Name = strings.TrimSpace(config.Name)
	if config.GPUUUID != "" && !gpuUUIDPattern.MatchString(config.GPUUUID) {
		return "", fmt.Errorf("candidate GPU must be a physical UUID")
	}
	config.Image = strings.TrimSpace(config.Image)
	config.ActiveContainerID = strings.TrimSpace(config.ActiveContainerID)
	if config.Name == "" || config.Image == "" || config.ActiveContainerID == "" {
		return "", fmt.Errorf("candidate name, image, and active container ID are required")
	}

	inspected, err := d.Client.ContainerInspect(ctx, config.ActiveContainerID, client.ContainerInspectOptions{})
	if err != nil {
		log.Println("[docker] error:", err)
		return "", err
	}
	active := inspected.Container
	if active.Config == nil || active.HostConfig == nil {
		return "", fmt.Errorf("active container inspection is incomplete")
	}
	if strings.TrimPrefix(active.Name, "/") == config.Name {
		return "", fmt.Errorf("candidate container name must differ from the active container name")
	}

	if config.KeepActiveConfiguration {
		if expected := strings.TrimSpace(config.ExpectedImageID); expected != "" && active.Image != expected {
			return "", fmt.Errorf("active container no longer runs the expected image")
		}
		if dropped := len(active.HostConfig.PortBindings); dropped > 0 {
			log.Printf("[docker] candidate %s does not keep %d published host port(s) of %s: the active container still holds them", config.Name, dropped, strings.TrimPrefix(active.Name, "/"))
		}
	}

	containerConfig, hostConfig, networkConfig := d.candidateContainerConfigs(config, active)
	response, err := d.Client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: containerConfig, HostConfig: hostConfig, NetworkingConfig: networkConfig, Name: config.Name})
	if err != nil {
		log.Println("[docker] error:", err)
		return "", err
	}

	return response.ID, nil
}

func (d *DockerSDK) candidateContainerConfigs(
	config types.CreateCandidateContainer,
	active container.InspectResponse,
) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	containerConfig := &container.Config{
		Image: config.Image,
		Env:   append([]string(nil), config.Envs...),
	}
	keep := config.KeepActiveConfiguration && active.Config != nil
	if keep {
		// A move keeps the container as it runs: same environment, labels,
		// command and entrypoint. Only the image field is set by the caller,
		// and it names the very image the active container uses.
		copied := *active.Config
		copied.Image = config.Image
		copied.Env = append([]string(nil), active.Config.Env...)
		copied.Cmd = append([]string(nil), active.Config.Cmd...)
		copied.Entrypoint = append([]string(nil), active.Config.Entrypoint...)
		copied.Labels = make(map[string]string, len(active.Config.Labels)+1)
		for key, value := range active.Config.Labels {
			copied.Labels[key] = value
		}
		copied.Volumes = make(map[string]struct{}, len(active.Config.Volumes))
		for volume := range active.Config.Volumes {
			copied.Volumes[volume] = struct{}{}
		}
		// Docker names a container's host after its own ID unless told otherwise.
		if active.ID != "" && len(copied.Hostname) >= 12 && strings.HasPrefix(active.ID, copied.Hostname) {
			copied.Hostname = ""
		}
		containerConfig = &copied
	}
	containerConfig.Env = withModelControlToken(containerConfig.Env)
	if active.Config != nil {
		containerConfig.ExposedPorts = clonePortSet(active.Config.ExposedPorts)
	}

	hostConfig := &container.HostConfig{}
	if active.HostConfig != nil {
		copied := *active.HostConfig
		copied.Binds = append([]string(nil), active.HostConfig.Binds...)
		copied.Mounts = append([]mount.Mount(nil), active.HostConfig.Mounts...)
		copied.DeviceRequests = append([]container.DeviceRequest(nil), active.HostConfig.DeviceRequests...)
		copied.DNS = append([]netip.Addr(nil), active.HostConfig.DNS...)
		copied.DNSSearch = append([]string(nil), active.HostConfig.DNSSearch...)
		copied.DNSOptions = append([]string(nil), active.HostConfig.DNSOptions...)

		// A candidate shares runtime requirements, but not the active
		// deployment's externally visible identity. It keeps the restart
		// policy: it replaces the active container, and with "no" the model
		// stays down after a host reboot. Docker applies the policy only to a
		// container that was started and not stopped by an operator.
		copied.PortBindings = nil
		copied.PublishAllPorts = false
		copied.Links = nil
		copied.AutoRemove = false
		copied.ContainerIDFile = ""
		hostConfig = &copied
	}
	// Containers created before the limit existed run without one; a candidate
	// replacing them must not inherit that.
	if hostConfig.Memory <= 0 || hostConfig.Memory > modelContainerMemoryLimit {
		hostConfig.Memory = modelContainerMemoryLimit
	}
	hostConfig.MemorySwap = hostConfig.Memory

	// Apply the registration's stable placement policy across repeated upgrades.
	// With no configured policy, preserve its existing devices.
	activeName := strings.TrimPrefix(active.Name, "/")
	if active.Config != nil && active.Config.Labels[gpuPlacementNameLabel] != "" {
		activeName = active.Config.Labels[gpuPlacementNameLabel]
	}
	if !keep {
		containerConfig.Labels = map[string]string{}
	}
	containerConfig.Labels[gpuPlacementNameLabel] = activeName
	uuid := config.GPUUUID
	if uuid == "" {
		uuid = d.gpuForContainer(activeName)
	}
	if uuid != "" {
		hostConfig.Runtime = "nvidia"
		hostConfig.DeviceRequests = gpuDeviceRequests(uuid)
	}

	networkConfig := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
	if active.NetworkSettings != nil {
		for networkName, endpoint := range active.NetworkSettings.Networks {
			settings := &network.EndpointSettings{}
			if keep && endpoint != nil {
				settings.Aliases = extraNetworkAliases(active, endpoint.Aliases)
			}
			networkConfig.EndpointsConfig[networkName] = settings
		}
	}
	if len(networkConfig.EndpointsConfig) == 0 && strings.TrimSpace(d.Network) != "" {
		networkConfig.EndpointsConfig[d.Network] = &network.EndpointSettings{}
	}

	return containerConfig, hostConfig, networkConfig
}

// extraNetworkAliases returns the aliases an operator gave the active
// container. Its name and ID are left out: Docker resolves those to the active
// container, which keeps running beside the candidate, and a candidate that
// answered to them would receive requests meant for the other one.
func extraNetworkAliases(active container.InspectResponse, aliases []string) []string {
	name, id := strings.TrimPrefix(active.Name, "/"), active.ID
	var kept []string
	for _, alias := range aliases {
		if alias == "" || alias == name || (len(alias) >= 12 && strings.HasPrefix(id, alias)) {
			continue
		}
		kept = append(kept, alias)
	}
	return kept
}

func clonePortSet(source network.PortSet) network.PortSet {
	if source == nil {
		return nil
	}
	cloned := make(network.PortSet, len(source))
	for port := range source {
		cloned[port] = struct{}{}
	}
	return cloned
}

var containerNameReferencePattern = regexp.MustCompile(`^/?[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var containerIDReferencePattern = regexp.MustCompile(`^[a-fA-F0-9]{12,64}$`)

// GetContainerInfo gets the container info
func (d *DockerSDK) GetContainerInfo(ctx context.Context, containerID string) (types.GetContainerInfoResult, error) {

	// inspect the container for basic info
	inspected, err := d.Client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	// URL parsers lowercase hostnames, whereas Docker container names are case
	// sensitive. Resolve only an unambiguous name after an exact lookup misses;
	// callers still authorize the inspected canonical container ID.
	if cerrdefs.IsNotFound(err) && containerNameReferencePattern.MatchString(containerID) && !containerIDReferencePattern.MatchString(containerID) {
		originalErr := err
		listed, listErr := d.Client.ContainerList(ctx, client.ContainerListOptions{All: true})
		if listErr != nil {
			return types.GetContainerInfoResult{}, listErr
		}
		matches := make(map[string]struct{})
		for _, candidate := range listed.Items {
			for _, name := range candidate.Names {
				if strings.EqualFold(strings.TrimPrefix(name, "/"), strings.TrimPrefix(containerID, "/")) {
					matches[candidate.ID] = struct{}{}
				}
			}
		}
		if len(matches) > 1 {
			return types.GetContainerInfoResult{}, fmt.Errorf("ambiguous case-insensitive Docker container name %q", containerID)
		}
		err = originalErr
		for canonicalID := range matches {
			inspected, err = d.Client.ContainerInspect(ctx, canonicalID, client.ContainerInspectOptions{})
		}
	}
	if err != nil {
		log.Println("[docker] error:", err)
		return types.GetContainerInfoResult{}, err
	}

	containerJSON := inspected.Container
	if containerJSON.State == nil {
		return types.GetContainerInfoResult{}, fmt.Errorf("container inspection has no state")
	}
	// convert to time
	startedAtTime, err := time.Parse(time.RFC3339Nano, containerJSON.State.StartedAt)
	if err != nil {
		log.Println("[docker] error:", err)
		return types.GetContainerInfoResult{}, err
	}

	finishedAtTime, err := time.Parse(time.RFC3339Nano, containerJSON.State.FinishedAt)
	if err != nil {
		log.Println("[docker] error:", err)
		return types.GetContainerInfoResult{}, err
	}

	placementName, imageReference := "", ""
	if containerJSON.Config != nil {
		placementName = containerJSON.Config.Labels[gpuPlacementNameLabel]
		imageReference = containerJSON.Config.Image
	}
	address, _ := d.modelNetworkAddress(containerJSON)
	return types.GetContainerInfoResult{
		Address:        address,
		PlacementName:  placementName,
		GPUUUID:        singleGPUUUID(containerJSON.HostConfig),
		ID:             containerJSON.ID,
		ImageID:        containerJSON.Image,
		ImageReference: imageReference,
		Name:           containerJSON.Name,
		Lifecycle:      types.LifecycleFromStatus(types.Status(containerJSON.State.Status)),
		StartedAt:      startedAtTime,
		FinishedAt:     finishedAtTime,
	}, nil
}

// PullImage pulls an image from registry
func (d *DockerSDK) PullImage(ctx context.Context, imageName string) error {
	named, err := reference.ParseNormalizedNamed(imageName)
	if err != nil {
		log.Println("[docker] error:", err)
		return err
	}
	// The configured credentials are Docker Hub credentials; the daemon would
	// present them to whichever registry the reference names.
	options := client.ImagePullOptions{}
	if reference.Domain(named) == dockerHubDomain {
		// Older clients sent the familiar name, where "docker.io/evil.example/x"
		// becomes "evil.example/x" and the daemon resolves another registry.
		// The Moby client sends the fully qualified name, but keep refusing a
		// reference whose familiar form leaves Docker Hub.
		familiar, err := reference.ParseNormalizedNamed(reference.FamiliarString(named))
		if err != nil || reference.Domain(familiar) != dockerHubDomain {
			log.Println("[docker] error: image reference leaves Docker Hub in its familiar form")
			return fmt.Errorf("invalid image reference")
		}
		options.RegistryAuth = d.AuthStr
	}
	reader, err := d.Client.ImagePull(ctx, named.String(), options)
	if err != nil {
		log.Println("[docker] error:", err)
		return err
	}
	defer reader.Close()
	// cli.ImagePull is asynchronous.
	// The reader needs to be read completely for the pull operation to complete.
	if err = consumeImagePull(reader); err != nil {
		log.Println("[docker] error:", err)
		return err
	}

	return nil
}

func consumeImagePull(reader io.Reader) error {
	decoder := json.NewDecoder(reader)
	for {
		var message struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := decoder.Decode(&message); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("read image pull response: %w", err)
		}
		if message.ErrorDetail.Message != "" {
			return fmt.Errorf("image pull failed: %s", message.ErrorDetail.Message)
		}
		if message.Error != "" {
			return fmt.Errorf("image pull failed: %s", message.Error)
		}
	}
}

// InspectImage returns the local immutable identity, repository digests, and
// OCI labels used to validate a candidate image.
func (d *DockerSDK) InspectImage(ctx context.Context, imageName string) (types.InspectImageResult, error) {
	inspection, err := d.Client.ImageInspect(ctx, imageName)
	if err != nil {
		log.Println("[docker] error:", err)
		return types.InspectImageResult{}, err
	}

	labels := map[string]string{}
	if inspection.Config != nil {
		for key, value := range inspection.Config.Labels {
			labels[key] = value
		}
	}

	return types.InspectImageResult{
		ID:          inspection.ID,
		RepoDigests: append([]string(nil), inspection.RepoDigests...),
		RepoTags:    append([]string(nil), inspection.RepoTags...),
		Labels:      labels,
	}, nil
}

// RemoveStoppedPredecessor rechecks the exact stop immediately before deletion.
// A concurrent start must cause Docker to reject removal. Keep all volumes.
func (d *DockerSDK) RemoveStoppedPredecessor(ctx context.Context, id, image string, stoppedNS int64) error {
	if len(id) != 64 || !containerIDReferencePattern.MatchString(id) || image == "" || stoppedNS <= 0 {
		return fmt.Errorf("invalid predecessor identity")
	}
	info, err := d.GetContainerInfo(ctx, id)
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.ID != id || info.ImageID != image || info.Lifecycle != types.LifecycleStopped ||
		info.FinishedAt.IsZero() || info.FinishedAt.UnixNano() != stoppedNS {
		return fmt.Errorf("predecessor identity or lifecycle changed")
	}
	_, err = d.Client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// RemoveContainer removes a container
func (d *DockerSDK) RemoveContainer(ctx context.Context, containerID string) error {
	_, err := d.Client.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{
		RemoveVolumes: true,
		Force:         true,
	})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		log.Println("[docker] error:", err)
		return err
	}

	return nil
}

// RestartContainer restarts a container
func (d *DockerSDK) RestartContainer(ctx context.Context, containerID string) error {
	_, err := d.Client.ContainerRestart(ctx, containerID, client.ContainerRestartOptions{})
	if err != nil {
		log.Println("[docker] error:", err)
		return err
	}

	return nil
}

// StartContainer starts a container
func (d *DockerSDK) StartContainer(ctx context.Context, containerID string) error {
	_, err := d.Client.ContainerStart(ctx, containerID, client.ContainerStartOptions{})
	if err != nil {
		log.Println("[docker] error:", err)
		return err
	}

	// TODO: used to run container synchronously (wait)
	// wait for container to start
	// statusCh, errCh := d.Client.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)
	// select {
	// case err := <-errCh:
	// 	if err != nil {
	// 		log.Println("[docker] error:", err)
	// 		return err
	// 	}
	// case <-statusCh:
	// }

	// TODO: ability to check container logs?
	// https://docs.docker.com/reference/api/engine/sdk/examples/#list-and-manage-containers

	return nil
}

// startStatusKey carries the *int that receives the HTTP status of a start.
type startStatusKey struct{}

func recordStartStatus(response *http.Response) {
	if response == nil || response.Request == nil {
		return
	}
	if status, ok := response.Request.Context().Value(startStatusKey{}).(*int); ok {
		*status = response.StatusCode
	}
}

// StartStoppedContainer starts a container and reports whether this call
// started it. Docker answers 204 when it did and 304 when the container already
// ran, which the client library returns as the same success.
func (d *DockerSDK) StartStoppedContainer(ctx context.Context, containerID string) (started bool, err error) {
	status := 0
	if err := d.StartContainer(context.WithValue(ctx, startStatusKey{}, &status), containerID); err != nil {
		return false, err
	}
	return status == http.StatusNoContent, nil
}

// StopContainer stops a container
func (d *DockerSDK) StopContainer(ctx context.Context, containerID string) error {
	_, err := d.Client.ContainerStop(ctx, containerID, client.ContainerStopOptions{})
	if err != nil {
		log.Println("[docker] error:", err)
		return err
	}

	return nil
}

// RenameContainer gives a container another Docker name. Docker refuses a name
// another container holds; on a running container the name it answers to on
// its networks changes with it.
func (d *DockerSDK) RenameContainer(ctx context.Context, containerID, newName string) error {
	containerID, newName = strings.TrimSpace(containerID), strings.TrimPrefix(strings.TrimSpace(newName), "/")
	if containerID == "" || !containerNameReferencePattern.MatchString(newName) || len(newName) < 2 {
		return fmt.Errorf("a container and a valid new container name are required")
	}
	if _, err := d.Client.ContainerRename(ctx, containerID, client.ContainerRenameOptions{NewName: newName}); err != nil {
		log.Println("[docker] error:", err)
		return err
	}

	return nil
}

func (d *DockerSDK) checkNvidiaRuntime(ctx context.Context) (bool, error) {
	info, err := d.Client.Info(ctx, client.InfoOptions{})
	if err != nil {
		log.Println("[docker] error:", err)
		return false, err
	}

	// check if 'nvidia' is in the list of available runtimes
	for runtime := range info.Info.Runtimes {
		if strings.EqualFold(runtime, "nvidia") {
			return true, nil
		}
	}

	return false, nil
}
