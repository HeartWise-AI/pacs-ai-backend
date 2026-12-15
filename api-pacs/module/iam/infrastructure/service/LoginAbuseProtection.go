package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	redisTypes "api-pacs/infrastructures/database/redis/types"
	apiError "api-pacs/internal/errors"
	serviceTypes "api-pacs/module/iam/infrastructure/service/types"
)

const (
	defaultLoginFailureWindow            = 10 * time.Minute
	defaultLoginAccountChallengeFailures = 3
	defaultLoginIPChallengeFailures      = 5
	defaultLoginIPMaxFailures            = 30
	defaultLoginTenantChallengeFailures  = 50
	defaultLoginTenantMaxFailures        = 500

	// minimumLoginCooldown is the shortest wait a cooldown answer advertises.
	minimumLoginCooldown = 30 * time.Second
)

// loginCooldownSteps are the waits imposed in cooldown mode once a scope reaches
// its challenge threshold: the first failure at the threshold waits 30 seconds,
// the next one 1 minute, and every later one 2 minutes. Each wait starts at the
// failure that caused it, so a user who mistypes a password is not kept out for
// the whole failure window. Attempts denied during a wait do not escalate it.
var loginCooldownSteps = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

// loginCooldownStep returns the wait for the given cooldown level (1-based).
func loginCooldownStep(level int64) time.Duration {
	if level < 1 {
		level = 1
	}
	if level > int64(len(loginCooldownSteps)) {
		level = int64(len(loginCooldownSteps))
	}
	return loginCooldownSteps[level-1]
}

// LoginChallengeMode selects what the gateway does when the adaptive policy
// would ask for a human-verification challenge.
type LoginChallengeMode string

const (
	// LoginChallengeModeTurnstile requires a Cloudflare Turnstile token.
	LoginChallengeModeTurnstile LoginChallengeMode = "turnstile"
	// LoginChallengeModeCooldown answers with a temporary rate limit (429 and
	// Retry-After) until the counter that triggered the challenge expires. It is
	// meant for deployments where Turnstile cannot work (internal hostnames,
	// workstations that cannot reach challenges.cloudflare.com).
	LoginChallengeModeCooldown LoginChallengeMode = "cooldown"
)

var loginChallengeModeLogOnce sync.Once

// LoginChallengeModeFromEnvironment resolves LOGIN_CHALLENGE_MODE and logs the
// effective mode once per process.
func LoginChallengeModeFromEnvironment() LoginChallengeMode {
	mode, source := resolveLoginChallengeMode(os.Getenv)
	loginChallengeModeLogOnce.Do(func() {
		log.Printf("[security] event=login_challenge_mode mode=%s source=%s", mode, source)
	})
	return mode
}

// resolveLoginChallengeMode returns the explicit LOGIN_CHALLENGE_MODE when it is
// valid; otherwise Turnstile when both its server secret and allowed hostnames
// are configured, and cooldown when they are not.
func resolveLoginChallengeMode(getenv func(string) string) (LoginChallengeMode, string) {
	switch LoginChallengeMode(strings.ToLower(strings.TrimSpace(getenv("LOGIN_CHALLENGE_MODE")))) {
	case LoginChallengeModeTurnstile:
		return LoginChallengeModeTurnstile, "setting"
	case LoginChallengeModeCooldown:
		return LoginChallengeModeCooldown, "setting"
	case "":
	default:
		log.Printf("[security] event=login_abuse_protection_config_invalid setting=LOGIN_CHALLENGE_MODE")
	}
	turnstileConfigured := strings.TrimSpace(getenv("CLOUDFLARE_SECRET_KEY")) != "" &&
		len(LoginTurnstileAllowedHostnamesFromEnvironment(getenv("LOGIN_TURNSTILE_ALLOWED_HOSTNAMES"))) > 0
	if turnstileConfigured {
		return LoginChallengeModeTurnstile, "default"
	}
	return LoginChallengeModeCooldown, "default"
}

type LoginAbuseProtectionConfig struct {
	Enabled                  bool
	Window                   time.Duration
	AccountChallengeFailures int64
	IPChallengeFailures      int64
	IPMaxFailures            int64
	TenantChallengeFailures  int64
	TenantMaxFailures        int64
}

