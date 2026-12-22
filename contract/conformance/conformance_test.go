package conformance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
)

const (
	knownTicket = "ORC-1"
	knownRepo   = "acme/app"
	doneStatus  = "Done"
)

var goodCredential = []byte("secret")

type fakeTracker struct {
	pluginv1.UnimplementedTrackerAdapterServer
	notFoundCode   codes.Code
	invalidCode    codes.Code // answer to the garbage credential; zero means Unauthenticated
	contractBroken bool
	nameless       bool
	alwaysChanged  bool
	streamErr      error    // returned at once by StreamEvents when set
	events         []string // external ids sent on every stream, in order
	webhooks       bool     // supports_connection_webhooks
	appWebhooks    bool     // supports_app_webhooks
	appAll         bool     // app-wide step 1 accepts any signature
	appNoID        bool     // app-wide step 1 returns no external_id
	webhookAll     bool     // HandleWebhook accepts any signature
	webhookNone    bool     // HandleWebhook rejects every signature
	statusSeen     atomic.Bool
}

func (f *fakeTracker) GetCapabilities(context.Context, *pluginv1.GetCapabilitiesRequest) (*pluginv1.Capabilities, error) {
	version, fieldName := "plugin.v1", "token"
	if f.contractBroken {
		version = "plugin.v0"
	}
	if f.nameless {
		fieldName = ""
	}
	return &pluginv1.Capabilities{
		ContractVersion:            version,
		AdapterName:                "fake",
		SupportsStatusUpdate:       true,
		SupportsConnectionWebhooks: f.webhooks,
		SupportsAppWebhooks:        f.appWebhooks,
		ConnectFields:              []*pluginv1.ConnectField{{Name: fieldName}},
	}, nil
}

func (f *fakeTracker) GetTicket(_ context.Context, req *pluginv1.GetTicketRequest) (*pluginv1.Ticket, error) {
	if len(req.GetCredential().GetData()) == 0 {
		return nil, status.Error(codes.Unauthenticated, "no credential")
	}
	if string(req.GetCredential().GetData()) == string(invalidCredential) {
		if f.invalidCode != codes.OK {
			return nil, status.Error(f.invalidCode, "bad credential")
		}
		return nil, status.Error(codes.Unauthenticated, "bad credential")
	}
	if !strings.HasPrefix(req.GetTicketRef(), "ORC-") {
		return nil, status.Error(codes.InvalidArgument, "malformed ticket ref")
	}
	if req.GetTicketRef() != knownTicket {
		return nil, status.Error(f.notFoundCode, "unknown ticket")
	}
	return &pluginv1.Ticket{TicketRef: knownTicket}, nil
}

func (f *fakeTracker) SetStatus(context.Context, *pluginv1.SetStatusRequest) (*pluginv1.SetStatusResponse, error) {
	changed := f.alwaysChanged || !f.statusSeen.Swap(true)
	return &pluginv1.SetStatusResponse{Changed: changed}, nil
}

func (f *fakeTracker) StreamEvents(_ *pluginv1.StreamEventsRequest, stream grpc.ServerStreamingServer[pluginv1.TrackerEvent]) error {
	if f.streamErr != nil {
		return f.streamErr
	}
	for _, id := range f.events {
		if err := stream.Send(&pluginv1.TrackerEvent{ExternalId: id}); err != nil {
			return err
		}
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func serve(t *testing.T, register func(*grpc.Server)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	register(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

func trackerTarget(t *testing.T, fake *fakeTracker) Target {
	addr := serve(t, func(s *grpc.Server) { pluginv1.RegisterTrackerAdapterServer(s, fake) })
	return Target{Addr: addr, Kind: "tracker", Credential: goodCredential, Ticket: knownTicket, Status: doneStatus}
}

func checks(failures []Failure) []string {
	names := make([]string, 0, len(failures))
	for _, failure := range failures {
		names = append(names, failure.Check)
	}
	return names
}

func TestRunPassesConformingFake(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound})

	failures := Run(context.Background(), target)

	if len(failures) != 0 {
		t.Fatalf("expected conform, got %v", failures)
	}
}

func TestRunReportsWrongErrorCode(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.Internal})

	failures := Run(context.Background(), target)

	if got := checks(failures); len(got) != 1 || got[0] != "unknown-ticket" {
		t.Fatalf("expected only unknown-ticket failure, got %v", failures)
	}
}

