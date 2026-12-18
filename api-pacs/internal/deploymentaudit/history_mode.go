package deploymentaudit

import (
	"context"
	"errors"
	"strings"
)

// HistoryLister is the tenant history contract used by the HTTP controller.
type HistoryLister interface {
	ListByTenant(ctx context.Context, tenantID, cursor string, limit int) (HistoryPage, error)
}

// ErrHistoryUnavailable is returned when the active-mode history store is missing.
var ErrHistoryUnavailable = errors.New("deployment audit history is unavailable")

// ModeHistoryStore serves A5 history before cutover and MedLog history after.
// Authoritative mode is derived from the durable gate when GateActive is set:
// active or rollback_review → MedLog (even if env is reverted to a5); otherwise A5.
// Env Mode alone is only used when no gate callback is wired.
type ModeHistoryStore struct {
	Mode       string // "a5" or "medlog" (fallback without gate)
	A5         HistoryLister
	MedLog     HistoryLister
	GateActive func(context.Context) (bool, error)
}

// ListByTenant routes to the authoritative local store for the active mode.
func (store *ModeHistoryStore) ListByTenant(
	ctx context.Context,
	tenantID, cursor string,
	limit int,
) (HistoryPage, error) {
	if store.GateActive != nil {
		useMedLog, err := store.GateActive(ctx)
		if err != nil {
			return HistoryPage{}, err
		}
		if useMedLog {
			if store.MedLog == nil {
				return HistoryPage{}, ErrHistoryUnavailable
			}
			return store.MedLog.ListByTenant(ctx, tenantID, cursor, limit)
		}
		if store.A5 == nil {
			return HistoryPage{}, ErrHistoryUnavailable
		}
		return store.A5.ListByTenant(ctx, tenantID, cursor, limit)
	}

	mode := strings.ToLower(strings.TrimSpace(store.Mode))
	switch mode {
	case "medlog":
		if store.MedLog == nil {
			return HistoryPage{}, ErrHistoryUnavailable
		}
		return store.MedLog.ListByTenant(ctx, tenantID, cursor, limit)
	default:
		if store.A5 == nil {
			return HistoryPage{}, ErrHistoryUnavailable
		}
		return store.A5.ListByTenant(ctx, tenantID, cursor, limit)
	}
}