type RedisLoginAbuseProtection struct {
	RedisDBHandlerInterface redisTypes.RedisDBHandlerInterface
	Config                  LoginAbuseProtectionConfig
}

type loginFailureScope struct {
	Name               string
	Value              string
	ChallengeThreshold int64
	MaximumFailures    int64
}

func LoginAbuseProtectionConfigFromEnvironment() LoginAbuseProtectionConfig {
	config := LoginAbuseProtectionConfig{
		Enabled: loginProtectionEnabledFromEnvironment(),
		Window:  loginFailureWindowFromEnvironment(),
		AccountChallengeFailures: positiveLoginEnvironmentInteger(
			"LOGIN_ACCOUNT_CHALLENGE_FAILURES",
			defaultLoginAccountChallengeFailures,
		),
		IPChallengeFailures: positiveLoginEnvironmentInteger(
			"LOGIN_IP_CHALLENGE_FAILURES",
			defaultLoginIPChallengeFailures,
		),
		IPMaxFailures: positiveLoginEnvironmentInteger(
			"LOGIN_IP_MAX_FAILURES",
			defaultLoginIPMaxFailures,
		),
		TenantChallengeFailures: positiveLoginEnvironmentInteger(
			"LOGIN_TENANT_CHALLENGE_FAILURES",
			defaultLoginTenantChallengeFailures,
		),
		TenantMaxFailures: positiveLoginEnvironmentInteger(
			"LOGIN_TENANT_MAX_FAILURES",
			defaultLoginTenantMaxFailures,
		),
	}
	if config.IPChallengeFailures > config.IPMaxFailures {
		log.Printf("[security] event=login_abuse_protection_config_invalid settings=LOGIN_IP_CHALLENGE_FAILURES,LOGIN_IP_MAX_FAILURES")
		config.IPChallengeFailures = defaultLoginIPChallengeFailures
		config.IPMaxFailures = defaultLoginIPMaxFailures
	}
	if config.TenantChallengeFailures > config.TenantMaxFailures {
		log.Printf("[security] event=login_abuse_protection_config_invalid settings=LOGIN_TENANT_CHALLENGE_FAILURES,LOGIN_TENANT_MAX_FAILURES")
		config.TenantChallengeFailures = defaultLoginTenantChallengeFailures
		config.TenantMaxFailures = defaultLoginTenantMaxFailures
	}
	if !config.Enabled {
		log.Printf("[security] event=login_abuse_protection_disabled")
	}
	return config
}

func loginFailureWindowFromEnvironment() time.Duration {
	seconds := positiveLoginEnvironmentInteger(
		"LOGIN_FAILURE_WINDOW_SECONDS",
		int64(defaultLoginFailureWindow/time.Second),
	)
	const maximumDurationSeconds = int64((1<<63 - 1) / time.Second)
	if seconds > maximumDurationSeconds {
		log.Printf("[security] event=login_abuse_protection_config_invalid setting=LOGIN_FAILURE_WINDOW_SECONDS")
		return defaultLoginFailureWindow
	}
	return time.Duration(seconds) * time.Second
}

func loginProtectionEnabledFromEnvironment() bool {
	value := strings.TrimSpace(os.Getenv("LOGIN_ABUSE_PROTECTION_ENABLED"))
	if value == "" {
		return true
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		log.Printf("[security] event=login_abuse_protection_config_invalid setting=LOGIN_ABUSE_PROTECTION_ENABLED")
		return true
	}
	return enabled
}

func positiveLoginEnvironmentInteger(name string, fallback int64) int64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		log.Printf("[security] event=login_abuse_protection_config_invalid setting=%s", name)
		return fallback
	}
	return parsed
}

