#!/bin/sh
# Tests mTLS client certificate verification on the 8443 listener.
# - Config generation when client-ca.crt is present vs absent
# - nginx -t validation
# - mTLS enforcement: valid client cert accepted, missing/untrusted cert rejected
# Needs docker.   ./nginx/test-mtls-client-cert.sh
set -eu
here=$(cd "$(dirname "$0")" && pwd)
id=$$
net=nginx-mtls-test-$id
image=nginx-mtls-test:$id
tmp=$(mktemp -d)
cleanup() {
  docker rm -f "mtls-nginx-$id" "mtls-nginx-no-ca-$id" "mtls-stub-$id" "mtls-client-$id" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  docker image rm "$image" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

docker build -q -t "$image" "$here" >/dev/null
docker network create --subnet 10.231.8.0/24 "$net" >/dev/null

# Create stub backend
cat > "$tmp/stub.conf" <<'CONF'
server { listen 8600; location / { default_type text/plain; return 200 "study-service $request_method $request_uri\n"; } }
CONF
chmod 644 "$tmp/stub.conf"
docker run -d --name "mtls-stub-$id" --network "$net" --network-alias study-service \
  -v "$tmp/stub.conf:/etc/nginx/conf.d/default.conf:ro" nginx:1.30.8-alpine3.24-perl >/dev/null

# Generate CA and certificates for mTLS testing
mkdir -p "$tmp/tls" "$tmp/tls-no-ca" "$tmp/client-certs" "$tmp/client-certs-untrusted"
chmod 700 "$tmp/tls" "$tmp/tls-no-ca" "$tmp/client-certs" "$tmp/client-certs-untrusted"

# Server certificate (for 8443)
openssl req -x509 -nodes -days 2 -newkey rsa:2048 -subj /CN=localhost \
  -keyout "$tmp/tls/server.key" -out "$tmp/tls/server.crt" >/dev/null 2>&1
cp "$tmp/tls/server.key" "$tmp/tls-no-ca/server.key"
cp "$tmp/tls/server.crt" "$tmp/tls-no-ca/server.crt"

# Client CA certificate (for mTLS verification)
openssl req -x509 -nodes -days 2 -newkey rsa:2048 -subj /CN=TestClientCA \
  -keyout "$tmp/client-ca.key" -out "$tmp/tls/client-ca.crt" >/dev/null 2>&1

# Valid client certificate signed by the client CA
openssl req -nodes -newkey rsa:2048 -subj /CN=ValidClient \
  -keyout "$tmp/client-certs/client.key" -out "$tmp/client-certs/client.csr" >/dev/null 2>&1
openssl x509 -req -in "$tmp/client-certs/client.csr" -days 2 \
  -CA "$tmp/tls/client-ca.crt" -CAkey "$tmp/client-ca.key" -CAcreateserial \
  -out "$tmp/client-certs/client.crt" >/dev/null 2>&1

# Untrusted client certificate (self-signed, not signed by the client CA)
openssl req -x509 -nodes -days 2 -newkey rsa:2048 -subj /CN=UntrustedClient \
  -keyout "$tmp/client-certs-untrusted/client.key" -out "$tmp/client-certs-untrusted/client.crt" >/dev/null 2>&1

chmod 644 "$tmp/tls/"* "$tmp/tls-no-ca/"* "$tmp/client-certs/"* "$tmp/client-certs-untrusted/"*

# Start nginx with mTLS CA mounted
docker run -d --name "mtls-nginx-$id" --network "$net" --ip 10.231.8.10 \
  -e SERVER_NAME=localhost -e NGINX_STUDY_SERVICE_ALLOWED_IP=10.231.8.0/24 \
  -v "$tmp/tls:/etc/nginx/remote-tls:ro" "$image" >/dev/null

# Start nginx without mTLS CA (should work as before)
docker run -d --name "mtls-nginx-no-ca-$id" --network "$net" --ip 10.231.8.11 \
  -e SERVER_NAME=localhost -e NGINX_STUDY_SERVICE_ALLOWED_IP=10.231.8.0/24 \
  -v "$tmp/tls-no-ca:/etc/nginx/remote-tls:ro" "$image" >/dev/null

# Wait for nginx to be ready
for _ in 1 2 3 4 5 6 7 8 9 10; do
  docker exec "mtls-nginx-$id" sh -c 'wget -q --no-check-certificate -O /dev/null https://127.0.0.1:8443/study-service/models 2>/dev/null' && break
  sleep 0.5
done 2>/dev/null || true

fail=0

# Test 1: Config generation with client-ca.crt present
echo "Test 1: Config with mTLS CA contains verification directives"
config_with_ca=$(docker exec "mtls-nginx-$id" cat /etc/nginx/conf.d/remote-study-service.conf)
case "$config_with_ca" in
  *ssl_client_certificate*)
    case "$config_with_ca" in
      *ssl_verify_client\ on*)
        case "$config_with_ca" in
          *ssl_verify_depth\ 2*) ;;
          *) echo "FAIL: missing or incorrect ssl_verify_depth"; fail=1 ;;
        esac
        ;;
      *) echo "FAIL: missing ssl_verify_client on"; fail=1 ;;
    esac
    ;;
  *) echo "FAIL: missing ssl_client_certificate"; fail=1 ;;
