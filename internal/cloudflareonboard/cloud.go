package cloudflareonboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/backendmanage"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/aliyun/alibaba-cloud-sdk-go/sdk"
	"github.com/aliyun/alibaba-cloud-sdk-go/sdk/requests"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	cam "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cam/v20190116"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	cos "github.com/tencentyun/cos-go-sdk-v5"
)

type cloudGrant struct{ ID, Secret, Token string }

var errDiscovery = errors.New("无法发现存储桶，请检查引导凭据及列桶权限")
var cloudAccount = regexp.MustCompile("^(oss|cos)-[0-9]{4,22}$")

// Called with the session lock held. Network I/O runs without the lock.
func (s *Service) discoverCloudLocked(ctx context.Context, item *session, raw string) error {
	var g cloudGrant
	if len(raw) > 12000 || json.Unmarshal([]byte(raw), &g) != nil || g.ID == "" || g.Secret == "" {
		s.mu.Unlock()
		return errDiscovery
	}
	item.Status = "discovering"
	s.mu.Unlock()
	a, e := discover(ctx, s.httpClient(item.ProxyURL), item.Provider, g)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(s.now())
	if s.sessions[item.ID] != item {
		return errors.New("authorization expired")
	}
	if e != nil || !cloudAccount.MatchString(a.ID) || len(a.Buckets) == 0 || item.ExpectedAccountID != "" && a.ID != item.ExpectedAccountID {
		item.Status = "waiting_authorization"
		item.LastError = errDiscovery.Error()
		return errDiscovery
	}
	a.Name = item.IdentityLabel
	item.Accounts = []Account{a}
	item.Status = "authorized"
	item.AccessToken = raw
	item.LastError = ""
	delete(s.reportTokens, item.ReportToken)
	return nil
}

func discover(ctx context.Context, h *http.Client, provider string, g cloudGrant) (Account, error) {
	var a Account
	if provider == config.OSS {
		client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").WithCredentialsProvider(credentials.NewStaticCredentialsProvider(g.ID, g.Secret, g.Token)).WithHttpClient(h))
		q := &oss.ListBucketsRequest{}
		for {
			v, e := client.ListBuckets(ctx, q)
			if e != nil || v.Owner == nil {
				return a, errDiscovery
			}
			a.ID = "oss-" + oss.ToString(v.Owner.ID)
			for _, b := range v.Buckets {
				region := strings.TrimPrefix(firstNonEmpty(oss.ToString(b.Region), oss.ToString(b.Location)), "oss-")
				a.Buckets = append(a.Buckets, Bucket{Name: oss.ToString(b.Name), Location: region})
			}
			if !v.IsTruncated {
				break
			}
			if v.NextMarker == nil || oss.ToString(v.NextMarker) == oss.ToString(q.Marker) {
				return a, errDiscovery
			}
			q.Marker = v.NextMarker
		}
	} else {
		c := *h
		c.Transport = &cos.AuthorizationTransport{SecretID: g.ID, SecretKey: g.Secret, SessionToken: g.Token, Transport: h.Transport}
		client := cos.NewClient(nil, &c)
		q := &cos.ServiceGetOptions{}
		for {
			v, _, e := client.Service.Get(ctx, q)
			if e != nil {
				return a, errDiscovery
			}
			for _, b := range v.Buckets {
				i := strings.LastIndexByte(b.Name, '-')
				if i <= 0 {
					continue
				}
				id := "cos-" + b.Name[i+1:]
				if a.ID != "" && a.ID != id {
					return a, errDiscovery
				}
				a.ID = id
				a.Buckets = append(a.Buckets, Bucket{Name: b.Name, Location: b.Region})
			}
			if !v.IsTruncated {
				break
			}
			if v.NextMarker == "" || q.Marker == v.NextMarker {
				return a, errDiscovery
			}
			q.Marker = v.NextMarker
		}
	}
	return a, nil
}

type rollback []func() error

func (r *rollback) add(f func() error) { *r = append(*r, f) }

func (r rollback) undo() error {
	var e error
	for i := len(r) - 1; i >= 0; i-- {
		e = errors.Join(e, r[i]())
	}
	return e
}

