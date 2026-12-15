# mTLS Client Certificate Tests

This directory contains tests for the mTLS client certificate verification feature on the `:8443` listener.

## Test Scripts

### `test-sed-logic.sh`
Tests the sed replacement logic used in `start.sh` to conditionally add mTLS directives to the nginx config. Runs without Docker.

**What it tests:**
- sed correctly replaces `# MTLS_PLACEHOLDER` with mTLS directives
- sed correctly removes the placeholder line when mTLS is not enabled

**Run:** `./nginx/test-sed-logic.sh`

### `test-mtls-config-generation.sh`
Tests config generation logic from `start.sh` without Docker. Requires `envsubst`.

**What it tests:**
- Config is generated with mTLS directives when `client-ca.crt` exists
- Config is generated without mTLS directives when `client-ca.crt` is absent
- Config is not generated when server cert/key are missing
- Environment variable substitution works correctly

**Run:** `./nginx/test-mtls-config-generation.sh`

### `test-mtls-client-cert.sh`
Full integration test using Docker. Tests both config generation and runtime mTLS enforcement.

**What it tests:**
1. Config generation with `client-ca.crt` present includes verification directives
2. Config generation without `client-ca.crt` has no verification directives
3. `nginx -t` validates config with mTLS
4. `nginx -t` validates config without mTLS
5. mTLS nginx accepts requests with valid client certificate
6. mTLS nginx rejects requests without client certificate (400)
7. mTLS nginx rejects requests with untrusted client certificate (400)
8. nginx without mTLS CA accepts requests without client certificate
9. Startup log indicates mTLS status correctly

**Run:** `./nginx/test-mtls-client-cert.sh`

**Requirements:** Docker

## mTLS Configuration

The `:8443` listener supports optional mTLS client certificate verification.

### Setup

Mount three files in `/etc/nginx/remote-tls` (via `NGINX_REMOTE_TLS_DIR` in docker-compose):

1. **`server.crt`** (required) - Server TLS certificate
2. **`server.key`** (required) - Server TLS private key
3. **`client-ca.crt`** (optional) - Client CA certificate for mTLS verification

### Behavior

- **Without `client-ca.crt`:** The `:8443` listener accepts any TLS connection (no client certificate required). This is the existing behavior.

- **With `client-ca.crt`:** The `:8443` listener requires clients to present a certificate signed by the CA in `client-ca.crt`. Connections without a valid client certificate are rejected with HTTP 400.

### nginx Configuration

When `client-ca.crt` is present, `start.sh` adds these directives to the `:8443` server block:

```nginx
ssl_client_certificate /etc/nginx/remote-tls/client-ca.crt;
ssl_verify_client on;
ssl_verify_depth 2;
```

## Rollout Strategy

Deployments can roll out mTLS in two stages:

1. **Stage 1:** Deploy nginx with the updated image. Without `client-ca.crt` mounted, behavior is unchanged.
2. **Stage 2:** Provision client certificates on all remote hosts that use `:8443` (CardioAgent, DeepECG). Mount `client-ca.crt` and restart nginx. mTLS is now enforced.

**Note:** Stage 2 requires a brief nginx restart (affecting all ports). In a single-instance deployment, this causes a service interruption. For zero-downtime, use a load-balanced setup with rolling replacement.