esac

# Test 2: Config generation without client-ca.crt has no mTLS directives
echo "Test 2: Config without mTLS CA has no verification directives"
config_without_ca=$(docker exec "mtls-nginx-no-ca-$id" cat /etc/nginx/conf.d/remote-study-service.conf)
case "$config_without_ca" in
  *ssl_client_certificate*) echo "FAIL: ssl_client_certificate present without CA"; fail=1 ;;
  *ssl_verify_client*) echo "FAIL: ssl_verify_client present without CA"; fail=1 ;;
esac

# Test 3: nginx -t validation
echo "Test 3: nginx -t validates config with mTLS"
if ! docker exec "mtls-nginx-$id" nginx -t >/dev/null 2>&1; then
  echo "FAIL: nginx -t failed with mTLS config"
  fail=1
fi

echo "Test 4: nginx -t validates config without mTLS"
if ! docker exec "mtls-nginx-no-ca-$id" nginx -t >/dev/null 2>&1; then
  echo "FAIL: nginx -t failed without mTLS config"
  fail=1
fi

# Test 5-8: Runtime mTLS enforcement
# Start a client container with curl
docker run -d --name "mtls-client-$id" --network "$net" --ip 10.231.8.20 \
  -v "$tmp/client-certs:/client-certs:ro" \
  -v "$tmp/client-certs-untrusted:/client-certs-untrusted:ro" \
  alpine:3.20 sleep 300 >/dev/null
docker exec "mtls-client-$id" apk add --no-cache curl >/dev/null 2>&1

req_with_cert() {
  # $1=cert_dir, $2=url -> status code and body
  docker exec "mtls-client-$id" sh -c "curl -ksS -w '\n%{http_code}' --cert $1/client.crt --key $1/client.key '$2' 2>&1 || true"
}

req_no_cert() {
  # $1=url -> status code and body
  docker exec "mtls-client-$id" sh -c "curl -ksS -w '\n%{http_code}' '$1' 2>&1 || true"
}

echo "Test 5: mTLS nginx accepts valid client certificate"
result=$(req_with_cert /client-certs "https://10.231.8.10:8443/study-service/models")
case "$result" in
  *study-service*200*) ;;
  *) echo "FAIL: valid client cert rejected: $result"; fail=1 ;;
esac

echo "Test 6: mTLS nginx rejects request without client certificate"
result=$(req_no_cert "https://10.231.8.10:8443/study-service/models")
case "$result" in
  *400*) ;;
  *) echo "FAIL: missing client cert not rejected (expected 400): $result"; fail=1 ;;
esac

echo "Test 7: mTLS nginx rejects untrusted client certificate"
result=$(req_with_cert /client-certs-untrusted "https://10.231.8.10:8443/study-service/models")
case "$result" in
  *400*) ;;
  *) echo "FAIL: untrusted client cert not rejected (expected 400): $result"; fail=1 ;;
esac

echo "Test 8: nginx without mTLS CA accepts requests without client certificate"
result=$(req_no_cert "https://10.231.8.11:8443/study-service/models")
case "$result" in
  *study-service*200*) ;;
  *) echo "FAIL: request without client cert rejected when mTLS disabled: $result"; fail=1 ;;
esac

# Test 9: Verify log message indicates mTLS is enabled
echo "Test 9: startup log indicates mTLS status"
logs_with_ca=$(docker logs "mtls-nginx-$id" 2>&1)
case "$logs_with_ca" in
  *"with mTLS client certificate verification"*) ;;
  *) echo "FAIL: missing mTLS enabled log message"; fail=1 ;;
esac

logs_without_ca=$(docker logs "mtls-nginx-no-ca-$id" 2>&1)
case "$logs_without_ca" in
  *"with mTLS"*) echo "FAIL: mTLS log message present without CA"; fail=1 ;;
esac

[ "$fail" = 0 ] && echo "nginx mTLS client certificate verification: ok"
exit "$fail"