func TestRunReportsHangingStream(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	oldOptions, oldDeadline := dialOptions, cancelDeadline
	t.Cleanup(func() { dialOptions, cancelDeadline = oldOptions, oldDeadline })
	cancelDeadline = 50 * time.Millisecond
	dialOptions = []grpc.DialOption{grpc.WithChainStreamInterceptor(hangingRecv(release))}
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound})

	failures := Run(context.Background(), target)

	if got := checks(failures); len(got) != 1 || got[0] != "stream-ends-on-cancel" {
		t.Fatalf("expected only stream-ends-on-cancel failure, got %v", failures)
	}
}

func assertOnly(t *testing.T, failures []Failure, check string) {
	t.Helper()
	if got := checks(failures); len(got) != 1 || got[0] != check {
		t.Fatalf("expected only %s failure, got %v", check, failures)
	}
}

func TestRunReportsImmediateStreamError(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, streamErr: status.Error(codes.Internal, "boom")})

	assertOnly(t, Run(context.Background(), target), "stream-ends-on-cancel")
}

func TestRunReportsInvalidCredentialAccepted(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, invalidCode: codes.Internal})

	assertOnly(t, Run(context.Background(), target), "invalid-credential")
}

func TestRunReportsNonIdempotentSetStatus(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, alwaysChanged: true})

	assertOnly(t, Run(context.Background(), target), "set-status")
}

func TestRunNotifiesWhenStatusMissing(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound})
	target.Status = ""
	var notes []string
	target.Notify = func(message string) { notes = append(notes, message) }

	failures := Run(context.Background(), target)

	if len(failures) != 0 || len(notes) != 1 {
		t.Fatalf("expected no failures and one note, got %v / %v", failures, notes)
	}
}

func TestRunReportsContractVersionMismatch(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, contractBroken: true})

	assertOnly(t, Run(context.Background(), target), "contract-version")
}

func TestRunReportsNamelessConnectField(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, nameless: true})

	assertOnly(t, Run(context.Background(), target), "connect-fields")
}

// hangingRecv simulates a client stream whose Recv ignores cancellation until released.
func hangingRecv(release <-chan struct{}) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		stream, err := streamer(ctx, desc, cc, method, opts...)
		return &hangingStream{ClientStream: stream, release: release}, err
	}
}

type hangingStream struct {
	grpc.ClientStream
	release <-chan struct{}
}

func (h *hangingStream) RecvMsg(any) error {
	<-h.release
	return context.Canceled
}

type fakeCodeHost struct {
	pluginv1.UnimplementedCodeHostAdapterServer
	withToken   bool
	invalidCode codes.Code // answer to the garbage credential; zero means Unauthenticated
	revokeErr   error
	revoked     []string
}

func (f *fakeCodeHost) RevokeRepoCredentials(_ context.Context, req *pluginv1.RevokeRepoCredentialsRequest) (*pluginv1.RevokeRepoCredentialsResponse, error) {
	f.revoked = append(f.revoked, req.GetCredentialId())
	return &pluginv1.RevokeRepoCredentialsResponse{}, f.revokeErr
}

func (f *fakeCodeHost) GetCapabilities(context.Context, *pluginv1.GetCapabilitiesRequest) (*pluginv1.Capabilities, error) {
	return &pluginv1.Capabilities{ContractVersion: "plugin.v1", AdapterName: "fake"}, nil
}