var errProvision = errors.New("创建桶级身份失败，请检查引导权限和云账号配额")

func (s *Service) provisionCloud(ctx context.Context, item *session, request CompleteRequest, a Account, b Bucket, name string) (backendmanage.View, error) {
	var g cloudGrant
	var v backendmanage.View
	var undo rollback
	user, e := randomID("s3c-", 10)
	if e == nil {
		e = json.Unmarshal([]byte(item.AccessToken), &g)
	}
	h := s.httpClient(item.ProxyURL)
	var key cloudGrant
	if e == nil {
		if item.Provider == config.OSS {
			key, e = grantRAM(ctx, h, g, user, a.ID[4:], b, &undo)
		} else {
			key, e = grantCAM(ctx, h, g, user, a.ID[4:], b, &undo)
		}
		if e != nil {
			e = errProvision
		}
	}
	if e == nil {
		v, e = s.createProvisionedAfterActivation(ctx, &backendmanage.CreateRequest{
			Provider: item.Provider, Region: b.Location, AccountID: a.ID, Name: name, AccountLabel: a.Name, Bucket: b.Name,
			ProxyURL: item.ProxyURL, WarningPercent: request.WarningPercent, QuotaBytes: request.QuotaBytes, CustomDomain: request.CustomDomain,
			AccessKeyID: key.ID, SecretAccessKey: key.Secret,
		}, backendmanage.Connection{IdentityID: item.IdentityID, ProfileID: item.ProfileID, AuthMode: "cloud_connector", AuthorizedAt: s.now()})
	}
	if e != nil && undo.undo() != nil {
		e = fmt.Errorf("回收未完成，请检查云端身份和策略 %s", user)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e != nil {
		item.Status = "authorized"
		item.LastError = e.Error()
		return v, e
	}
	item.Status = "complete"
	item.Result = &v
	item.AccessToken = ""
	item.LastError = ""
	if g.Token == "" {
		item.LastError = "已接入，请在云平台撤销本次使用的引导密钥"
	}
	return v, nil
}

func grantRAM(ctx context.Context, h *http.Client, g cloudGrant, user, uid string, b Bucket, undo *rollback) (key cloudGrant, err error) {
	var client *sdk.Client
	if g.Token != "" {
		client, err = sdk.NewClientWithStsToken("cn-hangzhou", g.ID, g.Secret, g.Token)
	} else {
		client, err = sdk.NewClientWithAccessKey("cn-hangzhou", g.ID, g.Secret)
	}
	if err != nil {
		return
	}
	client.SetTransport(h.Transport)
	call := func(action string, params map[string]string, out any) error {
		q := requests.NewCommonRequest()
		q.Scheme = "https"
		q.Method = "POST"
		q.Domain = "ram.aliyuncs.com"
		q.Version = "2015-05-01"
		q.ApiName = action
		q.Product = "Ram"
		q.SetReadTimeout(20 * time.Second)
		q.SetConnectTimeout(10 * time.Second)
		for k, v := range params {
			q.QueryParams[k] = v
		}
		resp, e := client.ProcessCommonRequest(q)
		if e != nil {
			return errProvision
		}
		if out != nil {
			return json.Unmarshal(resp.GetHttpContentBytes(), out)
		}
		return nil
	}
	who := map[string]string{"UserName": user}
	if err = call("CreateUser", who, nil); err != nil {
		return
	}
	undo.add(func() error { return call("DeleteUser", who, nil) })
	resource := "acs:oss:*:" + uid + ":" + b.Name
	doc, _ := json.Marshal(map[string]any{"Version": "1", "Statement": []any{
		map[string]any{"Effect": "Allow", "Resource": []string{resource}, "Action": []string{"oss:GetBucketInfo", "oss:GetBucketCors", "oss:PutBucketCors", "oss:DeleteBucketCors"}},
		map[string]any{"Effect": "Allow", "Resource": []string{resource + "/*"}, "Action": []string{"oss:PutObject", "oss:GetObject", "oss:DeleteObject", "oss:AbortMultipartUpload", "oss:ListParts"}},
	}})
	if err = call("CreatePolicy", map[string]string{"PolicyName": user, "PolicyDocument": string(doc)}, nil); err != nil {
		return
	}
	undo.add(func() error { return call("DeletePolicy", map[string]string{"PolicyName": user}, nil) })
	link := map[string]string{"UserName": user, "PolicyName": user, "PolicyType": "Custom"}
	if err = call("AttachPolicyToUser", link, nil); err != nil {
		return
	}
	undo.add(func() error { return call("DetachPolicyFromUser", link, nil) })
	var res struct {
		AccessKey struct{ AccessKeyId, AccessKeySecret string }
	}
	if err = ctx.Err(); err != nil {
		return
	}
	if err = call("CreateAccessKey", who, &res); err != nil {
		return
	}
	key = cloudGrant{ID: res.AccessKey.AccessKeyId, Secret: res.AccessKey.AccessKeySecret}
	undo.add(func() error {
		return call("DeleteAccessKey", map[string]string{"UserName": user, "UserAccessKeyId": key.ID}, nil)
	})
	if key.ID == "" || key.Secret == "" {
		err = errProvision
	}
	return
}

func grantCAM(ctx context.Context, h *http.Client, g cloudGrant, user, appid string, b Bucket, undo *rollback) (cloudGrant, error) {
	client, e := cam.NewClient(common.NewTokenCredential(g.ID, g.Secret, g.Token), "", profile.NewClientProfile())
	if e != nil {
		return cloudGrant{}, errProvision
	}
	client.WithHttpTransport(h.Transport)
	q := cam.NewAddUserRequest()
	q.Name = &user
	q.ConsoleLogin = common.Uint64Ptr(0)
	q.UseApi = common.Uint64Ptr(1)
	resp, e := client.AddUserWithContext(ctx, q)
	if e != nil {
		return cloudGrant{}, errProvision
	}
	undo.add(func() error {
		del := cam.NewDeleteUserRequest()
		del.Name = &user
		del.Force = common.Uint64Ptr(1)
		_, e := client.DeleteUser(del)
		return e
	})
	u := resp.Response
	if u == nil || u.Uin == nil || u.SecretId == nil || u.SecretKey == nil {
		return cloudGrant{}, errProvision
	}
	resource := "qcs::cos:" + b.Location + ":uid/" + appid + ":" + b.Name
	doc, _ := json.Marshal(map[string]any{"version": "2.0", "statement": []any{
		map[string]any{"effect": "allow", "resource": []string{resource + "/*"}, "action": []string{"name/cos:HeadBucket", "name/cos:GetBucketCORS", "name/cos:PutBucketCORS", "name/cos:DeleteBucketCORS"}},
		map[string]any{"effect": "allow", "resource": []string{resource + "/*"}, "action": []string{"name/cos:HeadObject", "name/cos:GetObject", "name/cos:PutObject", "name/cos:DeleteObject", "name/cos:InitiateMultipartUpload", "name/cos:UploadPart", "name/cos:CompleteMultipartUpload", "name/cos:AbortMultipartUpload", "name/cos:ListParts"}},
	}})
	create := cam.NewCreatePolicyRequest()
	create.PolicyName = &user
	create.PolicyDocument = common.StringPtr(string(doc))
	create.Description = common.StringPtr("S3 Center " + b.Name)
	pol, e := client.CreatePolicyWithContext(ctx, create)
	if e != nil || pol.Response == nil || pol.Response.PolicyId == nil {
		return cloudGrant{}, errProvision
	}
	id := pol.Response.PolicyId
	undo.add(func() error {
		del := cam.NewDeletePolicyRequest()
		del.PolicyId = []*uint64{id}
		_, e := client.DeletePolicy(del)
		return e
	})
	attach := cam.NewAttachUserPolicyRequest()
	attach.PolicyId = id
	attach.AttachUin = u.Uin
	if _, e = client.AttachUserPolicyWithContext(ctx, attach); e != nil {
		return cloudGrant{}, errProvision
	}
	undo.add(func() error {
		d := cam.NewDetachUserPolicyRequest()
		d.PolicyId = id
		d.DetachUin = u.Uin
		_, e := client.DetachUserPolicy(d)
		return e
	})
	return cloudGrant{ID: *u.SecretId, Secret: *u.SecretKey}, nil
}
