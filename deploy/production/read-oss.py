"""Switch one OSS bucket only after a successful native signed transfer."""
import http.client
import json
import subprocess
import sys
import urllib.parse
from http.cookies import SimpleCookie


def request(method, path, body=None, headers=None):
    connection = http.client.HTTPConnection("127.0.0.1", 48080, timeout=150)
    try:
        connection.request(method, path, body, headers or {})
        response = connection.getresponse()
        return response.status, response.getheaders(), response.read()
    finally:
        connection.close()


def main():
    root, service = sys.argv[1:]
    container = subprocess.check_output(
        ["docker", "compose", "--env-file", ".env", "--env-file", ".image.env",
         "ps", "-q", service], cwd=root, text=True).strip()
    raw = subprocess.check_output(["docker", "inspect", "--format",
                                   "{{json .Config.Env}}", container], text=True)
    env = dict(s.split("=", 1) for s in json.loads(raw))
    form = urllib.parse.urlencode({"access_key": env["UI_ADMIN_KEY"], "secret_key": env["UI_ADMIN_SECRET"]})
    status, headers, _ = request("POST", "/ui/login", form, {"Content-Type": "application/x-www-form-urlencoded"})
    if status != 303:
        raise SystemExit(f"Dashboard login check failed (HTTP {status})")
    jar = SimpleCookie()
    for key, value in headers:
        if key.lower() == "set-cookie":
            jar.load(value)
    auth = {"Cookie": "; ".join(f"{k}={v.value}" for k, v in jar.items()),
            "X-CSRF-Token": jar["s3orch_csrf"].value, "Content-Type": "application/json"}

    def api(path, target=None):
        method = "GET" if target is None else "POST"
        payload = None if target is None else json.dumps({"action":"read","backend":target})
        status, _, raw = request(method, "/ui/api/"+path, payload, auth)
        if status != 200:
            raise SystemExit("Dashboard read failed HTTP %d" % status)
        return json.loads(raw)

    catalog = api("bucket-pools")
    shared = api("bucket-cors", "@all")
    vendor = api("bucket-cors", "@aliyun_oss")
    def require(cond, reason):
        if not cond:
            raise SystemExit(reason)

    require(sum(b["provider"]=="aliyun_oss" for b in catalog["backends"]) == 1, "Expected a single OSS backend")
    require(len(shared["rules"]) == 1 and not vendor["rules"], "Shared policy changed")
    origin = shared["rules"][0]["AllowedOrigins"]
    require(len(origin)==1 and "*" not in origin[0] and origin[0].startswith("https://"),"Origin mismatch")
    upload = dict(AllowedOrigins=origin, AllowedMethods=["PUT"],
                  AllowedHeaders=["Content-Type","x-oss-meta-upload-id"],
                  ExposeHeaders=["ETag"], MaxAgeSeconds=600)
    def same(rule):
        return all({v.lower() for v in rule[k] or []} == {v.lower() for v in upload[k]} for k in
                   ["AllowedMethods","AllowedOrigins","AllowedHeaders","ExposeHeaders"])
    result = []
    for b in catalog["backends"]:
        if b["provider"] != "aliyun_oss":
            continue
        live = api("bucket-cors", b["name"])
        require(live["source"]=="live" and live.get("revision"),"Live CORS unavailable")
        require(any(same(r) for r in live["rules"]), "Expected PUT rule missing")
        require(api("bucket-cors","@all")["revision"]==shared["revision"],"Global CORS changed")
        if b["custom_domain"]:
            data = dict(backend=b["name"],expected_domain=b["custom_domain"],origin=origin[0])
            status,_,raw = request("POST","/ui/api/oss-native-endpoint",json.dumps(data),auth)
            if status != 204:
                message = str(json.loads(raw).get("error","")) if raw.startswith(b"{") else ""
                markers = [x for x in ["PublicEndpointForbidden","AccessDenied","SignatureDoesNotMatch",
                    "InvalidAccessKeyId","RequestTimeTooSkewed","NoSuchBucket","cloud storage HTTP 403",
                    "cloud storage HTTP 400","cloud storage HTTP 404","cloud storage HTTP 301","cloud storage HTTP 302",
                    "PUT","GET","HEAD","cleanup","CORS","ETag","marker","range","origin","changed","unavailable",
                    "failed","verification","expected","S3","timeout","context","database","backend","validate","proxy"] if x in message]
                raise SystemExit(f"Native switch HTTP {status} {markers}")
            print("Native switch signed PUT, exposed ETag, HEAD metadata, GET range and cleanup passed",file=sys.stderr)
        after=api("bucket-pools")
        require(after["tokens"] == catalog["tokens"] and after["pools"] == catalog["pools"],"Token or pool state changed")
        b=next(v for v in after["backends"] if v["name"]==b["name"])
        require(b["custom_domain"]=="", "Native endpoint is not active")
        print("Native endpoint confirmed, token policies and pools unchanged",file=sys.stderr)
        current = api("bucket-cors",b["name"])
        require(current["source"]=="live" and current["rules"]==live["rules"],"OSS CORS rules changed")
        state = next((t["state"] for t in vendor["targets"] if t["name"] == b["name"]), "unknown")
        result.append(dict(bucket=b["bucket"], region=b["region"], domain=b["custom_domain"], state=state,
                           live=live["source"], rules=live["rules"], shared=shared["rules"], vendor=vendor["rules"]))
    print(json.dumps(result))


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit(type(exc).__name__) from None
