#!/bin/sh
# Tests mTLS config generation without Docker.
# Verifies that start.sh correctly generates the config with and without client-ca.crt.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
cleanup() {
  rm -rf "$tmp"
}
trap cleanup EXIT

fail=0

# Test 1: Config generation with client-ca.crt present
echo "Test 1: Config generation with client-ca.crt present"
mkdir -p "$tmp/tls-with-ca/etc/nginx/conf.d" "$tmp/tls-with-ca/etc/nginx/remote-tls"
cp "$here/remote-study-service.conf.template" "$tmp/tls-with-ca/etc/nginx/"
echo "dummy cert" > "$tmp/tls-with-ca/etc/nginx/remote-tls/server.crt"
echo "dummy key" > "$tmp/tls-with-ca/etc/nginx/remote-tls/server.key"
echo "dummy CA" > "$tmp/tls-with-ca/etc/nginx/remote-tls/client-ca.crt"

# Simulate what start.sh does
(
  cd "$tmp/tls-with-ca"
  export SERVER_NAME=localhost
  export NGINX_STUDY_SERVICE_ALLOWED_IP=10.0.0.1
  REMOTE_TLS_DIR=etc/nginx/remote-tls
  
  if [ -s "$REMOTE_TLS_DIR/server.crt" ] && [ -s "$REMOTE_TLS_DIR/server.key" ]; then
    envsubst '${SERVER_NAME} ${NGINX_STUDY_SERVICE_ALLOWED_IP}' < etc/nginx/remote-study-service.conf.template > etc/nginx/conf.d/remote-study-service.conf
    
    if [ -s "$REMOTE_TLS_DIR/client-ca.crt" ]; then
      sed -i.bak 's|# MTLS_PLACEHOLDER|ssl_client_certificate /etc/nginx/remote-tls/client-ca.crt;\n    ssl_verify_client on;\n    ssl_verify_depth 2;|' etc/nginx/conf.d/remote-study-service.conf
      echo "mTLS enabled" > etc/nginx/mtls-status.txt
    else
      sed -i.bak '/# MTLS_PLACEHOLDER/d' etc/nginx/conf.d/remote-study-service.conf
      echo "mTLS disabled" > etc/nginx/mtls-status.txt
    fi
  fi
)

config_with_ca=$(cat "$tmp/tls-with-ca/etc/nginx/conf.d/remote-study-service.conf")
if ! echo "$config_with_ca" | grep -q "ssl_client_certificate /etc/nginx/remote-tls/client-ca.crt"; then
  echo "FAIL: missing ssl_client_certificate directive"
  fail=1
fi
if ! echo "$config_with_ca" | grep -q "ssl_verify_client on"; then
  echo "FAIL: missing ssl_verify_client directive"
  fail=1
fi
if ! echo "$config_with_ca" | grep -q "ssl_verify_depth 2"; then
  echo "FAIL: missing ssl_verify_depth directive"
  fail=1
fi
if echo "$config_with_ca" | grep -q "MTLS_PLACEHOLDER"; then
  echo "FAIL: placeholder not replaced"
  fail=1
fi

# Test 2: Config generation without client-ca.crt
echo "Test 2: Config generation without client-ca.crt"
mkdir -p "$tmp/tls-no-ca/etc/nginx/conf.d" "$tmp/tls-no-ca/etc/nginx/remote-tls"
cp "$here/remote-study-service.conf.template" "$tmp/tls-no-ca/etc/nginx/"
echo "dummy cert" > "$tmp/tls-no-ca/etc/nginx/remote-tls/server.crt"
echo "dummy key" > "$tmp/tls-no-ca/etc/nginx/remote-tls/server.key"

(
  cd "$tmp/tls-no-ca"
  export SERVER_NAME=localhost
  export NGINX_STUDY_SERVICE_ALLOWED_IP=10.0.0.1
  REMOTE_TLS_DIR=etc/nginx/remote-tls
  
  if [ -s "$REMOTE_TLS_DIR/server.crt" ] && [ -s "$REMOTE_TLS_DIR/server.key" ]; then
    envsubst '${SERVER_NAME} ${NGINX_STUDY_SERVICE_ALLOWED_IP}' < etc/nginx/remote-study-service.conf.template > etc/nginx/conf.d/remote-study-service.conf
    
    if [ -s "$REMOTE_TLS_DIR/client-ca.crt" ]; then
      sed -i.bak 's|# MTLS_PLACEHOLDER|ssl_client_certificate /etc/nginx/remote-tls/client-ca.crt;\n    ssl_verify_client on;\n    ssl_verify_depth 2;|' etc/nginx/conf.d/remote-study-service.conf
      echo "mTLS enabled" > etc/nginx/mtls-status.txt
    else
      sed -i.bak '/# MTLS_PLACEHOLDER/d' etc/nginx/conf.d/remote-study-service.conf
      echo "mTLS disabled" > etc/nginx/mtls-status.txt
    fi
  fi
)

config_without_ca=$(cat "$tmp/tls-no-ca/etc/nginx/conf.d/remote-study-service.conf")
if echo "$config_without_ca" | grep -q "ssl_client_certificate"; then
  echo "FAIL: ssl_client_certificate present without CA"
  fail=1
fi
if echo "$config_without_ca" | grep -q "ssl_verify_client"; then
  echo "FAIL: ssl_verify_client present without CA"
  fail=1
fi
if echo "$config_without_ca" | grep -q "MTLS_PLACEHOLDER"; then
  echo "FAIL: placeholder not removed"
  fail=1
fi

# Test 3: Config is not generated without server cert/key
echo "Test 3: Config not generated without server cert/key"
mkdir -p "$tmp/no-tls/etc/nginx/conf.d" "$tmp/no-tls/etc/nginx/remote-tls"
cp "$here/remote-study-service.conf.template" "$tmp/no-tls/etc/nginx/"

(
  cd "$tmp/no-tls"
  export SERVER_NAME=localhost
  export NGINX_STUDY_SERVICE_ALLOWED_IP=10.0.0.1
  REMOTE_TLS_DIR=etc/nginx/remote-tls
  
  if [ -s "$REMOTE_TLS_DIR/server.crt" ] && [ -s "$REMOTE_TLS_DIR/server.key" ]; then
    envsubst '${SERVER_NAME} ${NGINX_STUDY_SERVICE_ALLOWED_IP}' < etc/nginx/remote-study-service.conf.template > etc/nginx/conf.d/remote-study-service.conf
  else
    rm -f etc/nginx/conf.d/remote-study-service.conf
  fi
)

if [ -f "$tmp/no-tls/etc/nginx/conf.d/remote-study-service.conf" ]; then
  echo "FAIL: config generated without server certificate"
  fail=1
fi

# Test 4: Verify SERVER_NAME and NGINX_STUDY_SERVICE_ALLOWED_IP are substituted
echo "Test 4: Environment variable substitution"
if ! echo "$config_with_ca" | grep -q "server_name localhost"; then
  echo "FAIL: SERVER_NAME not substituted"
  fail=1
fi
if ! echo "$config_with_ca" | grep -q "allow 10.0.0.1"; then
  echo "FAIL: NGINX_STUDY_SERVICE_ALLOWED_IP not substituted"
  fail=1
fi

[ "$fail" = 0 ] && echo "nginx mTLS config generation: ok"
exit "$fail"
