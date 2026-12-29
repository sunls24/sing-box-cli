package client

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunls24/sing-box-cli/internal/daemon"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type fakeServer struct {
	daemon.UnimplementedStartedServiceServer
	secret         string
	noMode         bool
	noStatus       bool
	mu             sync.Mutex
	selected       string
	mode           string
	statusInterval int64
	groupsCh       chan struct{}
	modeCh         chan struct{}
	urlTested      []string
}

func (f *fakeServer) checkAuth(ctx context.Context) error {
	if f.secret == "" {
		return nil
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing metadata")
	}
	vals := md.Get("authorization")
	if len(vals) == 0 || vals[0] != "Bearer "+f.secret {
		return status.Error(codes.Unauthenticated, "invalid authorization")
	}
	return nil
}

func (f *fakeServer) GetVersion(ctx context.Context, _ *emptypb.Empty) (*daemon.Version, error) {
	if err := f.checkAuth(ctx); err != nil {
		return nil, err
	}
	return &daemon.Version{Version: "1.14.10", ApiVersion: daemon.APIVersion}, nil
}

func (f *fakeServer) GetClashModeStatus(ctx context.Context, _ *emptypb.Empty) (*daemon.ClashModeStatus, error) {
	if err := f.checkAuth(ctx); err != nil {
		return nil, err
	}
	if f.noMode {
		return nil, status.Error(codes.NotFound, "clash mode not available")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &daemon.ClashModeStatus{
		ModeList:    []string{"Rule", "Global", "Direct"},
		CurrentMode: f.mode,
	}, nil
}

func (f *fakeServer) SubscribeGroups(_ *emptypb.Empty, srv grpc.ServerStreamingServer[daemon.Groups]) error {
	if err := f.checkAuth(srv.Context()); err != nil {
		return err
	}
	for {
		f.mu.Lock()
		sel := f.selected
		f.mu.Unlock()
		if err := srv.Send(&daemon.Groups{
			Group: []*daemon.Group{{
				Tag:        "PROXY",
				Type:       "selector",
				Selectable: true,
				Selected:   sel,
				Items: []*daemon.GroupItem{
					{Tag: "node-a", Type: "trojan", UrlTestTime: 100, UrlTestDelay: 120},
					{Tag: "node-b", Type: "trojan", UrlTestTime: 100, UrlTestDelay: 60},
				},
			}},
		}); err != nil {
			return err
		}
		select {
		case <-f.groupsCh:
		case <-srv.Context().Done():
			return srv.Context().Err()
		}
	}
}

func (f *fakeServer) SubscribeClashMode(_ *emptypb.Empty, srv grpc.ServerStreamingServer[daemon.ClashMode]) error {
	if err := f.checkAuth(srv.Context()); err != nil {
		return err
	}
	if f.noMode {
		return status.Error(codes.NotFound, "clash mode not available")
	}
	for {
		f.mu.Lock()
		m := f.mode
		f.mu.Unlock()
		if err := srv.Send(&daemon.ClashMode{Mode: m}); err != nil {
			return err
		}
		select {
		case <-f.modeCh:
		case <-srv.Context().Done():
			return srv.Context().Err()
		}
	}
}

func (f *fakeServer) SubscribeStatus(req *daemon.SubscribeStatusRequest, srv grpc.ServerStreamingServer[daemon.Status]) error {
	if err := f.checkAuth(srv.Context()); err != nil {
		return err
	}
	if f.noStatus {
		return status.Error(codes.Unimplemented, "status not supported")
	}
	f.mu.Lock()
	f.statusInterval = req.GetInterval()
	f.mu.Unlock()
	if err := srv.Send(&daemon.Status{
		Memory:           42 * 1024 * 1024,
		ConnectionsIn:    12,
		ConnectionsOut:   15,
		TrafficAvailable: true,
		Uplink:           128 * 1024,
		Downlink:         3 * 1024 * 1024,
	}); err != nil {
		return err
	}
	<-srv.Context().Done()
	return srv.Context().Err()
}

func (f *fakeServer) SelectOutbound(ctx context.Context, req *daemon.SelectOutboundRequest) (*emptypb.Empty, error) {
	if err := f.checkAuth(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.selected = req.GetOutboundTag()
	f.mu.Unlock()
	select {
	case f.groupsCh <- struct{}{}:
	default:
	}
	return &emptypb.Empty{}, nil
}

func (f *fakeServer) SetClashMode(ctx context.Context, req *daemon.ClashMode) (*emptypb.Empty, error) {
	if err := f.checkAuth(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.mode = req.GetMode()
	f.mu.Unlock()
	select {
	case f.modeCh <- struct{}{}:
	default:
	}
	return &emptypb.Empty{}, nil
}

func (f *fakeServer) URLTest(ctx context.Context, req *daemon.URLTestRequest) (*emptypb.Empty, error) {
	if err := f.checkAuth(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.urlTested = append(f.urlTested, req.GetOutboundTag())
	f.mu.Unlock()
	return &emptypb.Empty{}, nil
}

func startFakeServer(t *testing.T, srv *fakeServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	daemon.RegisterStartedServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return "http://" + lis.Addr().String()
}

func TestDialAuthAndStreams(t *testing.T) {
	// Ensure Dial bypasses proxy env vars.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")

	srv := &fakeServer{
		secret:   "topsecret",
		selected: "node-a",
		mode:     "Rule",
		groupsCh: make(chan struct{}, 4),
		modeCh:   make(chan struct{}, 4),
	}
	addr := startFakeServer(t, srv)

	// Wrong secret fails with auth error.
	_, err := Dial(context.Background(), addr, "wrong")
	if err == nil || !strings.Contains(FormatError(err), "认证失败") {
		t.Fatalf("expected auth error, got: %v", err)
	}

	// Correct secret connects, receives groups/mode, and handles RPCs.
	res, err := Dial(context.Background(), addr, "topsecret")
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer res.Session.Close()

	if res.Version.Version != "1.14.10" || !res.Mode.Available || res.Mode.Current != "Rule" {
		t.Fatalf("unexpected ConnectResult: %+v", res)
	}

	waitEvent := func(want EventKind) Event {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev, ok := <-res.Session.Events():
				if !ok {
					t.Fatal("events channel closed unexpectedly")
				}
				if ev.Kind == want {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for event %v", want)
			}
		}
	}

	var gotGroups *Event
	var gotStatus *Event
	initDeadline := time.After(3 * time.Second)
	for gotGroups == nil || gotStatus == nil {
		select {
		case ev, ok := <-res.Session.Events():
			if !ok {
				t.Fatal("events channel closed unexpectedly")
			}
			switch ev.Kind {
			case EventGroups:
				v := ev
				gotGroups = &v
			case EventStatus:
				v := ev
				gotStatus = &v
			}
		case <-initDeadline:
			t.Fatalf("timed out waiting for initial events (groups=%v status=%v)", gotGroups != nil, gotStatus != nil)
		}
	}
	if len(gotGroups.Groups) != 1 || gotGroups.Groups[0].Selected != "node-a" {
		t.Fatalf("unexpected initial groups: %+v", gotGroups.Groups)
	}
	if gotStatus.Status.Memory != 42*1024*1024 || gotStatus.Status.Uplink != 128*1024 || gotStatus.Status.Downlink != 3*1024*1024 || !gotStatus.Status.TrafficAvailable || gotStatus.Status.ActiveConnections() != 12 {
		t.Fatalf("unexpected status event: %+v", gotStatus.Status)
	}
	srv.mu.Lock()
	gotInterval := srv.statusInterval
	srv.mu.Unlock()
	if gotInterval != int64(time.Second) {
		t.Fatalf("SubscribeStatus interval = %d, want %d", gotInterval, int64(time.Second))
	}

	if err := res.Session.SelectOutbound("PROXY", "node-b"); err != nil {
		t.Fatalf("SelectOutbound failed: %v", err)
	}
	ev := waitEvent(EventGroups)
	if ev.Groups[0].Selected != "node-b" {
		t.Fatalf("expected node-b selected, got %q", ev.Groups[0].Selected)
	}

	if err := res.Session.SetClashMode("Global"); err != nil {
		t.Fatalf("SetClashMode failed: %v", err)
	}
	for {
		ev = waitEvent(EventMode)
		if ev.Mode == "Global" {
			break
		}
	}

	if err := res.Session.URLTest("PROXY"); err != nil {
		t.Fatalf("URLTest failed: %v", err)
	}
	if err := res.Session.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Events channel closes promptly after Close().
	select {
	case _, ok := <-res.Session.Events():
		for ok {
			_, ok = <-res.Session.Events()
		}
	case <-time.After(2 * time.Second):
		t.Fatal("events channel did not close after Session.Close")
	}
}

func TestDialNoClashModeDegradesGracefully(t *testing.T) {
	srv := &fakeServer{
		noMode:   true,
		noStatus: true,
		selected: "node-a",
		groupsCh: make(chan struct{}, 2),
		modeCh:   make(chan struct{}, 2),
	}
	addr := startFakeServer(t, srv)

	res, err := Dial(context.Background(), addr, "")
	if err != nil {
		t.Fatalf("Dial without clash mode failed: %v", err)
	}
	defer res.Session.Close()

	if res.Mode.Available {
		t.Fatalf("expected Mode.Available=false, got %+v", res.Mode)
	}
	select {
	case ev := <-res.Session.Events():
		if ev.Kind != EventGroups {
			t.Fatalf("expected EventGroups despite unimplemented status, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventGroups")
	}
}

func TestFormatErrorTrimsDialQuotesAndEOF(t *testing.T) {
	err := status.Error(codes.Unavailable, `connection error: desc = "transport: Error while dialing: dial tcp 127.0.0.1:9090: connect: connection refused"`)
	if got := FormatError(err); got != "连接被拒绝" {
		t.Fatalf("FormatError() = %q, want %q", got, "连接被拒绝")
	}
	dnsErr := status.Error(codes.Unavailable, `name resolver error: produced zero addresses`)
	if got := FormatError(dnsErr); got != "无法解析主机地址" {
		t.Fatalf("FormatError(dns) = %q, want %q", got, "无法解析主机地址")
	}
	otherErr := status.Error(codes.Unavailable, `connection error: desc = "transport: i/o timeout"`)
	if got := FormatError(otherErr); got != "i/o timeout" {
		t.Fatalf("FormatError(other) = %q, want %q", got, "i/o timeout")
	}
	if got := FormatError(io.EOF); got != "连接已关闭" {
		t.Fatalf("FormatError(io.EOF) = %q, want %q", got, "连接已关闭")
	}
}
