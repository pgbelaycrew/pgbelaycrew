# SPDX-License-Identifier: AGPL-3.0-or-later
# Shell library: drive an OIDC login against Dex with the static-password DB
# and leave a usable session cookie in $COOKIE_JAR. Sourced by smoke.sh,
# enroll-agents.sh, and seed-data.sh — they all share the same auth flow.
#
# Inputs (env, with defaults):
#   CONSOLE     base console URL (default http://localhost)
#   DEX_BASE    Dex base URL    (default http://localhost:5556)
#   DEX_USER    login email     (default admin@pgbelaycrew.local)
#   DEX_PASS    password        (default admin)
#   COOKIE_JAR  path to cookie jar file (caller must mktemp + trap cleanup)
#
# Functions exported:
#   pgbc_login          do the full OIDC dance, set the session cookie
#   pgbc_curl <args>    curl with cookie jar + same-origin sane defaults
#   pgbc_api_get <path>     GET    relative to $CONSOLE, returns body or fails
#   pgbc_api_post <path> [<json>] POST relative to $CONSOLE with optional body

: "${CONSOLE:=http://localhost}"
: "${DEX_BASE:=http://localhost:5556}"
: "${DEX_USER:=admin@pgbelaycrew.local}"
: "${DEX_PASS:=admin}"

pgbc_curl() { curl -sS -b "$COOKIE_JAR" -c "$COOKIE_JAR" "$@"; }

pgbc_api_get() {
    pgbc_curl --fail-with-body -H 'accept: application/json' "$CONSOLE$1"
}

pgbc_api_post() {
    local path="$1"; shift
    local body="${1:-}"
    # The CSRF middleware (E1) fails closed on cookie-authed unsafe requests
    # that carry neither Origin nor Referer. A browser always sends Origin;
    # this curl-driven flow must set it explicitly to the same-origin value
    # haproxy presents to the console (http://localhost).
    if [ -n "$body" ]; then
        pgbc_curl --fail-with-body -X POST \
            -H 'content-type: application/json' \
            -H "origin: $CONSOLE" \
            -H "idempotency-key: $(uuidgen 2>/dev/null || python3 -c 'import uuid;print(uuid.uuid4())')" \
            -d "$body" "$CONSOLE$path"
    else
        pgbc_curl --fail-with-body -X POST \
            -H "origin: $CONSOLE" \
            -H "idempotency-key: $(uuidgen 2>/dev/null || python3 -c 'import uuid;print(uuid.uuid4())')" \
            "$CONSOLE$path"
    fi
}

pgbc_login() {
    local html_tmp
    html_tmp="$(mktemp)"
    # 1. Hit /auth/login → -L follows redirects to Dex's login form.
    pgbc_curl -L -o "$html_tmp" "$CONSOLE/api/v1/auth/login"
    local action
    action="$(grep -oE 'action="[^"]+"' "$html_tmp" \
                | head -1 | sed 's/^action="//; s/"$//; s/&amp;/\&/g')"
    if [ -z "$action" ]; then
        echo "pgbc_login: could not find Dex login form action" >&2
        head -20 "$html_tmp" >&2
        rm -f "$html_tmp"
        return 1
    fi
    # 2. POST credentials. Dex 303s through to /api/v1/auth/callback; -L
    #    follows the whole way; the console sets the session cookie.
    pgbc_curl -L -o /dev/null \
        --data-urlencode "login=$DEX_USER" \
        --data-urlencode "password=$DEX_PASS" \
        "$DEX_BASE$action"
    rm -f "$html_tmp"
    # 3. Sanity check.
    if ! pgbc_curl -fs "$CONSOLE/api/v1/auth/me" >/dev/null; then
        echo "pgbc_login: /auth/me still 401 — login failed" >&2
        return 1
    fi
}
