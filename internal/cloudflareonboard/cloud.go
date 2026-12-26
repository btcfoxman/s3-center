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
	sdkerrors "github.com/aliyun/alibaba-cloud-sdk-go/sdk/errors"
	"github.com/aliyun/alibaba-cloud-sdk-go/sdk/requests"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	cam "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cam/v20190116"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	cos "github.com/tencentyun/cos-go-sdk-v5"
)

type cloudGrant struct{ ID, Secret, Token string }

func (g cloudGrant) canPersist() bool {
	return g.ID != "" && g.Secret != "" && g.Token == "" && !strings.HasPrefix(strings.ToUpper(g.ID), "STS.")
}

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
	item.CanStoreOSSKey = item.Provider == config.OSS && g.canPersist()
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
	var user string
	var key cloudGrant
	e := json.Unmarshal([]byte(item.AccessToken), &g)
	switch {
	case e != nil:
		e = errDiscovery
	case request.StoreOSSKey:
		// The dashboard must explicitly opt in for this submission. Never fall
		// back to storing a bootstrap credential when provisioning fails.
		if item.Provider != config.OSS || !item.CanStoreOSSKey || !g.canPersist() {
			e = errors.New("OSS 长期密钥不可用，请重新导入")
		} else {
			key = g
		}
	default:
		user, e = randomID("s3c-", 10)
		if e == nil {
			h := s.httpClient(item.ProxyURL)
			if item.Provider == config.OSS {
				key, e = grantRAM(ctx, h, g, user, a.ID[4:], b, &undo)
			} else {
				key, e = grantCAM(ctx, h, g, user, a.ID[4:], b, &undo)
			}
		}
	}
	if e == nil {
		def := &backendmanage.CreateRequest{
			Provider: item.Provider, Region: b.Location, AccountID: a.ID, Name: name, AccountLabel: a.Name, Bucket: b.Name,
			ProxyURL: item.ProxyURL, WarningPercent: request.WarningPercent, QuotaBytes: request.QuotaBytes, CustomDomain: request.CustomDomain,
			AccessKeyID: key.ID, SecretAccessKey: key.Secret,
		}
		conn := backendmanage.Connection{IdentityID: item.IdentityID, ProfileID: item.ProfileID, AuthMode: "cloud_connector", AuthorizedAt: s.now()}
		if request.StoreOSSKey {
			// No newly minted IAM credentials to wait for.
			v, e = s.backends.CreateProvisioned(ctx, def, conn)
			var status httpStatusError
			if errors.As(e, &status) && status.HTTPStatusCode() == http.StatusForbidden {
				e = errors.New("OSS 拒绝访问所选桶，请检查该 RAM 用户的 oss:GetBucketInfo 权限及桶策略")
			}
		} else {
			v, e = s.createProvisionedAfterActivation(ctx, def, conn)
		}
	}
	if e != nil && undo.undo() != nil {
		e = fmt.Errorf("%w。回收未完成，请检查云端身份和策略 %s", e, user)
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
	if g.Token == "" && !request.StoreOSSKey {
		item.LastError = "已接入，请在云平台撤销本次使用的引导密钥"
	}
	return v, nil
}

var ramCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,79}$`)
var ramRequestID = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// Never surface the SDK error text. It can include the signed URL, response
// headers, identifying access-denied details or proxy credentials.
func ramFailure(action string, cause error) error {
	var se *sdkerrors.ServerError
	if !errors.As(cause, &se) {
		return fmt.Errorf("ram:%s 调用失败，请检查到 ram.aliyuncs.com 的网络与代理", action)
	}
	detail := fmt.Sprintf("HTTP %d", se.HttpStatus())
	code := se.ErrorCode()
	if ramCode.MatchString(code) {
		detail += "，" + code
	}
	if ramRequestID.MatchString(se.RequestId()) {
		detail += "，RequestId " + se.RequestId()
	}
	hint := "请结合错误码检查 RAM 配置"
	switch {
	case strings.Contains(code, "Quota") || strings.HasPrefix(code, "LimitExceeded"):
		hint = "请检查 RAM 用户、策略和密钥配额"
	case strings.Contains(code, "SecurityToken") || strings.Contains(code, "AccessKeyId"):
		hint = "请检查引导凭据和 STS 有效期"
	case se.HttpStatus() == 403 || strings.Contains(code, "Denied") || strings.Contains(code, "Forbidden"):
		hint = "请核对引导身份的 RAM 权限。只有 OSS 权限时，请选择使用已有 OSS 密钥"
	}
	return fmt.Errorf("ram:%s 失败（%s）。%s", action, detail, hint)
}

func grantRAM(ctx context.Context, h *http.Client, g cloudGrant, user, uid string, b Bucket, undo *rollback) (key cloudGrant, err error) {
	var client *sdk.Client
	if g.Token != "" {
		client, err = sdk.NewClientWithStsToken("cn-hangzhou", g.ID, g.Secret, g.Token)
	} else {
		client, err = sdk.NewClientWithAccessKey("cn-hangzhou", g.ID, g.Secret)
	}
	if err != nil {
		return key, errors.New("RAM 客户端初始化失败，请检查引导凭据")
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
			return ramFailure(action, e)
		}
		if out != nil && json.Unmarshal(resp.GetHttpContentBytes(), out) != nil {
			return fmt.Errorf("ram:%s 响应格式异常", action)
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
		err = errors.New("ram:CreateAccessKey 未返回完整密钥")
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
