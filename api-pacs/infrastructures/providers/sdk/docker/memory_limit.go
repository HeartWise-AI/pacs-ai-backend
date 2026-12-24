package docker

import (
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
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
// container another one, higher or lower.
func (d *DockerSDK) candidateMemoryLimit(active container.InspectResponse) (int64, string) {
	configured := d.modelMemoryLimit()
	if active.HostConfig == nil || active.HostConfig.Memory <= 0 {
		return configured, strconv.FormatInt(configured, 10)
	}
	current, label := active.HostConfig.Memory, ""
	if active.Config != nil {
		label = active.Config.Labels[memoryLimitLabel]
	}
	if label == strconv.FormatInt(current, 10) || (label == "" && current == formerModelMemoryLimit) {
		return configured, strconv.FormatInt(configured, 10)
	}
	if current != configured {
		log.Printf("[docker] %s keeps the memory limit an operator set: %.1f GiB (configured: %d GiB)",
			strings.TrimPrefix(active.Name, "/"), float64(current)/(1<<30), configured>>30)
	}
	return current, operatorMemoryLimit
}