func (protection *RedisLoginAbuseProtection) EvaluateLoginAttempt(
	ctx context.Context,
	data serviceTypes.LoginAbuseSignals,
) (serviceTypes.LoginProtectionDecision, error) {
	if err := ctx.Err(); err != nil {
		return serviceTypes.LoginProtectionDecision{}, err
	}
	config := protection.resolvedConfig()
	if !config.Enabled {
		return serviceTypes.LoginProtectionDecision{}, nil
	}
	if protection.RedisDBHandlerInterface == nil {
		return serviceTypes.LoginProtectionDecision{}, fmt.Errorf("%s: login protection is not configured", apiError.LoginProtectionUnavailable)
	}

	decision := serviceTypes.LoginProtectionDecision{}
	for _, scope := range loginFailureScopes(config, data) {
		count, ttl, err := protection.RedisDBHandlerInterface.GetCounterWithExpiry(
			loginFailureKey(scope.Name, data.TenantID, scope.Value),
		)
		if err != nil {
			log.Printf("[security] event=login_protection_unavailable operation=evaluate scope=%s", scope.Name)
			return serviceTypes.LoginProtectionDecision{}, fmt.Errorf("%s: %w", apiError.LoginProtectionUnavailable, err)
		}
		applyLoginFailureScope(&decision, scope, count, ttl, config.Window)
		if count >= scope.ChallengeThreshold {
			if err := protection.applyActiveCooldown(&decision, scope, data.TenantID); err != nil {
				log.Printf("[security] event=login_protection_unavailable operation=evaluate scope=%s", scope.Name)
				return serviceTypes.LoginProtectionDecision{}, fmt.Errorf("%s: %w", apiError.LoginProtectionUnavailable, err)
			}
		}
	}
	return decision, nil
}

func (protection *RedisLoginAbuseProtection) RecordLoginFailure(
	ctx context.Context,
	data serviceTypes.LoginAbuseSignals,
) (serviceTypes.LoginProtectionDecision, error) {
	if err := ctx.Err(); err != nil {
		return serviceTypes.LoginProtectionDecision{}, err
	}
	config := protection.resolvedConfig()
	if !config.Enabled {
		return serviceTypes.LoginProtectionDecision{}, nil
	}
	if protection.RedisDBHandlerInterface == nil {
		return serviceTypes.LoginProtectionDecision{}, fmt.Errorf("%s: login protection is not configured", apiError.LoginProtectionUnavailable)
	}

	decision := serviceTypes.LoginProtectionDecision{}
	for _, scope := range loginFailureScopes(config, data) {
		count, ttl, err := protection.RedisDBHandlerInterface.IncrementWithExpiry(
			loginFailureKey(scope.Name, data.TenantID, scope.Value),
			config.Window,
		)
		if err != nil {
			log.Printf("[security] event=login_protection_unavailable operation=record scope=%s", scope.Name)
			return serviceTypes.LoginProtectionDecision{}, fmt.Errorf("%s: %w", apiError.LoginProtectionUnavailable, err)
		}
		applyLoginFailureScope(&decision, scope, count, ttl, config.Window)
		if count >= scope.ChallengeThreshold {
			if err := protection.startCooldown(&decision, scope, data.TenantID, config.Window); err != nil {
				log.Printf("[security] event=login_protection_unavailable operation=record scope=%s", scope.Name)
				return serviceTypes.LoginProtectionDecision{}, fmt.Errorf("%s: %w", apiError.LoginProtectionUnavailable, err)
			}
		}
	}
	return decision, nil
}

// applyActiveCooldown raises decision.ChallengeRetryAfter to the remaining wait
// of the scope's active cooldown, if any.
func (protection *RedisLoginAbuseProtection) applyActiveCooldown(
	decision *serviceTypes.LoginProtectionDecision,
	scope loginFailureScope,
	tenantID string,
) error {
	_, ttl, err := protection.RedisDBHandlerInterface.GetCounterWithExpiry(loginCooldownKey(scope.Name, tenantID, scope.Value))
	if err != nil {
		return err
	}
	if ttl > decision.ChallengeRetryAfter {
		decision.ChallengeRetryAfter = ttl
	}
	return nil
}

