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
    for path in ["/health/ready","/metrics"]:
        status,_,data=request("GET",path)
        report(path,status)
        if path=="/metrics":
            for line in data.decode().splitlines():
                if line.startswith("s3o_requests_total{") or (line.startswith("s3o_") and "{" in line and '503' in line.split("}")[0]):
                    if re.fullmatch(r's3o_[a-z_]+[{]([a-z_]+="[A-Z0-9]{1,12}",?)+[}] [0-9.e+]+',line):
                        report(line)
    pools=api("bucket-pools")
    report("policies",len(pools["tokens"]),"backends",len(pools["backends"]))
    for scope in ("@all","@cloudflare_r2","@aliyun_oss","@tencent_cos"):
        a=api("bucket-cors",scope)
        report(scope,"rules",len(a["rules"]),"states",dict(Counter(t["state"] for t in a["targets"])))
        for rule in a["rules"]:
            report(scope,"methods",[m for m in ["GET","HEAD","PUT","POST","DELETE"] if m in rule["AllowedMethods"]],"origins",len(rule["AllowedOrigins"]))
    for b in pools["backends"]:
        r=api("bucket-cors",b["name"])
        report("CORS",b["provider"],r["source"],len(r["rules"]),"paused",b.get("paused"),"free",b.get("admissible_bytes"))
    compose=["docker","compose","--env-file",".env","--env-file",".image.env"]
    for label in (service,"cloudflared","postgres"):
        cid=subprocess.check_output(compose+["ps","-q",label],cwd=root,text=True).strip()
        if not cid: continue
        info=json.loads(subprocess.check_output(["docker","inspect","--format","{{json .State}}",cid],text=True))
        report("service",label,"started",info["StartedAt"],info["Status"],"oom",info["OOMKilled"])
        lines=subprocess.check_output(["docker","logs","--timestamps","--since","8h","--tail","30000",cid],stderr=subprocess.STDOUT,timeout=25).decode(errors="replace").splitlines()
        groups=Counter()
        intervals=Counter()
        errors=Counter()
        fields=Counter()
        for line in lines:
            try:
                o=json.loads(line.split(" ",1)[1])
                if not isinstance(o,dict):o={}
            except Exception:
                o={}
            low=line.lower()
            status=str(o.get("status",o.get("status_code","")))
            if not status:
                m=re.search(r'(?:status|status_code|http_status|code)[= :"]+([1-5][0-9]{2})\b',low)
                if m:status=m.group(1)
            if status.isdigit() and len(status)==3:
                route=next((k for k in ["/v1/objects/presign","/v1/objects/delete","/v1/objects","/v1/uploads","/v1/multipart","/health","/ui/","/metrics","/admin/"] if k in low),"other")
                groups[route+" "+status]+=1
                if status[0]=="5": intervals[line[:13]]+=1
            for k in ("bucket_cors_pending","pool_settings_unavailable","token_settings_unavailable","access_settings_unavailable","connection refused","connection reset","unable to reach","context canceled","timeout","deadline exceeded","too many clients","circuit breaker","no space","out of memory","broken pipe","status=503","http 503","error 503","error 1033","database is unavailable","database connection","slowdown","accessdenied","cors.shared.changed","bucket.cors.changed","runtime error","panic","fatal","tunnel connection","error","warn"):
                if k in low:errors[k]+=1
            if re.match(r"^20[0-9][0-9]-",line):fields["structured" if o else "text"]+=1
        report(label,"rows",len(lines),"format",dict(fields),"route",groups.most_common(25))
        report(label,"5xxUTC",dict(intervals),"markers",dict(errors))
    query="""SELECT to_char(date_trunc('hour', created_at at time zone 'UTC'),'MM-DD HH24'), status, count(*)
             FROM upload_sessions WHERE created_at > now()-interval '8 hours' GROUP BY 1,2 ORDER BY 1,2"""
    q=subprocess.run(compose+["exec","-T","postgres","psql","-XAtq","-U","s3_center","-d","s3_center","-c",query],cwd=root,text=True,capture_output=True,timeout=12)
    report("sessions UTC",q.returncode, [v for v in q.stdout.splitlines() if re.fullmatch(r"[0-9 -]+[|][a-z_]+[|][0-9]+",v)])

if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("HEALTH "+type(exc).__name__) from None
