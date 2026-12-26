"""Only aggregate checks in logs. No bucket names, hostnames, keys or origins."""
import http.client
import ipaddress
import json
import re
import socket
import sys
import urllib.parse
import uuid



def family(host):
    if not host:
        return "relative"
    for group, suffixes in {
        "CF Access": ["cloudflareaccess.com"],
        "S3 Center": ["s3-center.aiid.qzz.io", "s3-api.aiid.qzz.io"],
        "Alibaba OSS": ["aliyuncs.com", "aliyuncs.com.cn"],
        "Alibaba Cloud": ["aliyun.com", "alibabacloud.com", "aliyun-inc.com", "alibaba.com", "hichina.com"],
        "Alibaba CDN": ["w.kunlunsl.com","kunlunca.com","kunlunsl.com", "alikunlun.com","kunlunsl.cn","kunlunno.com","yundunwaf.com","alicdn.com"],
        "Google login": ["accounts.google.com"],
        "Cloudflare": ["cloudflare.com","pages.dev", "workers.dev", "cfargotunnel.com", "cloudflare.net"],
        "Tencent": ["tencent.com", "qcloud.com", "myqcloud.com", "dnsv1.com"],
        "domain verification": ["west.cn", "beian.miit.gov.cn","miit.gov.cn", "myhostadmin.net"]
    }.items():
        if any(host==s or host.endswith("."+s) for s in suffixes):
            return group
    return "other"


def analyze(host, native, origin, method):
    originhost = urllib.parse.urlparse(origin).hostname
    path = "/__objects/cors-check-"+uuid.uuid4().hex+".png"
    con = http.client.HTTPSConnection(host, timeout=10)
    try:
        headers = {"Origin":origin,"User-Agent":"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
                   "Sec-Fetch-Mode":"cors","Sec-Fetch-Site":"cross-site","Sec-Fetch-Dest":"empty","Accept":"*/*"}
        if method in ("OPTIONS","PUT-OPTIONS"):
            headers["Access-Control-Request-Method"]="GET" if method=="OPTIONS" else "PUT"
            headers["Access-Control-Request-Headers"]="range" if method=="OPTIONS" else "content-type,x-oss-meta-upload-id"
        con.request("OPTIONS" if method.endswith("OPTIONS") else "HEAD",path,headers=headers)
        res=con.getresponse()
        loc=urllib.parse.urlsplit(res.getheader("Location",""))
        name=loc.hostname
        server=res.getheader("Server","").lower()
        dest="same" if name==host else "bucket" if name==native else family(name)
        known=next((x for x in ["cloudflare","aliyunoss","tengine","nginx","openresty","envoy","amazon","apache","caddy","vercel","cloudfront","microsoft","gws"] if x in server),"other")
        hints=[x for x in ["login","oauth","callback","authorize","cdn-cgi","access","sso","auth","captcha","icp","beian","block","error","redirect","verify","waf","oss","index","domain","park","suspend","ban","deny","forbidden","warning","notfound","404","403"] if x in (loc.path+" "+(name or "")).lower()]
        print("Inspect", method, res.status, "server", known, "ACAO",bool(res.getheader("Access-Control-Allow-Origin")),
              "origin OSS",bool(res.getheader("x-oss-request-id")), "CF",bool(res.getheader("cf-ray")))
        if loc.geturl():
            print("Redirect",method, "destination",dest,"target-is-origin",name==originhost,"same-site",bool(name and name.split(".")[-2:]==host.split(".")[-2:]),
                  "path", "same" if loc.path==path else "root" if loc.path in ("","/") else "other",
                  "query",bool(loc.query),"markers", hints, "https", loc.scheme=="https")
    except Exception as exc:
        print("Inspect",method,type(exc).__name__)
    finally:
        con.close()


def check(b):
    raw = b["domain"]
    if not raw:
        return
    host = urllib.parse.urlparse(raw).hostname
    native = b["bucket"]+".oss-"+b["region"]+".aliyuncs.com"
    if not re.fullmatch("[a-z0-9.-]+",host) or not all(ipaddress.ip_address(row[4][0]).is_global for row in socket.getaddrinfo(host,443)):
        raise SystemExit("Invalid destination")
    dns=socket.gethostbyname_ex(host)[0]
    print("DNS destination", "native" if dns==native else "no alias" if dns==host else family(dns), "configured",family(host))
    for r in b["rules"][:1]:
        origin = r["AllowedOrigins"][0]
        if "*" in origin:
            continue
        print("Origin same as custom", urllib.parse.urlparse(origin).hostname==host)
        for method in ["OPTIONS","HEAD","PUT-OPTIONS"]:
            analyze(host,native,origin,method)


if __name__ == "__main__":
    try:
        buckets = main()
        print("OSS buckets:",len(buckets))
        for bucket in buckets:
            check(bucket)
    except Exception as exc:
        raise SystemExit(type(exc).__name__) from None
