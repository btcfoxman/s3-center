"""Add an exact PUT origin on one OSS bucket, retaining shared and local rules."""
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


    config = json.load(sys.stdin.buffer)
    origin = config["origin"]
    addr = urllib.parse.urlsplit(origin)
    require(addr.hostname and origin=="https://"+addr.hostname and "*" not in origin,"Invalid origin")
    hits=[b for b in catalog["backends"] if b["provider"]=="aliyun_oss" and
          b["bucket"]+".oss-"+b["region"]+".aliyuncs.com"==config["host"]]
    require(len(hits)==1 and not hits[0]["custom_domain"],"Expected one native OSS target")
    b=hits[0]
    live=api("bucket-cors",b["name"])
    require(live["source"]=="live" and live.get("revision"),"Live CORS unavailable")
    old=live["rules"]
    def grants(r):
        return "PUT" in r["AllowedMethods"] and origin in r["AllowedOrigins"]
    print("Before: live rules %d; exact PUT origin present %s" % (len(old),any(map(grants, old))),file=sys.stderr)
    if not any(map(grants,old)):
        rule=dict(AllowedOrigins=[origin], AllowedMethods=["PUT"], AllowedHeaders=["Content-Type","x-oss-meta-upload-id"],
                  ExposeHeaders=["ETag"], MaxAgeSeconds=600)
        change = dict(backend=b["name"],action="create",revision=live["revision"],rule=rule)
        status,_,_ = request("POST","/ui/api/bucket-cors",json.dumps(change),auth)
        require(status==204, "OSS update HTTP %d" % status)
    after=api("bucket-cors",b["name"])
    require(after["source"]=="live" and all(r in after["rules"] for r in old) and
            any(map(grants,after["rules"])), "CORS readback failed")
    require(api("bucket-cors","@all")["revision"]==shared["revision"] and
            api("bucket-cors","@aliyun_oss")["revision"]==vendor["revision"],"Shared CORS changed")
    print("Saved exact PUT origin; earlier and shared rules unchanged",file=sys.stderr)
    print(json.dumps([dict(bucket=b["bucket"],region=b["region"],domain=b["custom_domain"],state="readback",
          live=after["source"],rules=after["rules"],shared=shared["rules"],vendor=vendor["rules"])]))
if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit(type(exc).__name__) from None
