#!/bin/sh
set -eu

# CHAT-pbup: render Moses-aware embedding policy at container start.
# See ../../fullstack-simple/frontend/entrypoint.sh for the matrix; the
# moses-only default mirrors the platform resolver
# (moses-platform-prep/backend/internal/services/embedding_policy_resolver.go).
# KEEP IN SYNC — chart frame-ancestors at
# chart/templates/ingressroute.yaml ~line 109 is the source of truth.

# BEGIN shared request body limit (kept in sync by check-vendored-runtime.sh).
# Match Go's positive int64 byte count (including an optional + / leading zeros).
# Never substitute unchecked input into nginx syntax; malformed values fail closed.
: "${MOSES_MAX_BODY_BYTES:=1048576}"
body_limit="${MOSES_MAX_BODY_BYTES#+}"
case "$body_limit" in
  ''|*[!0-9]*) body_limit="" ;;
  *) body_limit="$(printf '%s' "$body_limit" | sed 's/^0*//')" ;;
esac
if [ -n "$body_limit" ] && [ "$body_limit" -gt 0 ] 2>/dev/null &&
   [ "$body_limit" -le 9223372036854775807 ] 2>/dev/null; then
  MOSES_MAX_BODY_BYTES="$body_limit"
else
  echo 'Invalid MOSES_MAX_BODY_BYTES; using default 1048576' >&2
  MOSES_MAX_BODY_BYTES=1048576
fi
export MOSES_MAX_BODY_BYTES
# END shared request body limit.

: "${MOSES_BASE_PATH:=/}"
: "${MOSES_EMBEDDING_FRAMING:=}"
: "${MOSES_EMBEDDING_ALLOWED_ANCESTORS:=}"
: "${MOSES_EMBEDDING_REPORT_URI:=}"
: "${MOSES_DOMAIN:=}"

if [ -z "$MOSES_EMBEDDING_FRAMING" ]; then
  MOSES_EMBEDDING_FRAMING="moses-only"
fi

: "${BACKEND_SERVICE_HOST:=moses-chat-bot-backend}"
: "${BACKEND_SERVICE_PORT:=8080}"

case "$MOSES_EMBEDDING_FRAMING" in
  public)
    MOSES_CSP_FRAME_ANCESTORS="*"
    MOSES_X_FRAME_OPTIONS=""
    ;;
  denied)
    MOSES_CSP_FRAME_ANCESTORS="'none'"
    MOSES_X_FRAME_OPTIONS="DENY"
    ;;
  moses-only|*)
    if [ -n "$MOSES_EMBEDDING_ALLOWED_ANCESTORS" ]; then
      # Explicit override wins: use it verbatim.
      MOSES_CSP_FRAME_ANCESTORS="$MOSES_EMBEDDING_ALLOWED_ANCESTORS"
    else
      # Chart-parity default: 'self' + Tauri origins (always — Moses
      # Manager runs in a Tauri shell from the installer). Per-domain
      # entries depend on whether MOSES_DOMAIN is localhost-y
      # (port-wildcard required) or production-style.
      MOSES_CSP_FRAME_ANCESTORS="'self' tauri://localhost http://tauri.localhost https://tauri.localhost"
      if [ -n "$MOSES_DOMAIN" ]; then
        case "$MOSES_DOMAIN" in
          localhost|localhost.|localhost:*|*.localhost|*.localhost.)
            # Standalone install reached via `kubectl port-forward` on a
            # dynamic non-default port. CSP3: a bare host matches only the
            # scheme's default port (80/443); the ':*' port-wildcard is
            # required for the deployed-app iframe to render under strict
            # engines (Chromium / WebView2 / macOS-Chrome). KEEP IN SYNC
            # with the platform resolver's localhost branch in
            # backend/internal/services/embedding_policy_resolver.go.
            MOSES_CSP_FRAME_ANCESTORS="${MOSES_CSP_FRAME_ANCESTORS} http://${MOSES_DOMAIN}:* https://${MOSES_DOMAIN}:*"
            ;;
          *)
            # Production-style domain: the apex plus the subdomain wildcard (a CSP wildcard host never matches the apex).
            MOSES_CSP_FRAME_ANCESTORS="${MOSES_CSP_FRAME_ANCESTORS} https://${MOSES_DOMAIN} https://*.${MOSES_DOMAIN}"
            ;;
        esac
      fi
    fi
    MOSES_X_FRAME_OPTIONS=""
    ;;
