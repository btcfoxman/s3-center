#!/usr/bin/env bash
# Upgrade an existing installation from a runner-verified Docker archive.
# The runner sets artifact_url through SSH stdin; never print it.
set -euo pipefail
umask 077
cd "$1"
service="$2" image_tag="$3" expected_sha="$4" config_digest="$5" manifest_digest="$6"
[[ "$artifact_url" == https://* ]]
[[ "$image_tag" =~ ^sha-[a-f0-9]{40}$ && "$expected_sha" =~ ^[a-f0-9]{64}$ && "$config_digest" =~ ^sha256:[a-f0-9]{64}$ && "$manifest_digest" =~ ^sha256:[a-f0-9]{64}$ ]]
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
# curl reads the signed URL from the restricted file, not its argument list.
printf 'url = "%s"\n' "$artifact_url" > "$tmp/source"
unset artifact_url
proxy=${S3_CENTER_DOWNLOAD_PROXY:-${HTTPS_PROXY:-${https_proxy:-}}}
if [[ -z "$proxy" ]] && (echo >/dev/tcp/127.0.0.1/10809) 2>/dev/null; then
  proxy=http://127.0.0.1:10809
fi
download() {
  local route=$1
  shift
  local -a network=(--noproxy '*')
  if [[ "$route" == proxy ]]; then network=(--noproxy '' --proxy "$proxy"); fi
  curl --silent --fail --location --proto '=https' --proto-redir '=https' --connect-timeout 5 \
    "${network[@]}" --config "$tmp/source" "$@"
}
probe() {
  local metrics
  # Cap both bytes and time; a route that ignores Range is ineligible for the speed probe.
  metrics=$(download "$1" --range 0-524287 --max-filesize 524288 --max-time 10 \
    --output /dev/null --write-out '%{http_code} %{speed_download}') || return 0
  awk '$1 == 206 {printf "%.0f", $2}' <<<"$metrics"
}
direct_speed=$(probe direct)
routes=(direct)
if [[ -n "$proxy" ]]; then
  proxy_speed=$(probe proxy)
  printf 'Artifact route probes: direct %s B/s, proxy %s B/s\n' "${direct_speed:-0}" "${proxy_speed:-0}"
  if (( ${proxy_speed:-0} > ${direct_speed:-0} )); then routes=(proxy direct); else routes=(direct proxy); fi
fi
for route in "${routes[@]}"; do
  echo "Downloading CI artifact via $route"
  if download "$route" --speed-limit 32768 --speed-time 12 --max-time 150 --output "$tmp/artifact.zip"; then
    if python3 - "$tmp" "$expected_sha" <<'PY'
import hashlib, pathlib, shutil, sys, zipfile
root = pathlib.Path(sys.argv[1])
with zipfile.ZipFile(root / 'artifact.zip') as archive:
    with archive.open('image.tar.gz') as src, (root / 'image.tar.gz').open('wb') as out:
        shutil.copyfileobj(src, out)
with (root / 'image.tar.gz').open('rb') as stream:
    digest = hashlib.sha256()
    for block in iter(lambda: stream.read(1 << 20), b''):
        digest.update(block)
sys.exit(digest.hexdigest() != sys.argv[2])
PY
    then verified=yes; break; fi
  fi
done
[[ "${verified:-}" == yes ]] || { echo 'Artifact download or verification failed'; exit 1; }
docker load --input "$tmp/image.tar.gz" >/dev/null
echo 'Verified CI archive loaded'
test -s .image.env
cp .image.env "$tmp/previous"
awk -v tag="$image_tag" '/^IMAGE_TAG=/ {$0="IMAGE_TAG="tag; found=1} {print} END {if (!found) exit 1}' .image.env > "$tmp/next"
compose() { docker compose --env-file .env --env-file "$1" "${@:2}"; }
# Compose may include dependency images even when a service was specified.
# Select that service's image in the resolved model without logging its env.
service_ref() {
  compose "$1" config --format json | python3 -c 'import json,sys; print(json.load(sys.stdin)["services"][sys.argv[1]]["image"])' "$service"
}
reference=$(service_ref "$tmp/next")
# Legacy image stores identify a local image by its config digest. New
# containerd stores may identify it by the selected platform manifest.
local_id=$(docker image inspect --format '{{.Id}}' "$reference")
if [[ "$local_id" != "$config_digest" && "$local_id" != "$manifest_digest" ]]; then
  echo "Unexpected local image identity: $local_id"; exit 1
fi
echo 'Application image identity verified'
ready() {
  for _ in $(seq 1 30); do
    if curl --noproxy '*' -fsS --max-time 2 http://127.0.0.1:48080/health/ready >/dev/null 2>&1; then return 0; fi
    sleep 2
  done
  return 1
}
# Compare the effective policies and read-only API behavior, not the serialized
# registry version (new fields change its hash). Print counts only.
check_access() {
  python3 - "$1" "$service" "$tmp/access" "$2" <<'PY'
import hashlib
import http.client
import json
import pathlib
import subprocess
import sys
import urllib.parse
import uuid
from http.cookies import SimpleCookie

image_env, service, snapshot, phase = sys.argv[1:]
compose = ["docker", "compose", "--env-file", ".env", "--env-file", image_env]

def output(*cmd):
    return subprocess.check_output(cmd, timeout=15, text=True).strip()

def require(ok, reason):
    if not ok:
        raise SystemExit("Access check failed: " + reason)

def request(method, path, headers=None, data=None):
    conn = http.client.HTTPConnection("127.0.0.1", 48080, timeout=10)
    try:
        conn.request(method, path, data, headers or {})
        r = conn.getresponse()
        return r.status, r.getheaders(), r.read()
    finally:
        conn.close()

def main():
    cid = output(*compose, "ps", "-q", service)
    raw = output("docker", "inspect", "--format", "{{json .Config.Env}}", cid)
    env = dict(pair.split("=", 1) for pair in json.loads(raw))
    form = urllib.parse.urlencode({"access_key": env["UI_ADMIN_KEY"], "secret_key": env["UI_ADMIN_SECRET"]})
    status, headers, _ = request("POST", "/ui/login", {"Content-Type": "application/x-www-form-urlencoded"}, form)
    require(status == 303, "admin login")
    jar = SimpleCookie()
    for k, v in headers:
        if k.lower() == "set-cookie":
            jar.load(v)
    auth = {"Cookie": "; ".join(k+"="+v.value for k, v in jar.items())}

    def admin(path):
        status, _, body = request("GET", "/ui/api/" + path, auth)
        require(status == 200, path)
        return json.loads(body)

    registry = admin("token-settings")
    policies = {p["name"]: {k: sorted(p.get(k) or []) for k in ("scopes", "buckets", "prefixes", "pools")}
                for p in registry["tokens"]}
    targets = sorted((b["name"], b["bucket"]) for b in admin("bucket-cors")["backends"])
    require(policies and targets, "empty registry or fleet")
    if phase == "after":
        pools = admin("bucket-pools")["pools"]
        require(pools["r2-only"]["providers"] == ["cloudflare_r2"], "R2 pool")
    overrides = output(*compose, "exec", "-T", "postgres", "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                       "-U", "s3_center", "-d", "s3_center", "-c",
                       "SELECT setting_key,setting_value FROM runtime_settings WHERE setting_key IN "
                       "('direct_upload.token_overrides.v1','direct_upload.pools.v1') ORDER BY setting_key")
    credentials = {k: v for k, v in env.items() if k.startswith(("S3_CENTER_TOKEN_", "R2_"))
                   or k in ("DIRECT_UPLOAD_TOKEN", "DYNAMIC_BACKEND_MASTER_KEY")}
    probes = {}
    signed = 0
    for name, secret in credentials.items():
        if not secret or name.startswith("R2_") or name == "DYNAMIC_BACKEND_MASTER_KEY":
            continue
        bearer = {"Authorization": "Bearer " + secret, "Content-Type": "application/json"}
        session, _, _ = request("GET", "/v1/uploads/du_" + uuid.uuid4().hex, bearer)
        listing, _, data = request("GET", "/v1/objects?bucket=assets&max_keys=1", bearer)
        require(session in (401, 404) and listing in (200, 401, 403), "Bearer read check")
        grant = None
        if listing == 200:
            objects = json.loads(data)["objects"]
            if objects:
                payload = json.dumps({"bucket": "assets", "key": objects[0]["key"], "method": "HEAD"})
                status, _, body = request("POST", "/v1/objects/presign", bearer, payload)
                require(status in (200, 401), "HEAD presign")
                grant = status
                if status == 200:
                    require(json.loads(body)["request"]["url"].startswith("https://"), "invalid upstream")
                    signed += 1
        probes[name] = (session, listing, grant)
    require(any(a == 404 or b in (200,403) for a,b,_ in probes.values()), "no active Bearer probe")
    state = [policies, targets, credentials, overrides, probes, sorted(registry["buckets"])]
    fingerprint = hashlib.sha256(json.dumps(state, sort_keys=True).encode()).digest()
    path = pathlib.Path(snapshot)
    if phase == "before":
        path.write_bytes(fingerprint)
    else:
        require(path.read_bytes() == fingerprint, "registry, credentials, buckets or access changed")
    print(f"Access {phase}: policies={len(policies)}, buckets={len(targets)}, environment probes={len(probes)}, HEAD grants={signed}")

try:
    main()
except Exception as exc:
    raise SystemExit("Access check failed: " + type(exc).__name__) from None
PY
}
previous_cid=$(compose "$tmp/previous" ps -q "$service")
test -n "$previous_cid"
previous_id=$(docker inspect --format '{{.Image}}' "$previous_cid")
previous_ref=$(service_ref "$tmp/previous")
test "$(docker image inspect --format '{{.Id}}' "$previous_ref")" = "$previous_id"
echo 'Rollback image identity verified'
check_access "$tmp/previous" before
if compose "$tmp/next" up -d --no-deps --no-build --pull never "$service" && ready &&
   test "$(docker inspect --format '{{.Image}}' "$(compose "$tmp/next" ps -q "$service")")" = "$local_id" &&
   check_access "$tmp/next" after; then
  cp .image.env .image.env.previous
  next_env=$(mktemp .image.env.XXXXXX)
  cp "$tmp/next" "$next_env"
  mv "$next_env" .image.env
  echo 'New image ready; previous image selection retained in .image.env.previous'
else
  compose "$tmp/previous" up -d --no-deps --no-build --pull never "$service"
  ready || { echo 'Previous image failed readiness'; exit 1; }
  echo 'Upgrade failed; previous image restored'
  exit 1
fi
