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
type ModeHistoryStore struct {
	Mode       string // "a5" or "medlog"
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
	mode := strings.ToLower(strings.TrimSpace(store.Mode))
	if store.GateActive != nil {
		active, err := store.GateActive(ctx)
		if err != nil {
			return HistoryPage{}, err
		}
		if active {
			mode = "medlog"
		} else if mode == "" {
			mode = "a5"
		}
	}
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
