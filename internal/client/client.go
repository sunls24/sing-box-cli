package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sunls24/sing-box-cli/internal/daemon"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	dialMinTimeout = 3 * time.Second
	probeTimeout   = 4 * time.Second
	controlTimeout = 5 * time.Second
	statusInterval = time.Second
)

type VersionInfo struct {
	Version    string
	APIVersion int32
}

type Node struct {
	Tag          string
	Type         string
	URLTestTime  int64
	URLTestDelay int32
}

type Group struct {
	Tag        string
	Type       string
	Selectable bool
	Selected   string
	Items      []Node
}

type ClashModeState struct {
	Available bool
	Modes     []string
	Current   string
}

type Status struct {
	Memory           uint64
	ConnectionsIn    int32
	ConnectionsOut   int32
	TrafficAvailable bool
	Uplink           int64
	Downlink         int64
}

// ActiveConnections returns tracked inbound connections when traffic accounting
// is enabled, falling back to outbound connection count otherwise.
func (s Status) ActiveConnections() int32 {
	if s.TrafficAvailable {
		return s.ConnectionsIn
	}
	return s.ConnectionsOut
}

type EventKind uint8

const (
	EventGroups EventKind = iota
	EventMode
	EventStatus
	EventError
)

type Event struct {
	Kind   EventKind
	Groups []Group
	Mode   string
	Status Status
	Err    error
}

type Session interface {
	Events() <-chan Event
	SelectOutbound(groupTag, outboundTag string) error
	URLTest(tag string) error
	SetClashMode(mode string) error
	Close() error
}

type ConnectResult struct {
	Session Session
	Version VersionInfo
	Mode    ClashModeState
}

type DialFunc func(ctx context.Context, rawURL, secret string) (ConnectResult, error)

type grpcSession struct {
	conn      *grpc.ClientConn
	rpc       daemon.StartedServiceClient
	ctx       context.Context
	cancel    context.CancelFunc
	events    chan Event
	closeOnce sync.Once
	errOnce   sync.Once
}

func Dial(parent context.Context, rawURL, secret string) (ConnectResult, error) {
	target, creds, err := parseTarget(rawURL)
	if err != nil {
		return ConnectResult{}, err
	}

	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithNoProxy(),
		grpc.WithDisableServiceConfig(),
		grpc.WithConnectParams(grpc.ConnectParams{
			MinConnectTimeout: dialMinTimeout,
		}),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             5 * time.Second,
			PermitWithoutStream: false,
		}),
	}
	if secret != "" {
		opts = append(opts,
			grpc.WithUnaryInterceptor(authUnaryInterceptor(secret)),
			grpc.WithStreamInterceptor(authStreamInterceptor(secret)),
		)
	}

	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return ConnectResult{}, err
	}

	ctx, cancel := context.WithCancel(parent)
	rpc := daemon.NewStartedServiceClient(conn)

	probeCtx, probeCancel := context.WithTimeout(ctx, probeTimeout)
	ver, err := rpc.GetVersion(probeCtx, &emptypb.Empty{})
	probeCancel()
	if err != nil {
		cancel()
		_ = conn.Close()
		return ConnectResult{}, err
	}

	var modeState ClashModeState
	modeCtx, modeCancel := context.WithTimeout(ctx, probeTimeout)
	ms, err := rpc.GetClashModeStatus(modeCtx, &emptypb.Empty{})
	modeCancel()
	if err == nil {
		modeState = ClashModeState{
			Available: true,
			Modes:     ms.GetModeList(),
			Current:   ms.GetCurrentMode(),
		}
	} else if code := status.Code(err); code != codes.NotFound && code != codes.Unimplemented {
		cancel()
		_ = conn.Close()
		return ConnectResult{}, err
	}

	s := &grpcSession{
		conn:   conn,
		rpc:    rpc,
		ctx:    ctx,
		cancel: cancel,
		events: make(chan Event, 16),
	}
	s.startStreams(modeState.Available)

	return ConnectResult{
		Session: s,
		Version: VersionInfo{
			Version:    ver.GetVersion(),
			APIVersion: ver.GetApiVersion(),
		},
		Mode: modeState,
	}, nil
}