func (f *fakeCodeHost) IssueRepoCredentials(_ context.Context, req *pluginv1.IssueRepoCredentialsRequest) (*pluginv1.RepoCredentials, error) {
	if len(req.GetCredentials()) == 0 || len(req.GetCredentials()[0].GetData()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no credential")
	}
	if string(req.GetCredentials()[0].GetData()) == string(invalidCredential) {
		if f.invalidCode != codes.OK {
			return nil, status.Error(f.invalidCode, "bad credential")
		}
		return nil, status.Error(codes.Unauthenticated, "bad credential")
	}
	if !strings.HasPrefix(req.GetRepos()[0], "acme/") {
		return nil, status.Error(codes.InvalidArgument, "malformed repo")
	}
	if req.GetRepos()[0] != knownRepo {
		return nil, status.Error(codes.NotFound, "unknown repo")
	}
	if !f.withToken {
		return &pluginv1.RepoCredentials{CredentialId: "cred-1"}, nil
	}
	return &pluginv1.RepoCredentials{CredentialId: "cred-1", Tokens: map[string]*pluginv1.RepoToken{knownRepo: {Token: "t"}}}, nil
}

func (f *fakeCodeHost) StreamEvents(_ *pluginv1.StreamCodeHostEventsRequest, stream grpc.ServerStreamingServer[pluginv1.CodeHostEvent]) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

func runCodeHostTarget(t *testing.T, fake *fakeCodeHost) []Failure {
	addr := serve(t, func(s *grpc.Server) { pluginv1.RegisterCodeHostAdapterServer(s, fake) })
	return Run(context.Background(), Target{Addr: addr, Kind: "codehost", Credential: goodCredential, Repo: knownRepo})
}

func TestRunPassesConformingCodeHostAndRevokesIssuedToken(t *testing.T) {
	fake := &fakeCodeHost{withToken: true}

	failures := runCodeHostTarget(t, fake)

	if len(failures) != 0 || len(fake.revoked) != 1 || fake.revoked[0] != "cred-1" {
		t.Fatalf("expected conform and one revoke of cred-1, got %v / %v", failures, fake.revoked)
	}
}

func TestRunReportsMissingRepoToken(t *testing.T) {
	assertOnly(t, runCodeHostTarget(t, &fakeCodeHost{}), "repo-credentials")
}

func TestRunReportsRevokeError(t *testing.T) {
	fake := &fakeCodeHost{withToken: true, revokeErr: errors.New("boom")}

	assertOnly(t, runCodeHostTarget(t, fake), "repo-credentials")
}

func TestRunReportsCodeHostInvalidCredentialAccepted(t *testing.T) {
	assertOnly(t, runCodeHostTarget(t, &fakeCodeHost{withToken: true, invalidCode: codes.Internal}), "invalid-credential")
}

func TestUnknownRepoKeepsTheKnownRepoForm(t *testing.T) {
	for known, want := range map[string]string{
		"acme/app":       "acme/" + unknownRef,
		"group/sub/proj": "group/sub/" + unknownRef,
		"app":            unknownRef,
	} {
		if got := unknownRepo(known); got != want {
			t.Errorf("unknownRepo(%q) = %q, want %q", known, got, want)
		}
	}
}