esac

if [ -n "$MOSES_EMBEDDING_REPORT_URI" ]; then
  MOSES_CSP_REPORT_URI="report-uri ${MOSES_EMBEDDING_REPORT_URI};"
else
  MOSES_CSP_REPORT_URI=""
fi

# BEGIN shared content security policy (kept in sync by check-vendored-runtime.sh).
# Default policy for a generated app: same-origin only, no inline script, no
# third-party requests. frame-ancestors stays driven by MOSES_EMBEDDING_* above.
# To call another origin, add it DELIBERATELY: set MOSES_CSP_EXTRA_CONNECT_SRC
# (space-separated origins) or edit the policy below. The OIDC identity-provider
# origin comes from MOSES_OIDC_ISSUER (origin only). Every origin is validated
# (scheme://host[:port], no quotes/semicolons) before it can reach nginx syntax.
: "${MOSES_OIDC_ISSUER:=}"
: "${MOSES_CSP_EXTRA_CONNECT_SRC:=}"
csp_origin() {
  case "$1" in
    https://*|http://*|wss://*|ws://*) ;;
    *) return 1 ;;
  esac
  case "${1#*://}" in
    ''|*[!A-Za-z0-9.:-]*) return 1 ;;
  esac
}
MOSES_CSP_IDP=""
idp_origin="$(printf '%s' "$MOSES_OIDC_ISSUER" | sed -n 's|^\(https\{0,1\}://[^/?#]*\).*|\1|p')"
if [ -n "$idp_origin" ] && csp_origin "$idp_origin"; then
  MOSES_CSP_IDP=" ${idp_origin}"
elif [ -n "$MOSES_OIDC_ISSUER" ]; then
  echo 'Ignoring invalid MOSES_OIDC_ISSUER for the Content-Security-Policy' >&2
fi
MOSES_CSP_CONNECT_EXTRA=""
set -f
for origin in $MOSES_CSP_EXTRA_CONNECT_SRC; do
  if csp_origin "$origin"; then
    MOSES_CSP_CONNECT_EXTRA="${MOSES_CSP_CONNECT_EXTRA} ${origin}"
  else
    echo "Ignoring invalid MOSES_CSP_EXTRA_CONNECT_SRC entry: $origin" >&2
  fi
done
set +f
# MOSES_CSP_MODE=report-only (default) | enforce. Report-only logs violations
# (browser console, and report-uri when MOSES_EMBEDDING_REPORT_URI is set) without
# blocking anything. frame-ancestors is ignored in report-only mode, so it is ALWAYS
# sent in a separate, enforced Content-Security-Policy header. style-src-attr allows
# inline style="" ATTRIBUTES only (UI libraries set them); <style> blocks stay blocked.
MOSES_CSP_POLICY="default-src 'self'; script-src 'self'; style-src 'self'; style-src-attr 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self'; connect-src 'self'${MOSES_CSP_IDP}${MOSES_CSP_CONNECT_EXTRA}; frame-src 'self'${MOSES_CSP_IDP}; object-src 'none'; base-uri 'self'; form-action 'self'${MOSES_CSP_IDP}"
MOSES_CSP_FRAMING="frame-ancestors ${MOSES_CSP_FRAME_ANCESTORS}; ${MOSES_CSP_REPORT_URI}"
case "${MOSES_CSP_MODE:-report-only}" in
  enforce)
    MOSES_CSP_ENFORCED="${MOSES_CSP_POLICY}; ${MOSES_CSP_FRAMING}"
    MOSES_CSP_REPORT_ONLY_LINE=""
    ;;
  report-only)
    MOSES_CSP_ENFORCED="${MOSES_CSP_FRAMING}"
    MOSES_CSP_REPORT_ONLY_LINE="add_header Content-Security-Policy-Report-Only \"${MOSES_CSP_POLICY}; ${MOSES_CSP_REPORT_URI}\" always;"
    ;;
  *)
    echo "Unknown MOSES_CSP_MODE '${MOSES_CSP_MODE}'; using report-only" >&2
    MOSES_CSP_ENFORCED="${MOSES_CSP_FRAMING}"
    MOSES_CSP_REPORT_ONLY_LINE="add_header Content-Security-Policy-Report-Only \"${MOSES_CSP_POLICY}; ${MOSES_CSP_REPORT_URI}\" always;"
    ;;
