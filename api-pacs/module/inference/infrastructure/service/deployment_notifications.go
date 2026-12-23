package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// RunDeploymentNotifications reconciles at startup and after registry changes.
// Delivery is retried until acknowledged. study-service also pulls periodically,
// so a lost notification or either startup order cannot strand a stale cache.
func (service *InferenceCommandService) RunDeploymentNotifications(ctx context.Context, baseURL, token string) {
	service.runDeploymentNotifications(ctx, baseURL, token, 30*time.Second)
}

func (service *InferenceCommandService) runDeploymentNotifications(ctx context.Context, baseURL, token string, interval time.Duration) {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(token) == "" {
		return
	}
	lastRevision := ""
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		registry, err := service.ActiveDeployments(attemptCtx)
		if err != nil {
			log.Print("[deployment-registry] registry reconciliation failed; will retry")
		}
		if err == nil && registry.Revision != lastRevision {
			if revision, err := refreshDeploymentRevision(attemptCtx, baseURL, token); err == nil && revision == registry.Revision {
				lastRevision = registry.Revision
			} else {
				log.Print("[deployment-registry] refresh notification pending; will retry")
			}
		}
		cancel()
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// DeploymentConfirmation is optional for installations without study-service.
// An incomplete integration must not silently allow a managed job to resume.
func (service *InferenceCommandService) DeploymentConfirmation(baseURL, token string) func(context.Context, entity.ActiveDeployment) error {
	baseURL, token = strings.TrimSpace(baseURL), strings.TrimSpace(token)
	if baseURL == "" && token == "" {
		return nil
	}
	return func(ctx context.Context, target entity.ActiveDeployment) error {
		revision, err := refreshDeploymentRevision(ctx, baseURL, token)
		if err != nil {
			return err
		}
		// Read after the pull. The echoed hash must still identify the current
		// registry, and that snapshot must contain the exact prepared artifact.
		registry, err := service.ActiveDeployments(ctx)
		if err != nil || ctx.Err() != nil {
			return errors.New(apiError.InferenceUpgradeUnavailable)
		}
		if revision == registry.Revision && target.State == "READY" {
			for _, model := range registry.Models {
				if model == target {
					return nil
				}
			}
		}
		return errors.New(apiError.InferenceUpgradeConflict)
	}
}

// DiscoveryCheck reports whether study-service refreshes its deployment registry
// on request. A study-service with managed discovery disabled answers 409: it
// routes by its own static configuration, which this API cannot confirm.
func DiscoveryCheck(baseURL, token string) func(context.Context) error {
	baseURL, token = strings.TrimSpace(baseURL), strings.TrimSpace(token)
	if baseURL == "" && token == "" {
		return nil
	}
	return func(ctx context.Context) error {
		_, err := refreshDeploymentRevision(ctx, baseURL, token)
		return err
	}
}

func refreshDeploymentRevision(ctx context.Context, baseURL, token string) (string, error) {
	unavailable := errors.New(apiError.InferenceUpgradeUnavailable)
	if baseURL == "" || token == "" {
		return "", unavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/ingest/deployments/refresh", nil)
	if err != nil {
		return "", unavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(req)
	if err != nil {
		return "", unavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", unavailable
	}
	const limit = 8192
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	var ack struct {
		Revision string `json:"revision"`
	}
	if err != nil || len(body) > limit || json.Unmarshal(body, &ack) != nil || strings.TrimSpace(ack.Revision) == "" {
		return "", unavailable
	}
	return ack.Revision, nil
}
