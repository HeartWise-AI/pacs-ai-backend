package docker

import (
	"encoding/json"
	"fmt"

	"github.com/moby/moby/api/types/container"
)

// A model container without a memory limit can take the host's RAM, and every
// other container on it, down with a single oversized request.
const defaultModelMemoryLimit int64 = 8 << 30

func parseMemoryLimits(raw string) (map[string]int64, error) {
	limits := map[string]int64{}
	if raw == "" {
		return limits, nil
	}
	mib := map[string]int64{}
	if err := json.Unmarshal([]byte(raw), &mib); err != nil {
		return nil, fmt.Errorf("MODEL_MEMORY_LIMITS_MIB: %w", err)
	}
	for name, value := range mib {
		if name == "" || value <= 0 || value > 1<<30 {
			return nil, fmt.Errorf("MODEL_MEMORY_LIMITS_MIB requires container names mapped to positive MiB limits")
		}
		limits[name] = value << 20
	}
	return limits, nil
}

func (d *DockerSDK) memoryForContainer(name string) int64 {
	if limit := d.MemoryLimits[name]; limit > 0 {
		return limit
	}
	return defaultModelMemoryLimit
}

// setMemoryLimit also caps swap, which Docker otherwise sets to twice the limit.
func setMemoryLimit(host *container.HostConfig, limit int64) {
	host.Memory = limit
	host.MemorySwap = limit
}