func (s *grpcSession) startStreams(watchMode bool) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.watchGroups()
	}()
	go func() {
		defer wg.Done()
		s.watchStatus()
	}()
	if watchMode {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.watchMode()
		}()
	}
	go func() {
		wg.Wait()
		close(s.events)
	}()
}

func (s *grpcSession) watchGroups() {
	stream, err := s.rpc.SubscribeGroups(s.ctx, &emptypb.Empty{})
	if err != nil {
		s.reportFatal(err)
		return
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			s.reportFatal(err)
			return
		}
		if !s.emit(Event{
			Kind:   EventGroups,
			Groups: convertGroups(msg),
		}) {
			return
		}
	}
}

func (s *grpcSession) watchMode() {
	stream, err := s.rpc.SubscribeClashMode(s.ctx, &emptypb.Empty{})
	if err != nil {
		if status.Code(err) == codes.NotFound || status.Code(err) == codes.Unimplemented {
			return
		}
		s.reportFatal(err)
		return
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			if status.Code(err) == codes.NotFound || status.Code(err) == codes.Unimplemented {
				return
			}
			s.reportFatal(err)
			return
		}
		if !s.emit(Event{
			Kind: EventMode,
			Mode: msg.GetMode(),
		}) {
			return
		}
	}
}

func (s *grpcSession) watchStatus() {
	stream, err := s.rpc.SubscribeStatus(s.ctx, &daemon.SubscribeStatusRequest{
		Interval: int64(statusInterval),
	})
	if err != nil {
		if status.Code(err) == codes.NotFound || status.Code(err) == codes.Unimplemented {
			return
		}
		s.reportFatal(err)
		return
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			if status.Code(err) == codes.NotFound || status.Code(err) == codes.Unimplemented {
				return
			}
			s.reportFatal(err)
			return
		}
		if !s.emit(Event{
			Kind: EventStatus,
			Status: Status{
				Memory:           msg.GetMemory(),
				ConnectionsIn:    msg.GetConnectionsIn(),
				ConnectionsOut:   msg.GetConnectionsOut(),
				TrafficAvailable: msg.GetTrafficAvailable(),
				Uplink:           msg.GetUplink(),
				Downlink:         msg.GetDownlink(),
			},
		}) {
			return
		}
	}
}

func (s *grpcSession) emit(ev Event) bool {
	select {
	case s.events <- ev:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *grpcSession) reportFatal(err error) {
	if s.ctx.Err() != nil {
		return
	}
	s.errOnce.Do(func() {
		select {
		case s.events <- Event{Kind: EventError, Err: err}:
		case <-s.ctx.Done():
		}
		s.cancel()
	})
}

func (s *grpcSession) Events() <-chan Event {
	return s.events
}

func (s *grpcSession) SelectOutbound(groupTag, outboundTag string) error {
	ctx, cancel := context.WithTimeout(s.ctx, controlTimeout)
	defer cancel()
	_, err := s.rpc.SelectOutbound(ctx, &daemon.SelectOutboundRequest{
		GroupTag:    groupTag,
		OutboundTag: outboundTag,
	})
	return err
}

func (s *grpcSession) URLTest(tag string) error {
	ctx, cancel := context.WithTimeout(s.ctx, controlTimeout)
	defer cancel()
	_, err := s.rpc.URLTest(ctx, &daemon.URLTestRequest{OutboundTag: tag})
	return err
}

func (s *grpcSession) SetClashMode(mode string) error {
	ctx, cancel := context.WithTimeout(s.ctx, controlTimeout)
	defer cancel()
	_, err := s.rpc.SetClashMode(ctx, &daemon.ClashMode{Mode: mode})
	return err
}

func (s *grpcSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.cancel()
		err = s.conn.Close()
	})
	return err
}

