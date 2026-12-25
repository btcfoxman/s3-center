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
previous_cid=$(compose "$tmp/previous" ps -q "$service")
test -n "$previous_cid"
previous_id=$(docker inspect --format '{{.Image}}' "$previous_cid")
previous_ref=$(service_ref "$tmp/previous")
test "$(docker image inspect --format '{{.Id}}' "$previous_ref")" = "$previous_id"
echo 'Rollback image identity verified'
if compose "$tmp/next" up -d --no-deps --no-build --pull never "$service" && ready &&
   test "$(docker inspect --format '{{.Image}}' "$(compose "$tmp/next" ps -q "$service")")" = "$local_id"; then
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