esac
export MOSES_CSP_ENFORCED MOSES_CSP_REPORT_ONLY_LINE
# END shared content security policy.

if [ -n "$MOSES_X_FRAME_OPTIONS" ]; then
  MOSES_X_FRAME_OPTIONS_LINE="add_header X-Frame-Options \"${MOSES_X_FRAME_OPTIONS}\" always;"
else
  MOSES_X_FRAME_OPTIONS_LINE=""
fi

# CHAT-pbup Bugs 2 + 4: render sub-path-aware location blocks at container
# start so /apps/<tenant>/<slug>/api/... reaches the backend proxy and asset
# requests at the same prefix resolve to the SPA's static files. The blocks
# are empty when MOSES_BASE_PATH=/ (standalone deploys); the existing root
# `location /` and `location /api/` already handle that case.
MOSES_BASE_PATH_PREFIX="$(printf '%s' "$MOSES_BASE_PATH" | sed 's:/*$::')"
if [ -n "$MOSES_BASE_PATH_PREFIX" ]; then
  # `^~` priority needed so these prefix locations win over the regex
  # asset-cache location below — without it the regex matches first and
  # try_files 404s on /usr/share/nginx/html/apps/<tenant>/<slug>/assets/...
  # The `last` rewrite re-enters location matching with the stripped URI.
  MOSES_SUBPATH_LOCATION_BLOCK="location ^~ ${MOSES_BASE_PATH_PREFIX}/api/ {
    # The bot backend serves its API at /api/..., so the deploy prefix is
    # stripped here (a '.../api/' URI part replaces the matched prefix).
    proxy_pass http://${BACKEND_SERVICE_HOST}:${BACKEND_SERVICE_PORT}/api/;
    proxy_http_version 1.1;
    proxy_set_header Host \$host;
    proxy_set_header X-Real-IP \$remote_addr;
    proxy_set_header X-Forwarded-For \$proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto \$scheme;
  }
  location ^~ ${MOSES_BASE_PATH_PREFIX}/ {
    absolute_redirect off;
    rewrite ^${MOSES_BASE_PATH_PREFIX}/(.*)\$ /\$1 last;
  }"
else
  MOSES_SUBPATH_LOCATION_BLOCK=""
fi

export MOSES_BASE_PATH
export MOSES_BASE_PATH_PREFIX
export MOSES_CSP_FRAME_ANCESTORS
export MOSES_CSP_REPORT_URI
export MOSES_X_FRAME_OPTIONS_LINE
export MOSES_SUBPATH_LOCATION_BLOCK
export BACKEND_SERVICE_HOST
export BACKEND_SERVICE_PORT

envsubst '${MOSES_MAX_BODY_BYTES} ${BACKEND_SERVICE_HOST} ${BACKEND_SERVICE_PORT} ${MOSES_BASE_PATH} ${MOSES_BASE_PATH_PREFIX} ${MOSES_CSP_ENFORCED} ${MOSES_CSP_REPORT_ONLY_LINE} ${MOSES_X_FRAME_OPTIONS_LINE} ${MOSES_SUBPATH_LOCATION_BLOCK}' \
  < /etc/nginx/nginx.conf.template > /tmp/nginx.conf

# Image files stay immutable. /tmp is an emptyDir in Helm (tmpfs for Docker).
mkdir -p /tmp/html
cp -R /usr/share/nginx/html/. /tmp/html/
INDEX_HTML="/tmp/html/index.html"
if [ -f "$INDEX_HTML" ]; then
  TMP="$(mktemp)"
  sed "s|__MOSES_BASE_PATH__|${MOSES_BASE_PATH}|g" "$INDEX_HTML" > "$TMP"
  mv "$TMP" "$INDEX_HTML"
  # Keep the rendered document readable (mktemp defaults to 0600).
  chmod 644 "$INDEX_HTML"
fi

exec nginx -c /tmp/nginx.conf -g 'daemon off;'