func FormatError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, io.EOF) {
		return "连接已关闭"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "连接超时"
	}
	st, ok := status.FromError(err)
	if !ok {
		return err.Error()
	}
	switch st.Code() {
	case codes.Unauthenticated:
		return "认证失败（请检查密钥）"
	case codes.PermissionDenied:
		return "权限不足"
	case codes.DeadlineExceeded:
		return "请求超时"
	case codes.Unavailable:
		msg := st.Message()
		if strings.Contains(msg, "produced zero addresses") || strings.Contains(msg, "no such host") {
			return "无法解析主机地址"
		}
		if strings.Contains(msg, "connection refused") {
			return "连接被拒绝"
		}
		if idx := strings.LastIndex(msg, ": "); idx >= 0 && idx+2 < len(msg) {
			msg = msg[idx+2:]
		}
		return strings.Trim(msg, "\" ")
	default:
		if msg := st.Message(); msg != "" {
			return msg
		}
		return st.Code().String()
	}
}

func parseTarget(rawURL string) (string, credentials.TransportCredentials, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", nil, fmt.Errorf("地址无效 %q: %w", rawURL, err)
	}
	host := u.Hostname()
	if host == "" {
		return "", nil, fmt.Errorf("地址缺少主机名 %q", rawURL)
	}
	port := u.Port()
	switch u.Scheme {
	case "http":
		if port == "" {
			port = "80"
		}
		return net.JoinHostPort(host, port), insecure.NewCredentials(), nil
	case "https":
		if port == "" {
			port = "443"
		}
		return net.JoinHostPort(host, port), credentials.NewTLS(&tls.Config{ServerName: host}), nil
	default:
		return "", nil, fmt.Errorf("不支持的协议 %q", u.Scheme)
	}
}

func authUnaryInterceptor(secret string) grpc.UnaryClientInterceptor {
	header := "Bearer " + secret
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", header)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func authStreamInterceptor(secret string) grpc.StreamClientInterceptor {
	header := "Bearer " + secret
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", header)
		return streamer(ctx, desc, cc, method, opts...)
	}
}

func convertGroups(pb *daemon.Groups) []Group {
	src := pb.GetGroup()
	out := make([]Group, 0, len(src))
	for _, g := range src {
		items := make([]Node, 0, len(g.GetItems()))
		for _, it := range g.GetItems() {
			items = append(items, Node{
				Tag:          it.GetTag(),
				Type:         it.GetType(),
				URLTestTime:  it.GetUrlTestTime(),
				URLTestDelay: it.GetUrlTestDelay(),
			})
		}
		out = append(out, Group{
			Tag:        g.GetTag(),
			Type:       g.GetType(),
			Selectable: g.GetSelectable(),
			Selected:   g.GetSelected(),
			Items:      items,
		})
	}
	return out
}

// FormatBytes formats a byte count into a compact human-readable string.
func FormatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	val := float64(b)
	idx := -1
	for val >= unit && idx+1 < len(units) {
		val /= unit
		idx++
	}
	if val >= 100 {
		return fmt.Sprintf("%.0f %s", val, units[idx])
	}
	return fmt.Sprintf("%.1f %s", val, units[idx])
}

// FormatRate formats a bytes-per-second rate into a compact string.
func FormatRate(bps int64) string {
	if bps < 0 {
		bps = 0
	}
	return FormatBytes(uint64(bps)) + "/s"
}

// CanTestProgressive reports whether a group can be URL-tested node by node
// instead of triggering a group-level URLTest RPC.
func CanTestProgressive(g Group, groups []Group) bool {
	if !g.Selectable {
		return false
	}
	groupTags := make(map[string]struct{}, len(groups))
	for _, grp := range groups {
		groupTags[grp.Tag] = struct{}{}
	}
	for _, item := range g.Items {
		if item.Type == "selector" || item.Type == "urltest" {
			return false
		}
		if _, isGroup := groupTags[item.Tag]; isGroup {
			return false
		}
	}
	return true
}
