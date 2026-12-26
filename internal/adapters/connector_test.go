package adapters

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/admin"
)

var connectRefresh = time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)

// connectServer answers the connection RPCs; name tells tracker and code host apart.
type connectServer struct {
	pluginv1.UnimplementedTrackerAdapterServer
	name        string
	completeErr error
	disconnects [][]byte
	fields      []*pluginv1.ConnectField
	gotFields   map[string]string
	gotHook     *pluginv1.HandleWebhookRequest
	hookErr     error
	connHooks   bool     // supports_connection_webhooks
	appHooks    bool     // supports_app_webhooks
	needsCred   bool     // HandleWebhook answers needs_credential
	webhookURLs []string // webhook_url of CompleteConnect and RefreshCredential requests
}

func (s *connectServer) HandleWebhook(_ context.Context, r *pluginv1.HandleWebhookRequest) (*pluginv1.TrackerWebhookResponse, error) {
	s.gotHook = r
	if s.hookErr != nil {
		return nil, s.hookErr
	}
	return &pluginv1.TrackerWebhookResponse{Events: []*pluginv1.TrackerEvent{{ExternalId: s.name}}, ExternalId: "ext-" + s.name,
		NeedsCredential: s.needsCred}, nil
}

func (s *connectServer) GetCapabilities(context.Context, *pluginv1.GetCapabilitiesRequest) (*pluginv1.Capabilities, error) {
	return &pluginv1.Capabilities{ContractVersion: contractVersion, AdapterName: s.name, ConnectFields: s.fields,
		SupportsConnectionWebhooks: s.connHooks, SupportsAppWebhooks: s.appHooks}, nil
}

func (s *connectServer) BeginConnect(_ context.Context, r *pluginv1.BeginConnectRequest) (*pluginv1.BeginConnectResponse, error) {
	return &pluginv1.BeginConnectResponse{Url: s.name + "?" + r.GetTenant() + "&" + r.GetRedirectUri() + "&" + r.GetState()}, nil
}

func (s *connectServer) CompleteConnect(_ context.Context, r *pluginv1.CompleteConnectRequest) (*pluginv1.CompleteConnectResponse, error) {
	s.gotFields = r.GetFields()
	s.webhookURLs = append(s.webhookURLs, r.GetWebhookUrl())
	if s.completeErr != nil {
		return nil, s.completeErr
	}
	return &pluginv1.CompleteConnectResponse{Label: s.name + " " + r.GetQuery()["code"], ExternalId: r.GetRedirectUri(),
		Credential: &pluginv1.Credential{Data: []byte("cred"), RefreshAfter: timestamppb.New(connectRefresh)}}, nil
}

func (s *connectServer) RefreshCredential(_ context.Context, r *pluginv1.RefreshCredentialRequest) (*pluginv1.Credential, error) {
	s.webhookURLs = append(s.webhookURLs, r.GetWebhookUrl())
	return &pluginv1.Credential{Data: append(r.GetCredential().GetData(), '+')}, nil
}

func (s *connectServer) Disconnect(_ context.Context, r *pluginv1.DisconnectRequest) (*pluginv1.DisconnectResponse, error) {
	s.disconnects = append(s.disconnects, r.GetCredential().GetData())
	return &pluginv1.DisconnectResponse{}, nil
}

func (s *connectServer) CheckAccess(_ context.Context, r *pluginv1.CheckAccessRequest) (*pluginv1.CheckAccessResponse, error) {
	var denied []string
	for _, it := range r.GetItems() {
		if len(r.GetCredentials()) < 2 {
			denied = append(denied, it)
		}
	}
	return &pluginv1.CheckAccessResponse{Denied: denied}, nil
}

// codeHostServer exposes connectServer as a code host; a separate type is needed
// because both services declare StreamEvents with different signatures.
type codeHostServer struct {
	pluginv1.UnimplementedCodeHostAdapterServer
	s *connectServer
}

func (c codeHostServer) GetCapabilities(ctx context.Context, r *pluginv1.GetCapabilitiesRequest) (*pluginv1.Capabilities, error) {
	return c.s.GetCapabilities(ctx, r)
}

func (c codeHostServer) BeginConnect(ctx context.Context, r *pluginv1.BeginConnectRequest) (*pluginv1.BeginConnectResponse, error) {
	return c.s.BeginConnect(ctx, r)
}

func (c codeHostServer) CompleteConnect(ctx context.Context, r *pluginv1.CompleteConnectRequest) (*pluginv1.CompleteConnectResponse, error) {
	return c.s.CompleteConnect(ctx, r)
}

func (c codeHostServer) RefreshCredential(ctx context.Context, r *pluginv1.RefreshCredentialRequest) (*pluginv1.Credential, error) {
	return c.s.RefreshCredential(ctx, r)
}

func (c codeHostServer) Disconnect(ctx context.Context, r *pluginv1.DisconnectRequest) (*pluginv1.DisconnectResponse, error) {
	return c.s.Disconnect(ctx, r)
}

