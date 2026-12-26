package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

const OSS = "aliyun_oss"
const COS = "tencent_cos"

var cloudRegion = regexp.MustCompile("^[a-z][a-z0-9-]{1,48}[a-z0-9]$")
var cloudBucket = regexp.MustCompile("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$")
var cloudID = regexp.MustCompile("^[0-9]{4,22}$")
var dnsLabel = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

func normalizeCloud(b *BackendConfig) error {
	if b.Provider != OSS && b.Provider != COS {
		return nil
	}
	if !cloudRegion.MatchString(b.Region) || !cloudBucket.MatchString(b.Bucket) {
		return fmt.Errorf("invalid cloud region or bucket")
	}
	prefix := "oss-"
	b.Endpoint = "https://oss-" + b.Region + ".aliyuncs.com"
	if b.Provider == COS {
		prefix = "cos-"
		i := strings.LastIndexByte(b.Bucket, '-')
		if i < 1 {
			return fmt.Errorf("COS bucket must include APPID")
		}
		if b.AccountID == "" {
			b.AccountID = b.Bucket[i+1:]
		}
		b.Endpoint = "https://cos." + b.Region + ".myqcloud.com"
	}
	id := strings.TrimPrefix(b.AccountID, prefix)
	if !cloudID.MatchString(id) || b.Provider == COS && !strings.HasSuffix(b.Bucket, "-"+id) {
		return fmt.Errorf("invalid cloud account ID or APPID")
	}
	b.AccountID = prefix + id
	if b.CredentialSource != CredentialSourceStatic {
		return fmt.Errorf("cloud bucket requires static bucket credentials")
	}
	if b.CustomDomain != "" {
		b.CustomDomain = strings.ToLower(strings.TrimSuffix(b.CustomDomain, "/"))
		u, e := url.Parse(b.CustomDomain)
		if e != nil || u.Scheme != "https" || b.CustomDomain != "https://"+u.Hostname() || net.ParseIP(u.Hostname()) != nil || !strings.Contains(u.Hostname(), ".") {
			return fmt.Errorf("custom domain requires an HTTPS origin")
		}
		for _, label := range strings.Split(u.Hostname(), ".") {
			if !dnsLabel.MatchString(label) {
				return fmt.Errorf("invalid domain")
			}
		}
	}
	b.BillingPolicy = "metered"
	b.ForcePathStyle = false
	return nil
}
