"""Aggregate production availability. Never emit raw log, credential or path data."""
import re
from collections import Counter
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

    def report(*fields):
        print("HEALTH", *fields, flush=True)
    def api(route, target=None):
        payload=json.dumps({"action":"read","backend":target}) if target else None
        status,_,data=request("POST" if target else "GET","/ui/api/"+route,payload,auth)
        if status!=200:
            raise SystemExit("HEALTH dashboard failure HTTP %d"%status)
        return json.loads(data)
    import uuid,datetime
    pools=api("bucket-pools")
    policy=api("bucket-cors","@all")
    def local(ts):
        dt=datetime.datetime.fromisoformat(ts[:19]).replace(tzinfo=datetime.timezone.utc)
        return dt.astimezone(datetime.timezone(datetime.timedelta(hours=8))).strftime("%m-%d %Hh%Mm%Ss")
    for line in subprocess.check_output(["docker","logs","--timestamps","--since","8h","--tail","30000",container],stderr=subprocess.STDOUT,timeout=20).decode(errors="replace").splitlines():
        if "cors.shared.changed" in line:
            msg=json.loads(line.split(" ",1)[1])
            report("shared change Taipei",local(line),next((a for a in ("create","update","delete") if a in msg.values()),"changed"))
    for i,rule in enumerate(policy["rules"]):
        report("global rule",i+1,"methods", [m for m in ["GET","HEAD","PUT"] if m in rule["AllowedMethods"]],
               "wildcard",any("*" in o for o in rule["AllowedOrigins"]),
               "range",rule.get("AllowedHeaders")==["Range"],"etag","etag" in [h.lower() for h in rule.get("ExposeHeaders") or []])
    for idx,b in enumerate(pools["backends"]):
        if b["provider"]!="cloudflare_r2":continue
        actual=api("bucket-cors",b["name"])
        report("R2",idx,"snapshot time Taipei",local(actual["observed_at"]) if actual.get("observed_at") else "none")
        for i,rule in enumerate(policy["rules"]):
            status,_,raw=request("POST","/ui/api/bucket-cors",json.dumps(dict(action="check_browser_read",backend=b["name"],rule=rule)),auth)
            passed=status==200 and json.loads(raw).get("verified") is True
            matches=sum(any(o in r["AllowedOrigins"] for r in actual["rules"]) for o in rule["AllowedOrigins"])
            report("R2",idx,"rule",i+1,"exact origin in snapshot",matches,"browser read verified",passed,"check status",status)
    keys={"production":"DIRECT_UPLOAD_TOKEN","lib2api":"S3_CENTER_TOKEN_LIB2API","ai-print3d":"S3_CENTER_TOKEN_PRINT3D"}
    for idx,t in enumerate(pools["tokens"]):
        if t["pools"]!=["r2-only"] or t["name"] not in keys or "uploads:write" not in t["scopes"]:continue
        bearer={"Authorization":"Bearer "+env[keys[t["name"]]],"Content-Type":"application/json","Idempotency-Key":str(uuid.uuid4())}
        obj=dict(bucket="assets",key=(t["prefixes"] or [""])[0]+"availability-"+uuid.uuid4().hex+".bin",size=1,content_type="application/octet-stream")
        status,_,raw=request("POST","/v1/uploads",json.dumps(obj),bearer)
        code=json.loads(raw).get("error",{}).get("code")
        report("R2 policy",idx,"upload grant HTTP",status,code if code in ["bucket_cors_pending","access_settings_unavailable","token_settings_unavailable","pool_settings_unavailable","insufficient_capacity"] else "-")
        if status==201:
            report("cancelled HTTP",request("DELETE","/v1/uploads/"+json.loads(raw)["id"],headers=bearer)[0])
        params=urllib.parse.urlencode(dict(bucket="assets",prefix=(t["prefixes"] or [""])[0],max_keys=1))
        if "objects:list" in t["scopes"]:
            report("R2 policy",idx,"listing HTTP",request("GET","/v1/objects?"+params,headers=bearer)[0])
if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("HEALTH "+type(exc).__name__) from None