func (c codeHostServer) CheckAccess(ctx context.Context, r *pluginv1.CheckAccessRequest) (*pluginv1.CheckAccessResponse, error) {
	return c.s.CheckAccess(ctx, r)
}

func (c codeHostServer) HandleWebhook(ctx context.Context, r *pluginv1.HandleWebhookRequest) (*pluginv1.CodeHostWebhookResponse, error) {
	resp, err := c.s.HandleWebhook(ctx, r)
	if err != nil {
		return nil, err
	}
	return &pluginv1.CodeHostWebhookResponse{Events: []*pluginv1.CodeHostEvent{{ExternalId: c.s.name}}, ExternalId: resp.GetExternalId(),
		NeedsCredential: resp.GetNeedsCredential()}, nil
}

func newTestConnector(t *testing.T) (admin.Connector, *connectServer, *connectServer) {
	t.Helper()
	tr, ch := &connectServer{name: "linear"}, &connectServer{name: "github"}
	lisT, lisC := bufconn.Listen(1<<20), bufconn.Listen(1<<20)
	srvT, srvC := grpc.NewServer(), grpc.NewServer()
	pluginv1.RegisterTrackerAdapterServer(srvT, tr)
	pluginv1.RegisterCodeHostAdapterServer(srvC, codeHostServer{s: ch})
	go func() { _ = srvT.Serve(lisT) }()
	go func() { _ = srvC.Serve(lisC) }()
	t.Cleanup(srvT.Stop)
	t.Cleanup(srvC.Stop)
	reg := NewRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	reg.dialer = func(addr string) (*grpc.ClientConn, error) {
		lis := map[string]*bufconn.Listener{"adapter-linear:7101": lisT, "adapter-github:7201": lisC}[addr]
		return grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	t.Cleanup(reg.Close)
	return reg.Connector(map[string]string{"linear": "adapter-linear:7101", "github": "adapter-github:7201"}), tr, ch
}

func TestConnectorRoutesByAdapterAndKind(t *testing.T) {
	c, tr, ch := newTestConnector(t)
	ctx := context.Background()
	u, err := c.BeginConnect(ctx, "linear", admin.KindTracker, "acme", "http://cb", "st")
	if err != nil || u != "linear?acme&http://cb&st" {
		t.Fatalf("begin = %q, %v", u, err)
	}
	done, err := c.CompleteConnect(ctx, "github", admin.KindCodeHost, "http://cb", "https://o.example/hooks/github", map[string]string{"code": "x"})
	if err != nil || done.Label != "github x" || done.ExternalID != "http://cb" || string(done.Data) != "cred" ||
		done.RefreshAfter == nil || !done.RefreshAfter.Equal(connectRefresh) {
		t.Fatalf("complete = %+v, %v", done, err)
	}
	refreshed, err := c.Refresh(ctx, "linear", admin.KindTracker, []byte("cred"), &connectRefresh, "https://o.example/hooks/linear")
	if err != nil || string(refreshed.Data) != "cred+" || refreshed.RefreshAfter != nil {
		t.Fatalf("refresh = %+v, %v", refreshed, err)
	}
	if !slices.Equal(ch.webhookURLs, []string{"https://o.example/hooks/github"}) || !slices.Equal(tr.webhookURLs, []string{"https://o.example/hooks/linear"}) {
		t.Fatalf("webhook urls: code host %q, tracker %q", ch.webhookURLs, tr.webhookURLs)
	}
	if err := c.Disconnect(ctx, "github", admin.KindCodeHost, []byte("cred")); err != nil || len(ch.disconnects) != 1 {
		t.Fatalf("disconnect: %v %q", err, ch.disconnects)
	}
	denied, err := c.CheckAccess(ctx, "github", admin.KindCodeHost, [][]byte{[]byte("a")}, []string{"o/x"})
	if err != nil || !slices.Equal(denied, []string{"o/x"}) {
		t.Fatalf("check = %v, %v", denied, err)
	}
	if _, err := c.BeginConnect(ctx, "jira", admin.KindTracker, "acme", "http://cb", "st"); err == nil {
		t.Fatal("unknown adapter accepted")
	}
}

func TestConnectorMapsAdapterErrors(t *testing.T) {
	c, _, ch := newTestConnector(t)
	ctx := context.Background()
	cases := []struct {
		code  codes.Code
		check func(error) bool
	}{
		{codes.Unauthenticated, func(err error) bool {
			var re *admin.RejectedError
			return errors.Is(err, admin.ErrCredentialRejected) && !errors.As(err, &re)
		}},
		{codes.PermissionDenied, func(err error) bool {
			var re *admin.RejectedError
			return errors.Is(err, admin.ErrCredentialRejected) && errors.As(err, &re) && re.Reason == "org owner required"
		}},
		{codes.Unavailable, func(err error) bool { return errors.Is(err, admin.ErrUnavailable) }},
		{codes.Internal, func(err error) bool { return errors.Is(err, admin.ErrAdapter) }},
		{codes.Unknown, func(err error) bool { return errors.Is(err, admin.ErrAdapter) }},
		{codes.FailedPrecondition, func(err error) bool {
			var nc *admin.NotConnectedError
			return errors.Is(err, admin.ErrNotConnected) && errors.As(err, &nc) && nc.Reason == "org owner required"
		}},
	}
	for _, tc := range cases {
		ch.completeErr = status.Error(tc.code, "org owner required")
		if _, err := c.CompleteConnect(ctx, "github", admin.KindCodeHost, "http://cb", "", nil); !tc.check(err) {
			t.Errorf("%v: err = %v", tc.code, err)
		}
	}
}

func TestConnectorFormListsFieldsAndSendsValues(t *testing.T) {
	c, _, ch := newTestConnector(t)
	ch.fields = []*pluginv1.ConnectField{{Name: "token", Label: "Token", Secret: true, Required: true}}
	form, err := c.Form(t.Context(), "github", admin.KindCodeHost)
	if err != nil || len(form) != 1 || form[0] != (admin.FormField{Name: "token", Label: "Token", Secret: true, Required: true}) {
		t.Fatal(form, err)
	}
	done, err := c.CompleteForm(t.Context(), "github", admin.KindCodeHost, map[string]string{"token": "abc"})
	if err != nil || ch.gotFields["token"] != "abc" || string(done.Data) != "cred" {
		t.Fatal(done, err, ch.gotFields)
	}
}

func TestConnectorCompleteFormRedactsSecretsAndMapsInvalidArgument(t *testing.T) {
	c, _, ch := newTestConnector(t)
	fields := map[string]string{"token": "s3cr3t-xyz"}
	ch.completeErr = status.Error(codes.InvalidArgument, "token bad")
	_, err := c.CompleteForm(t.Context(), "github", admin.KindCodeHost, fields)
	var re *admin.RejectedError
	if !errors.As(err, &re) || re.Reason != "token bad" {
		t.Fatal(err)
	}
	ch.completeErr = status.Error(codes.Internal, "boom s3cr3t-xyz")
	_, err = c.CompleteForm(t.Context(), "github", admin.KindCodeHost, fields)
	if err == nil || strings.Contains(err.Error(), "s3cr3t-xyz") || !errors.Is(err, admin.ErrAdapter) {
		t.Fatal(err)
	}
}

func TestConnectorHandleWebhookByKind(t *testing.T) {
	c, tr, ch := newTestConnector(t)
	headers := map[string]string{"x-sig": "v"}
	res, err := c.HandleWebhook(t.Context(), "linear", admin.KindTracker, []byte("cred"), [][]byte{[]byte("cred"), []byte("other")}, "sec", headers, []byte("b"), "qt")
	if err != nil || len(res.Tracker) != 1 || res.Tracker[0].GetExternalId() != "linear" || res.CodeHost != nil || res.ExternalID != "ext-linear" || res.NeedsCredential {
		t.Fatal(res, err)
	}
	if r := tr.gotHook; string(r.GetCredential().GetData()) != "cred" || r.GetSecret() != "sec" || r.GetHeaders()["x-sig"] != "v" ||
		string(r.GetBody()) != "b" || r.GetQueryToken() != "qt" || len(r.GetCredentials()) != 2 || string(r.GetCredentials()[1].GetData()) != "other" {
		t.Fatalf("request = %v", r)
	}
	ch.needsCred = true
	res, err = c.HandleWebhook(t.Context(), "github", admin.KindCodeHost, nil, nil, "", nil, nil, "")
	if err != nil || res.Tracker != nil || len(res.CodeHost) != 1 || res.ExternalID != "ext-github" || !res.NeedsCredential ||
		ch.gotHook.GetCredential() != nil || ch.gotHook.GetCredentials() != nil {
		t.Fatal(res, err, ch.gotHook)
	}
}

func TestConnectorHandleWebhookMapsSignatureErrorAndRedactsSecret(t *testing.T) {
	c, tr, _ := newTestConnector(t)
	tr.hookErr = status.Error(codes.Unauthenticated, "signature does not match s3cr3t-hook")
	_, err := c.HandleWebhook(t.Context(), "linear", admin.KindTracker, []byte("cred"), nil, "s3cr3t-hook", nil, nil, "")
	var re *admin.RejectedError
	if !errors.Is(err, admin.ErrCredentialRejected) || errors.As(err, &re) || strings.Contains(err.Error(), "s3cr3t-hook") {
		t.Fatal(err)
	}
}

func TestConnectorWebhookSupportReadsCapabilities(t *testing.T) {
	c, tr, ch := newTestConnector(t)
	tr.connHooks, ch.appHooks = true, true

	linear, err := c.WebhookSupport(t.Context(), "linear", admin.KindTracker)
	if err != nil || linear != (admin.WebhookSupport{Connection: true}) {
		t.Fatal(linear, err)
	}
	github, err := c.WebhookSupport(t.Context(), "github", admin.KindCodeHost)
	if err != nil || github != (admin.WebhookSupport{App: true}) {
		t.Fatal(github, err)
	}
}
