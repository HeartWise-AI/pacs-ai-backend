package dockerinference

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
)

// ModelAddresses resolves a model container name through the Docker engine to
// the container's address on the model network.
type ModelAddresses interface {
	ModelAddress(ctx context.Context, containerName string) (netip.AddrPort, error)
}

var modelContainerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// modelURL addresses the container Docker knows by this name. The name itself
// is never dialed: one that reads as a host or IP address would reach that
// host instead of the container.
func (d *DockerInferenceAPI) modelURL(ctx context.Context, containerName, path string) (string, error) {
	if !modelContainerName.MatchString(containerName) || d.Addresses == nil {
		return "", fmt.Errorf("invalid inference container hostname")
	}
	if _, err := netip.ParseAddr(containerName); err == nil {
		return "", fmt.Errorf("invalid inference container hostname")
	}
	address, err := d.Addresses.ModelAddress(ctx, containerName)
	if err != nil {
		return "", fmt.Errorf("resolve inference container: %w", err)
	}
	if !address.IsValid() {
		return "", fmt.Errorf("inference container has no network address")
	}
	return "http://" + address.String() + path, nil
}
