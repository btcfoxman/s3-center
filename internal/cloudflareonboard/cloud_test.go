package cloudflareonboard

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/config"
)

type mockCloudTransport func(*http.Request) (*http.Response, error)

func (f mockCloudTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIsolatedCloudProvisioning(t *testing.T) {
	for _, tc := range []struct{ provider, prefix, region, host string }{
		{config.OSS, "oss-", "cn-hangzhou", "ram.console.aliyun.com"},
		{config.COS, "cos-", "ap-guangzhou", "console.cloud.tencent.com"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			fixture := newCloudflareFixture(t)
			backends := &fakeBackends{createErr: errProvision}
			var actions []string
			client := &http.Client{Transport: mockCloudTransport(func(r *http.Request) (*http.Response, error) {
				data := ""
				ct := "application/json"
				switch r.URL.Hostname() {
				case "oss-cn-hangzhou.aliyuncs.com", "service.cos.myqcloud.com":
					ct = "application/xml"
					data = `<ListAllMyBucketsResult><Owner><ID>12345678</ID></Owner><Buckets><Bucket><Name>media-12345678</Name><Location>` + tc.region + `</Location></Bucket></Buckets></ListAllMyBucketsResult>`
				case "ram.aliyuncs.com":
					actions = append(actions, r.URL.Query().Get("Action"))
					if r.URL.Query().Get("Action") == "CreateAccessKey" {
						data = `{"AccessKey":{"AccessKeyId":"derived","AccessKeySecret":"derived-secret"}}`
					} else {
						data = "{}"
					}
				case "cam.tencentcloudapi.com":
					actions = append(actions, r.Header.Get("X-TC-Action"))
					data = `{"Response":{"Uin":12345678,"SecretId":"derived","SecretKey":"derived-secret","PolicyId":121,"RequestId":"demo"}}`
				default:
					t.Errorf("unexpected host %s", r.URL.Hostname())
					return nil, errDiscovery
				}
				return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(data)), Request: r, ContentLength: int64(len(data))}, nil
			})}
			s := newTestService(t, fixture, backends, func(string) *http.Client { return client })
			start, e := s.Start(t.Context(), StartRequest{Provider: tc.provider, IdentityLabel: "test"})
			if e != nil {
				t.Fatal(e)
			}
			p, e := s.ConsumeConnectorTicket(start.ConnectorTicket)
			if e != nil || !strings.HasPrefix(p.ProfileID, tc.prefix) || !strings.Contains(p.AuthorizationURL, tc.host) {
				t.Fatal("unexpected profile", e)
			}
			e = s.ReportConnector(t.Context(), &ConnectorReport{Token: p.ReportToken, ConnectorVersion: ConnectorProtocolVersion, Status: "bootstrap_token", BootstrapToken: `{"ID":"temporary","Secret":"test-key","Token":"temporary-token"}`})
			if e != nil {
				t.Fatal(e)
			}
			request := CompleteRequest{SessionID: start.Session.ID, AccountID: tc.prefix + "12345678", Bucket: "media-12345678"}
			request.StoreOSSKey = true
			if _, e = s.Complete(t.Context(), request); e == nil || len(actions) != 0 || backends.createCalls != 0 {
				t.Fatal("STS and non-OSS credentials cannot be persisted")
			}
			request.StoreOSSKey = false
			_, e = s.Complete(t.Context(), request)
			expected := []string{"CreateUser", "CreatePolicy", "AttachPolicyToUser", "CreateAccessKey", "DeleteAccessKey", "DetachPolicyFromUser", "DeletePolicy", "DeleteUser"}
			if tc.provider == config.COS {
				expected = []string{"AddUser", "CreatePolicy", "AttachUserPolicy", "DetachUserPolicy", "DeletePolicy", "DeleteUser"}
			}
			if e == nil || !slices.Equal(actions, expected) {
				t.Fatal("failed provisioning must roll back", actions, e)
			}
			backends.createErr = nil
			_, e = s.Complete(t.Context(), request)
			if e != nil {
				t.Fatal(e)
			}
			if backends.request == nil || backends.request.AccessKeyID != "derived" || backends.request.Region != tc.region || backends.connection.ProfileID != p.ProfileID || s.sessions[start.Session.ID].AccessToken != "" {
				t.Fatal("invalid credential or profile")
			}
		})
	}
}