func (f *fakeTracker) HandleWebhook(_ context.Context, req *pluginv1.HandleWebhookRequest) (*pluginv1.TrackerWebhookResponse, error) {
	if req.GetSecret() == "" && req.GetCredential() == nil { // app-wide, step 1
		if !f.appAll && req.GetHeaders()["x-app-signature"] != sign("app-secret", req.GetBody()) {
			return nil, status.Error(codes.Unauthenticated, "invalid signature")
		}
		if f.appNoID {
			return &pluginv1.TrackerWebhookResponse{}, nil
		}
		return &pluginv1.TrackerWebhookResponse{ExternalId: "site-1"}, nil
	}
	valid := req.GetHeaders()["x-signature"] == sign(req.GetSecret(), req.GetBody())
	if f.webhookNone || (!valid && !f.webhookAll) {
		return nil, status.Error(codes.Unauthenticated, "invalid signature")
	}
	return &pluginv1.TrackerWebhookResponse{}, nil
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func shortEventWindows(t *testing.T) {
	oldTimeout, oldWindow := eventTimeout, repollWindow
	t.Cleanup(func() { eventTimeout, repollWindow = oldTimeout, oldWindow })
	eventTimeout, repollWindow = 2*time.Second, 200*time.Millisecond
}

func TestRunChecksStableExternalIDs(t *testing.T) {
	shortEventWindows(t)
	for name, tc := range map[string]struct {
		events []string
		want   []string
	}{
		"same id twice conforms":  {events: []string{"comment:1", "comment:1"}, want: []string{}},
		"re-keyed event fails":    {events: []string{"comment:1@t1", "comment:1@t2"}, want: []string{"stable-external-id"}},
		"no event at all fails":   {events: nil, want: []string{"stable-external-id"}},
		"empty external id fails": {events: []string{""}, want: []string{"stable-external-id"}},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.events == nil {
				eventTimeout = 100 * time.Millisecond
			}
			target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, events: tc.events})
			target.ExpectEvent = true

			got := checks(Run(context.Background(), target))

			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got failures %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunChecksWebhookSignature(t *testing.T) {
	body := []byte(`{"event":"comment"}`)
	for name, tc := range map[string]struct {
		fake *fakeTracker
		want []string
	}{
		"verifying adapter conforms":   {fake: &fakeTracker{webhooks: true}, want: []string{}},
		"accepting any signature":      {fake: &fakeTracker{webhooks: true, webhookAll: true}, want: []string{"webhook-invalid"}},
		"rejecting a valid signature":  {fake: &fakeTracker{webhooks: true, webhookNone: true}, want: []string{"webhook-valid"}},
		"no webhooks, nothing checked": {fake: &fakeTracker{webhookNone: true}, want: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.fake.notFoundCode = codes.NotFound
			target := trackerTarget(t, tc.fake)
			target.WebhookSecret, target.WebhookBody = "hook-secret", body
			target.WebhookHeaders = map[string]string{"x-signature": sign("hook-secret", body)}

			got := checks(Run(context.Background(), target))

			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got failures %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunNotifiesWhenWebhookBodyMissing(t *testing.T) {
	target := trackerTarget(t, &fakeTracker{notFoundCode: codes.NotFound, webhooks: true})
	var notes []string
	target.Notify = func(message string) { notes = append(notes, message) }

	failures := Run(context.Background(), target)

	if len(failures) != 0 || len(notes) != 1 || !strings.HasPrefix(notes[0], "SKIP webhook") {
		t.Fatalf("expected no failures and one webhook note, got %v / %v", failures, notes)
	}
}

func TestRunChecksAppWebhook(t *testing.T) {
	body := []byte(`{"event":"comment"}`)
	for name, tc := range map[string]struct {
		fake    *fakeTracker
		withApp bool
		want    []string
	}{
		"verifying adapter conforms":      {fake: &fakeTracker{appWebhooks: true}, withApp: true, want: []string{}},
		"accepting any signature":         {fake: &fakeTracker{appWebhooks: true, appAll: true}, withApp: true, want: []string{"app-webhook-invalid"}},
		"no external id":                  {fake: &fakeTracker{appWebhooks: true, appNoID: true}, withApp: true, want: []string{"app-webhook-valid"}},
		"no app way, nothing checked":     {fake: &fakeTracker{appAll: true}, withApp: true, want: []string{}},
		"app way without body is skipped": {fake: &fakeTracker{appWebhooks: true}, withApp: false, want: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.fake.notFoundCode = codes.NotFound
			target := trackerTarget(t, tc.fake)
			if tc.withApp {
				target.AppWebhookBody = body
				target.AppWebhookHeaders = map[string]string{"x-app-signature": sign("app-secret", body)}
			}

			got := checks(Run(context.Background(), target))

			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got failures %v, want %v", got, tc.want)
			}
		})
	}
}
