#!/bin/sh
# Simple test to verify the sed replacement logic works correctly
set -eu
tmp=$(mktemp)
cleanup() { rm -f "$tmp" "$tmp.bak"; }
trap cleanup EXIT

fail=0

# Test 1: sed replacement of MTLS_PLACEHOLDER
echo "Test 1: sed replaces MTLS_PLACEHOLDER with mTLS directives"
cat > "$tmp" <<'EOF'
    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_prefer_server_ciphers on;
    # MTLS_PLACEHOLDER

    set $study_service_upstream study-service:8600;
EOF

sed -i.bak 's|# MTLS_PLACEHOLDER|ssl_client_certificate /etc/nginx/remote-tls/client-ca.crt;\n    ssl_verify_client on;\n    ssl_verify_depth 2;|' "$tmp"

if ! grep -q "ssl_client_certificate /etc/nginx/remote-tls/client-ca.crt;" "$tmp"; then
  echo "FAIL: ssl_client_certificate not inserted"
  fail=1
fi
if ! grep -q "ssl_verify_client on;" "$tmp"; then
  echo "FAIL: ssl_verify_client not inserted"
  fail=1
fi
if ! grep -q "ssl_verify_depth 2;" "$tmp"; then
  echo "FAIL: ssl_verify_depth not inserted"
  fail=1
fi
if grep -q "MTLS_PLACEHOLDER" "$tmp"; then
  echo "FAIL: placeholder not removed"
  fail=1
fi

# Test 2: sed deletion of MTLS_PLACEHOLDER
echo "Test 2: sed removes MTLS_PLACEHOLDER line"
cat > "$tmp" <<'EOF'
    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_prefer_server_ciphers on;
    # MTLS_PLACEHOLDER

    set $study_service_upstream study-service:8600;
EOF

sed -i.bak '/# MTLS_PLACEHOLDER/d' "$tmp"

if grep -q "MTLS_PLACEHOLDER" "$tmp"; then
  echo "FAIL: placeholder not removed"
  fail=1
fi
if grep -q "ssl_client_certificate" "$tmp"; then
  echo "FAIL: mTLS directives present after deletion"
  fail=1
fi

[ "$fail" = 0 ] && echo "sed logic verification: ok"
exit "$fail"
