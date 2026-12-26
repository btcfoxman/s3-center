"""Only aggregate checks in logs. No bucket names, hostnames, keys or origins."""
import http.client
import ipaddress
import json
import re
import socket
import sys
import urllib.parse
import uuid

from collections import Counter


def options(host, origin, method, headers):
    con = http.client.HTTPSConnection(host, timeout=7)
    try:
        request = {"Origin":origin, "Access-Control-Request-Method":method}
        if headers:
            request["Access-Control-Request-Headers"] = ",".join(headers)
        con.request("OPTIONS", "/__objects/cors-check-"+uuid.uuid4().hex, headers=request)
        res = con.getresponse()
        def fields(key):
            return {s.strip().lower() for s in res.getheader("Access-Control-"+key, "").split(",")}
        valid = (200 <= res.status < 300 and res.getheader("Access-Control-Allow-Origin") in ("*", origin)
                 and method.lower() in fields("Allow-Methods")
                 and (set(headers) <= fields("Allow-Headers") or "*" in fields("Allow-Headers")))
        return str(res.status) + (" PASS" if valid else " BLOCK")
    except Exception as exc:
        return type(exc).__name__
    finally:
        con.close()


def canonical(rule):
    return tuple(tuple(sorted(v.lower() for v in rule.get(key) or []))
                 for key in ["AllowedOrigins","AllowedMethods","AllowedHeaders","ExposeHeaders"])


def check(b):
    rules = b["rules"]
    expected = b["shared"] + b["vendor"]
    print("OSS audit: source=%s state=%s rules=%d global=%d vendor=%d exact-matches=%d custom-domain=%s" %
          (b["live"], b["state"], len(rules), len(b["shared"]), len(b["vendor"]),
           sum(canonical(r) in [canonical(x) for x in rules] for r in expected), bool(b["domain"])))
    origins = set()
    for i,rule in enumerate(rules):
        allowed = rule.get("AllowedOrigins") or []
        headers = set(s.lower() for s in rule.get("AllowedHeaders") or [])
        exposed = set(s.lower() for s in rule.get("ExposeHeaders") or [])
        methods = [m for m in ["GET","HEAD","PUT","POST","DELETE"] if m in rule["AllowedMethods"]]
        print("OSS rule", i+1, "methods", methods, "origins", len(allowed), "wildcards",sum("*" in s for s in allowed),
              "headers", sorted(headers & {"range","*","content-type","x-oss-meta-upload-id","x-amz-meta-upload-id"}),
              "expose-etag", "etag" in exposed, "max-age", rule.get("MaxAgeSeconds"))
        origins.update(allowed)
    origins.update(o for r in expected for o in r["AllowedOrigins"])
    native = b["bucket"]+".oss-"+b["region"]+".aliyuncs.com"
    hosts = [("native",native)]
    cases = [("GET",[]),("GET",["range"]),("HEAD",[]),("PUT",["content-type","x-oss-meta-upload-id"]),("PUT",["content-type"]),("PUT",[])]
    for label,host in hosts:
        if not re.fullmatch("[a-z0-9.-]+",host) or not all(ipaddress.ip_address(row[4][0]).is_global for row in socket.getaddrinfo(host,443)):
            raise SystemExit("Invalid destination")
        for method,headers in cases:
            results = Counter()
            selected = {o for r in rules if method in r["AllowedMethods"] for o in r["AllowedOrigins"]}
            for origin in sorted(selected)[:12]:
                origin = "https://cors-check.invalid" if origin == "*" else origin.replace("*","cors-check")
                results[options(host,origin,method,headers)] += 1
            print("Preflight",label,method,headers,dict(results))
            if results["200 PASS"] != len(selected):
                raise SystemExit("Preflight failed")
        control = options(host,"https://s3c-control.invalid","PUT",["content-type","x-oss-meta-upload-id"])
        print("Control unrelated origin PUT", label, control)
        if control != "403 BLOCK":
            raise SystemExit("Unexpected control response")


if __name__ == "__main__":
    try:
        buckets = json.load(sys.stdin)
        print("OSS buckets:",len(buckets))
        for bucket in buckets:
            check(bucket)
    except Exception as exc:
        raise SystemExit(type(exc).__name__) from None
