package service

import (
	"net"
	"strings"
	"time"
)

const (
	leadWriteWindow          = 10 * time.Minute
	leadWritesPerEmail       = 5
	leadWritesPerClient      = 10
	leadWriteCounterSweepLen = 4096
)

type leadWriteCounter struct {
	count   int
	resetAt time.Time
}

type leadWriteScope struct {
	key   string
	limit int
}

// reserveLeadWrite counts one Mailchimp write against the address and the
// client, shared by the newsletter and contact-form routes. It returns how long
// to wait when either has reached its limit; refused attempts are not counted.
func (service *LeadCommandService) reserveLeadWrite(now time.Time, email, clientIP string) time.Duration {
	scopes := []leadWriteScope{
		{key: "email:" + strings.ToLower(strings.TrimSpace(email)), limit: leadWritesPerEmail},
		{key: "client:" + leadClientKey(clientIP), limit: leadWritesPerClient},
	}

	service.mu.Lock()
	defer service.mu.Unlock()

	if service.writeCounters == nil {
		service.writeCounters = map[string]leadWriteCounter{}
	}
	// Only expired counters are dropped: clearing live ones would let a caller
	// reset every limit by filling the map.
	if len(service.writeCounters) >= leadWriteCounterSweepLen {
		for key, counter := range service.writeCounters {
			if !now.Before(counter.resetAt) {
				delete(service.writeCounters, key)
			}
		}
	}

	var retryAfter time.Duration
	for _, scope := range scopes {
		counter, ok := service.writeCounters[scope.key]
		if ok && now.Before(counter.resetAt) && counter.count >= scope.limit {
			if wait := counter.resetAt.Sub(now); wait > retryAfter {
				retryAfter = wait
			}
		}
	}
	if retryAfter > 0 {
		return retryAfter
	}

	for _, scope := range scopes {
		counter, ok := service.writeCounters[scope.key]
		if !ok || !now.Before(counter.resetAt) {
			counter = leadWriteCounter{resetAt: now.Add(leadWriteWindow)}
		}
		counter.count++
		service.writeCounters[scope.key] = counter
	}

	return 0
}

// leadClientKey counts an IPv6 client by its /64, which a single host
// usually controls in full.
func leadClientKey(clientIP string) string {
	ip := net.ParseIP(clientIP)
	if ip == nil {
		return clientIP
	}
	if ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return ip.String()
}
