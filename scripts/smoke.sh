#!/usr/bin/env bash
#
# End-to-end smoke test against a running notebook server.
#
#   NOTEBOOK_PASSWORD_FILE=/root/notebook-admin-password scripts/smoke.sh
#   NOTEBOOK_PASSWORD='...' BASE=http://127.0.0.1:8087 scripts/smoke.sh
#
# Proves: health, login, mermaid render (<svg>, no <script>), PNG upload and
# serving type, 412 then forced overwrite, delete -> trash -> restore.
set -euo pipefail

BASE="${BASE:-http://127.0.0.1:8087}"
NOTEBOOK_USER="${NOTEBOOK_USER:-admin}"

if [[ -z "${NOTEBOOK_PASSWORD:-}" ]]; then
	if [[ -n "${NOTEBOOK_PASSWORD_FILE:-}" ]]; then
		NOTEBOOK_PASSWORD="$(<"$NOTEBOOK_PASSWORD_FILE")"
	else
		printf 'smoke: set NOTEBOOK_PASSWORD or NOTEBOOK_PASSWORD_FILE\n' >&2
		exit 2
	fi
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
jar="$work/cookies"
artifact="$work/artifact.html"
png="$work/upload.png"
served="$work/served.png"

pass() { printf 'PASS  %s\n' "$*"; }
die() {
	printf 'FAIL  %s\n' "$*" >&2
	exit 1
}
json_field() { python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"; }
http() { curl -sS --max-time 30 "$@"; }

# 1. Health.
code="$(http -o /dev/null -w '%{http_code}' "$BASE/healthz")"
[[ "$code" == 200 ]] || die "healthz returned $code"
pass "healthz 200"

# 2. Login (the password travels through stdin, never through argv).
login_json="$(printf '%s' "$NOTEBOOK_PASSWORD" | python3 -c 'import json,sys; print(json.dumps({"username": sys.argv[1], "password": sys.stdin.read()}))' "$NOTEBOOK_USER")"
code="$(http -c "$jar" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' --data "$login_json" "$BASE/api/login")"
[[ "$code" == 204 ]] || die "login returned $code"
pass "login as $NOTEBOOK_USER (204)"

# 3. Create a note with a mermaid fence.
cat >"$work/body.md" <<'MD'
# Smoke test

Deployment smoke: the fence below must become an inline SVG.

```mermaid
graph TD
  A[deploy] --> B[render]
  B --> C{svg?}
  C -->|yes| D[done]
```
MD
title="smoke-$(date -u +%Y%m%dT%H%M%SZ)"
body_json="$(python3 -c 'import json,sys; print(json.dumps({"title": sys.argv[1], "body": open(sys.argv[2]).read()}))' "$title" "$work/body.md")"
code="$(http -b "$jar" -c "$jar" -o "$work/note.json" -w '%{http_code}' -H 'Content-Type: application/json' --data "$body_json" "$BASE/api/notes")"
[[ "$code" == 201 ]] || die "create returned $code: $(cat "$work/note.json" 2>/dev/null)"
id="$(json_field id <"$work/note.json")"
pass "created note $id"

# 4. Poll the artifact until the mermaid fence is an inline SVG.
deadline=$((SECONDS + 120))
while :; do
	code="$(http -b "$jar" -o "$artifact" -w '%{http_code}' "$BASE/n/$id/" || true)"
	if [[ "$code" == 200 ]] && grep -q '<svg' "$artifact"; then
		break
	fi
	((SECONDS < deadline)) || die "artifact did not contain <svg within 120s (last HTTP $code)"
	sleep 0.5
done
pass "artifact rendered <svg"
if grep -qi '<script' "$artifact"; then
	die "artifact contains <script"
fi
pass "artifact has no <script"

# 5. Upload a PNG and fetch it back.
printf '%s' 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=' | base64 -d >"$png"
code="$(http -b "$jar" -o "$work/asset.json" -w '%{http_code}' -F "file=@$png;type=image/png" "$BASE/api/notes/$id/assets")"
[[ "$code" == 200 ]] || die "asset upload returned $code: $(cat "$work/asset.json" 2>/dev/null)"
asset_url="$(json_field url <"$work/asset.json")"
meta="$(http -b "$jar" -o "$served" -w '%{http_code} %{content_type}' "$BASE$asset_url")"
[[ "$meta" == "200 image/png" ]] || die "asset fetch gave '$meta' (want 200 image/png)"
cmp -s "$png" "$served" || die "served asset differs from the uploaded bytes"
pass "asset served as image/png at $asset_url"

# 6. A stale revision is refused, then force wins.
stale_json='{"revision":999999,"title":"stale write","body":"this must not land"}'
code="$(http -b "$jar" -o "$work/conflict.json" -w '%{http_code}' -X PUT -H 'Content-Type: application/json' --data "$stale_json" "$BASE/api/notes/$id")"
[[ "$code" == 412 ]] || die "stale PUT returned $code, want 412"
pass "stale PUT rejected with 412"

force_json='{"revision":999999,"title":"forced write","body":"forced overwrite after 412"}'
code="$(http -b "$jar" -o "$work/forced.json" -w '%{http_code}' -X PUT -H 'Content-Type: application/json' --data "$force_json" "$BASE/api/notes/$id?force=1")"
[[ "$code" == 200 ]] || die "forced PUT returned $code, want 200"
http -b "$jar" "$BASE/api/notes/$id" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert "forced overwrite" in d["body"], d["body"]'
pass "forced PUT replaced the stale revision"

# 7. Delete -> trash -> restore.
code="$(http -b "$jar" -o /dev/null -w '%{http_code}' -X DELETE "$BASE/api/notes/$id")"
[[ "$code" == 204 ]] || die "delete returned $code"
http -b "$jar" "$BASE/api/trash" | python3 -c 'import json,sys; ids=[i["id"] for i in json.load(sys.stdin)["items"]]; assert sys.argv[1] in ids' "$id" || die "note $id is not in /api/trash"
pass "delete moved the note to trash"

code="$(http -b "$jar" -o "$work/restored.json" -w '%{http_code}' -X POST "$BASE/api/notes/$id/restore")"
[[ "$code" == 201 ]] || die "restore returned $code"
code="$(http -b "$jar" -o /dev/null -w '%{http_code}' "$BASE/api/notes/$id")"
[[ "$code" == 200 ]] || die "restored note GET returned $code"
pass "restore brought the note back (201, GET 200)"

revision="$(json_field revision <"$work/restored.json")"
printf 'SMOKE OK note=%s revision=%s asset=%s\n' "$id" "$revision" "$asset_url"