func TestOSSOnlyKeyRequiresConsent(t *testing.T) {
	fixture := newCloudflareFixture(t)
	backends := &fakeBackends{}
	calls := 0
	client := &http.Client{Transport: mockCloudTransport(func(r *http.Request) (*http.Response, error) {
		code, ct := 200, "application/xml"
		data := `<ListAllMyBucketsResult><Owner><ID>12345678</ID></Owner><Buckets><Bucket><Name>images</Name><Location>oss-cn-hangzhou</Location></Bucket></Buckets></ListAllMyBucketsResult>`
		switch r.URL.Hostname() {
		case "oss-cn-hangzhou.aliyuncs.com":
		case "ram.aliyuncs.com":
			calls++
			if r.URL.Query().Get("Action") != "CreateUser" {
				t.Fatal("unexpected RAM operation")
			}
			code, ct = 403, "application/json"
			data = `{"Code":"NoPermission","RequestId":"88F1BB44-0000-1111-2222-000012345678","Message":"private-message sample-secret"}`
		default:
			t.Fatal("unexpected upstream")
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(data)), Request: r, ContentLength: int64(len(data))}, nil
	})}
	svc := newTestService(t, fixture, backends, func(string) *http.Client { return client })
	ctx := t.Context()
	start, err := svc.Start(ctx, StartRequest{Provider: config.OSS, IdentityLabel: "app"})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := svc.ConsumeConnectorTicket(start.ConnectorTicket)
	if err != nil {
		t.Fatal(err)
	}
	err = svc.ReportConnector(ctx, &ConnectorReport{Token: ticket.ReportToken, ConnectorVersion: ConnectorProtocolVersion, Status: "bootstrap_token", BootstrapToken: `{"ID":"sample-id","Secret":"sample-secret"}`})
	if err != nil {
		t.Fatal(err)
	}
	req := CompleteRequest{SessionID: start.Session.ID, AccountID: "oss-12345678", Bucket: "images"}
	_, err = svc.Complete(ctx, req)
	if err == nil || !strings.Contains(err.Error(), "ram:CreateUser") || !strings.Contains(err.Error(), "NoPermission") || calls != 1 || backends.createCalls != 0 {
		t.Fatal("expected safe operation error without automatic persistence", err)
	}
	view, err := svc.Status(req.SessionID)
	data, _ := json.Marshal(view)
	if err != nil || !view.CanStoreOSSKey || strings.Contains(string(data), "sample-") || strings.Contains(string(data), "private-message") {
		t.Fatal("unsafe retry response")
	}
	req.StoreOSSKey = true
	req.Bucket = "not-discovered"
	if _, err = svc.Complete(ctx, req); err == nil || backends.createCalls != 0 {
		t.Fatal("undiscovered bucket")
	}
	req.Bucket = "images"
	if _, err = svc.Complete(ctx, req); err != nil {
		t.Fatal(err)
	}
	saved := backends.request
	if calls != 1 || backends.createCalls != 1 || saved.Region != "cn-hangzhou" || saved.AccessKeyID != "sample-id" || saved.SecretAccessKey != "sample-secret" || backends.connection.ProfileID != ticket.ProfileID {
		t.Fatal("should use existing key and discovery without calling RAM")
	}
	view, err = svc.Status(req.SessionID)
	if err != nil || view.Status != "complete" || view.Error != "" || view.CanStoreOSSKey || svc.sessions[req.SessionID].AccessToken != "" {
		t.Fatal("expected cleared session without revocation warning")
	}
	if _, err = svc.Complete(ctx, req); err == nil {
		t.Fatal("session replay")
	}
}