// startCooldown begins the next escalation step for a scope at or above its
// challenge threshold, unless a cooldown is already running (an attempt denied
// during a wait keeps the current wait), and reports the wait in the decision.
func (protection *RedisLoginAbuseProtection) startCooldown(
	decision *serviceTypes.LoginProtectionDecision,
	scope loginFailureScope,
	tenantID string,
	window time.Duration,
) error {
	cooldownKey := loginCooldownKey(scope.Name, tenantID, scope.Value)
	_, ttl, err := protection.RedisDBHandlerInterface.GetCounterWithExpiry(cooldownKey)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		level, _, err := protection.RedisDBHandlerInterface.IncrementWithExpiry(
			loginCooldownLevelKey(scope.Name, tenantID, scope.Value),
			window,
		)
		if err != nil {
			return err
		}
		ttl = loginCooldownStep(level)
		if err := protection.RedisDBHandlerInterface.Set(cooldownKey, level, ttl); err != nil {
			return err
		}
	}
	if ttl > decision.ChallengeRetryAfter {
		decision.ChallengeRetryAfter = ttl
	}
	return nil
}

func (protection *RedisLoginAbuseProtection) ResetAccountFailures(
	ctx context.Context,
	data serviceTypes.LoginAbuseSignals,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	config := protection.resolvedConfig()
	if !config.Enabled {
		return nil
	}
	if protection.RedisDBHandlerInterface == nil {
		return fmt.Errorf("%s: login protection is not configured", apiError.LoginProtectionUnavailable)
	}
	email := normalizedLoginEmail(data.Email)
	for _, key := range []string{
		loginFailureKey("account", data.TenantID, email),
		loginCooldownKey("account", data.TenantID, email),
		loginCooldownLevelKey("account", data.TenantID, email),
	} {
		if err := protection.RedisDBHandlerInterface.Delete(key); err != nil {
			log.Printf("[security] event=login_protection_unavailable operation=reset scope=account")
			return fmt.Errorf("%s: %w", apiError.LoginProtectionUnavailable, err)
		}
	}
	return nil
}

func (protection *RedisLoginAbuseProtection) resolvedConfig() LoginAbuseProtectionConfig {
	config := protection.Config
	if config.Window <= 0 || config.AccountChallengeFailures <= 0 || config.IPChallengeFailures <= 0 ||
		config.IPMaxFailures <= 0 || config.TenantChallengeFailures <= 0 || config.TenantMaxFailures <= 0 {
		return LoginAbuseProtectionConfigFromEnvironment()
	}
	return config
}

func loginFailureScopes(config LoginAbuseProtectionConfig, data serviceTypes.LoginAbuseSignals) []loginFailureScope {
	return []loginFailureScope{
		{
			Name:               "tenant",
			Value:              strings.TrimSpace(data.TenantID),
			ChallengeThreshold: config.TenantChallengeFailures,
			MaximumFailures:    config.TenantMaxFailures,
		},
		{
			Name:               "account",
			Value:              normalizedLoginEmail(data.Email),
			ChallengeThreshold: config.AccountChallengeFailures,
			MaximumFailures:    0,
		},
		{
			Name:               "ip",
			Value:              strings.TrimSpace(data.ClientIP),
			ChallengeThreshold: config.IPChallengeFailures,
			MaximumFailures:    config.IPMaxFailures,
		},
	}
}

func applyLoginFailureScope(
	decision *serviceTypes.LoginProtectionDecision,
	scope loginFailureScope,
	count int64,
	ttl time.Duration,
	fallbackTTL time.Duration,
) {
	if count >= scope.ChallengeThreshold {
		decision.ChallengeRequired = true
	}
	if scope.MaximumFailures > 0 && count >= scope.MaximumFailures {
		if ttl <= 0 {
			ttl = fallbackTTL
		}
		if ttl > decision.RetryAfter {
			decision.RetryAfter = ttl
		}
	}
}

func loginFailureKey(scope, tenantID, value string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(tenantID) + "\x00" + strings.TrimSpace(value)))
	return "pacs-ai:login-failures:" + scope + ":" + hex.EncodeToString(digest[:])
}

func loginCooldownKey(scope, tenantID, value string) string {
	return strings.Replace(loginFailureKey(scope, tenantID, value), ":login-failures:", ":login-cooldown:", 1)
}

func loginCooldownLevelKey(scope, tenantID, value string) string {
	return strings.Replace(loginFailureKey(scope, tenantID, value), ":login-failures:", ":login-cooldown-level:", 1)
}

func normalizedLoginEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}
