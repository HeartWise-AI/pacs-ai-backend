package docker

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// A model container has a host memory limit, so one request cannot exhaust the
// host and the other services on it. Docker applies none when Memory is 0.
const (
	defaultModelMemoryLimitGiB = 64
	minModelMemoryLimitGiB     = 4
	maxModelMemoryLimitGiB     = 1024

	// formerModelMemoryLimit was the fixed limit before it could be configured,
	// when containers were not labelled with it. Large PCI exams did not fit.
	formerModelMemoryLimit int64 = 16 << 30
)

// memoryLimitLabel tells the limit api-pacs chose (its value in bytes) from one
// an operator set, which a switch keeps. A container whose limit is no longer
// the labelled value was changed by an operator.
const (
	memoryLimitLabel    = "ai.heartwise.pacs.memory-limit"
	operatorMemoryLimit = "operator"
)

func parseModelMemoryLimit(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultModelMemoryLimitGiB << 30, nil
	}
	gib, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || gib < minModelMemoryLimitGiB || gib > maxModelMemoryLimitGiB {
		return 0, fmt.Errorf("MODEL_CONTAINER_MEMORY_LIMIT_GIB must be a whole number of GiB from %d to %d", minModelMemoryLimitGiB, maxModelMemoryLimitGiB)
	}
	return gib << 30, nil
}

func (d *DockerSDK) modelMemoryLimit() int64 {
	if d.ModelMemoryLimit > 0 {
		return d.ModelMemoryLimit
	}
	return defaultModelMemoryLimitGiB << 30
}

func setMemoryLimit(host *container.HostConfig, limit int64) {
	host.Memory = limit
	// Swap is capped at the same value so the limit cannot spill into swap.
	host.MemorySwap = limit
}

// candidateMemoryLimit returns the limit of a container that replaces `active`,
// and its label: the configured limit, unless an operator gave the active
// container another one, higher or lower. A limit equal to the configured one
// is never an operator's, so docker update to that value gives a container
// back to the setting.
func (d *DockerSDK) candidateMemoryLimit(active container.InspectResponse) (int64, string) {
	configured := d.modelMemoryLimit()
	var current int64
	if active.HostConfig != nil {
		current = active.HostConfig.Memory
	}
	label := ""
	if active.Config != nil {
		label = active.Config.Labels[memoryLimitLabel]
	}

	limit, newLabel, rule := configured, strconv.FormatInt(configured, 10), ""
	switch {
	case current <= 0:
		rule = "configured value, the active container has none"
	case current == configured:
		rule = "configured value, same as the active container"
	case label == "" && current == formerModelMemoryLimit:
		rule = "configured value, replaces the former default of 16 GiB"
	case label == strconv.FormatInt(current, 10):
		rule = fmt.Sprintf("configured value, replaces %.1f GiB chosen by api-pacs", inGiB(current))
	default:
		limit, newLabel = current, operatorMemoryLimit
		rule = fmt.Sprintf("kept, set by an operator (configured: %.1f GiB)", inGiB(configured))
	}
	log.Printf("[docker] candidate for %s: memory limit %.1f GiB: %s", strings.TrimPrefix(active.Name, "/"), inGiB(limit), rule)
	return limit, newLabel
}

func inGiB(bytes int64) float64 { return float64(bytes) / (1 << 30) }

// memoryLimitWarning returns why `limit` does not protect a host with this much
// RAM, or nothing. Zero is an unknown amount.
func memoryLimitWarning(limit, hostTotal int64) string {
	if hostTotal <= 0 || limit <= hostTotal/2 {
		return ""
	}
	return fmt.Sprintf("a model container may use %.0f GiB, more than half of the %.0f GiB of this host: one model can take it down. Set MODEL_CONTAINER_MEMORY_LIMIT_GIB to at most %d",
		inGiB(limit), inGiB(hostTotal), hostTotal/2>>30)
}

// checkMemoryLimitAgainstHost only logs: a daemon that does not answer must not
// keep api-pacs from starting.
func (d *DockerSDK) checkMemoryLimitAgainstHost(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := d.Client.Info(ctx, client.InfoOptions{})
	if err != nil {
		log.Printf("[docker] WARNING: cannot compare the memory limit with the RAM of this host: %v", err)
		return
	}
	if warning := memoryLimitWarning(d.modelMemoryLimit(), info.Info.MemTotal); warning != "" {
		log.Printf("[docker] WARNING: %s", warning)
	}
}
