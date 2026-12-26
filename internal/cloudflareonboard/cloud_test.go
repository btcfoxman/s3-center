package cloudflareonboard

import (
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
