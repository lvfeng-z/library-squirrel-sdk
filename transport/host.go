package transport

import (
	"context"
	"fmt"
	"github.com/lvfeng-z/library-squirrel-sdk/liveness"
	"io"
	"strings"
	"time"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
)

// SubmitTasks 接收有界流。终态先于通道关闭发布，清理结束才回执。
func (s *HostServiceServer) SubmitTasks(stream grpc.ClientStreamingServer[gen.SubmitFrame, gen.SubmitReceipt]) error {
	reject := func(reason string) error {
		return stream.SendAndClose(&dto.SubmitReceipt{State: dto.SubmitRejected, Detail: reason})
	}
	select {
	case s.submissions <- struct{}{}:
		defer func() { <-s.submissions }()
	default:
		return reject("并发提交已满")
	}
	ctx := stream.Context()
	type incoming struct {
		frame *gen.SubmitFrame
		err   error
	}
	received := make(chan incoming)
	go func() {
		for {
			f, err := stream.Recv()
			select {
			case received <- incoming{f, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var active func() bool
	receive := func() (f *gen.SubmitFrame, err error) {
		timer := time.NewTimer(s.submitIdle)
		defer timer.Stop()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-timer.C:
				return nil, fmt.Errorf("提交空闲超时")
			case <-tick.C:
			case r := <-received:
				if active == nil || active() {
					return r.frame, r.err
				}
			}
			if active != nil && !active() {
				return nil, fmt.Errorf("条目已停用")
			}
		}
	}
	first, err := receive()
	if err != nil || first.GetExtensionId() == "" || first.ItemId != "" || s.deps.ResolveSubmit == nil {
		return reject("提交入口无效")
	}
	consume, active := s.deps.ResolveSubmit(first.GetExtensionId())
	if consume == nil || active == nil || !active() {
		return reject("作品拉取条目未声明、未启用或不可用")
	}
	items := make(chan *dto.CreateStreamItem)
	outcome := &dto.SubmitOutcome{IDs: map[int]string{}}
	result := make(chan *dto.SubmitReceipt, 1)
	go func() { result <- consume(ctx, items, outcome) }()
	ids := map[string]bool{}
	parents := map[string]string{}
	closed := map[string]bool{}
	index := 0
	pump := func() string {
		for {
			f, e := receive()
			if e != nil {
				return "提交中断或缺少终态: " + e.Error()
			}
			id := f.ItemId
			var item *dto.CreateStreamItem
			switch {
			case f.GetHeartbeat() != nil && id == "":
				continue
			case f.GetEnd() != 0 && id == "":
				if _, e = receive(); e != io.EOF {
					return "终态后未正常关闭"
				}
				switch f.GetEnd() {
				case gen.SubmitEnd_COMPLETE:
					if index == 0 {
						return "空提交"
					}
					return ""
				case gen.SubmitEnd_CANCELLED:
					outcome.Cancelled = true
					return ""
				case gen.SubmitEnd_FAILED:
					return "任务生成失败"
				default:
					return "非法终态"
				}
			case f.GetTask() != nil:
				t := f.GetTask()
				index++
				if strings.TrimSpace(id) == "" || len(id) > dto.MaxSubmitIDBytes {
					return "提交项标识无效"
				}
				key := t.PluginTaskId
				if prev, ok := parents[key]; ok {
					if prev != id || closed[key] || len(t.Children) == 0 {
						return "父任务续块错误"
					}
				} else {
					if ids[id] || len(ids) >= dto.MaxSubmitItems {
						return "提交项重复或超限"
					}
					ids[id] = true
					outcome.IDs[index] = id
					if len(t.Children) > 0 && key != "" {
						parents[key] = id
					}
				}
				item = dto.TaskItem(t)
			case f.GetBatch() != nil:
				b := f.GetBatch()
				if parents[b.PluginTaskId] == "" || parents[b.PluginTaskId] != id || closed[b.PluginTaskId] {
					return "无效子批次"
				}
				closed[b.PluginTaskId] = b.Last
				item = dto.ChildrenBatchItem(b.PluginTaskId, b.Items, b.Last)
			default:
				return "非法提交帧"
			}
			select {
			case items <- item:
			case <-ctx.Done():
				return "提交中断"
			}
		}
	}
	outcome.Failure = pump()
	close(items)
	return stream.SendAndClose(<-result)
}

// HostDeps 主程序侧提供给 HostService / LibraryQuery 的依赖
type HostDeps struct {
	ResolveSubmit dto.SubmitResolver
	dto.StorageProvider
	dto.PluginRootProvider
	dto.TaskCreateProvider
	dto.FrontendEventProvider
	dto.LibraryQueryProvider
	dto.PreferenceProvider
	dto.ProxyResolveProvider
	LogFunc func(level int32, template string, args []string, loggerName string)
}

// HostServiceServer HostService 的 gRPC 服务端实现
type HostServiceServer struct {
	submitIdle  time.Duration
	submissions chan struct{}
	gen.UnimplementedHostServiceServer
	deps HostDeps
}

// NewHostServiceServer 创建 HostService gRPC 服务端
func NewHostServiceServer(deps HostDeps) *HostServiceServer {
	return &HostServiceServer{deps: deps, submissions: make(chan struct{}, 4), submitIdle: liveness.ReaderIdleTimeout}
}

// RegisterHostService 将 HostService 与 LibraryQuery 注册到 gRPC server
// （GRPCBroker 反向连接上服务插件的服务面）
func RegisterHostService(s *grpc.Server, deps HostDeps) {
	gen.RegisterHostServiceServer(s, NewHostServiceServer(deps))
	// 未注入 LibraryQueryProvider 时不注册 LibraryQuery：插件查询调用得 gRPC Unimplemented
	if deps.LibraryQueryProvider != nil {
		gen.RegisterLibraryQueryServer(s, &libraryQueryServer{provider: deps.LibraryQueryProvider})
	}
}

func (s *HostServiceServer) GetValue(ctx context.Context, req *gen.StorageKeyRequest) (*gen.StorageValueResponse, error) {
	v, err := s.deps.GetValue(ctx, req.Key)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return &gen.StorageValueResponse{}, nil // key 不存在：零值（Value="", SchemaVersion=0）
	}
	return &gen.StorageValueResponse{Value: v.Value, SchemaVersion: v.SchemaVersion}, nil
}

func (s *HostServiceServer) SetValue(ctx context.Context, req *gen.StorageEntryRequest) (*gen.Empty, error) {
	return &gen.Empty{}, s.deps.SetValue(ctx, req.Key, req.Value)
}

func (s *HostServiceServer) SetValueEncrypted(ctx context.Context, req *gen.StorageEntryRequest) (*gen.Empty, error) {
	return &gen.Empty{}, s.deps.SetValueEncrypted(ctx, req.Key, req.Value)
}

func (s *HostServiceServer) DeleteValue(ctx context.Context, req *gen.StorageKeyRequest) (*gen.Empty, error) {
	return &gen.Empty{}, s.deps.DeleteValue(ctx, req.Key)
}

func (s *HostServiceServer) GetAllValues(ctx context.Context, req *gen.Empty) (*gen.AllStorageValuesResponse, error) {
	values, err := s.deps.GetAllValues(ctx)
	if err != nil {
		return nil, err
	}
	return &gen.AllStorageValuesResponse{Values: values}, nil
}

// preferenceProvider 偏好域依赖取用：未注入（宿主未装配偏好服务）时以 Unimplemented
// 语义码拒绝，与 LibraryQuery 未注册时插件的调用形态一致
func (s *HostServiceServer) preferenceProvider() (dto.PreferenceProvider, error) {
	if s.deps.PreferenceProvider == nil {
		return nil, status.Error(codes.Unimplemented, "偏好域能力未配置")
	}
	return s.deps.PreferenceProvider, nil
}

func (s *HostServiceServer) GetPreference(ctx context.Context, req *gen.PreferenceKeyRequest) (*gen.PreferenceGetResponse, error) {
	provider, err := s.preferenceProvider()
	if err != nil {
		return nil, err
	}
	v, ok, err := provider.GetPreference(ctx, req.Key)
	if err != nil {
		return nil, err
	}
	// 无记录经显式 ok=false 下行而非错误：无记录是合法状态（用户已删除或从未写入）
	return &gen.PreferenceGetResponse{Ok: ok, Value: v}, nil
}

func (s *HostServiceServer) SetPreference(ctx context.Context, req *gen.PreferenceEntryRequest) (*gen.Empty, error) {
	provider, err := s.preferenceProvider()
	if err != nil {
		return nil, err
	}
	return &gen.Empty{}, provider.SetPreference(ctx, req.Key, req.Value)
}

func (s *HostServiceServer) ListMyPreferences(ctx context.Context, req *gen.Empty) (*gen.PreferenceListResponse, error) {
	provider, err := s.preferenceProvider()
	if err != nil {
		return nil, err
	}
	keys, err := provider.ListMyPreferences(ctx)
	if err != nil {
		return nil, err
	}
	return &gen.PreferenceListResponse{Keys: keys}, nil
}

// ResolveProxy 代理解析桥接：未注入 ProxyResolveProvider（宿主未装配代理解析）时以
// Unimplemented 语义码拒绝，与偏好域未配置的降级形态一致
func (s *HostServiceServer) ResolveProxy(ctx context.Context, req *gen.ResolveProxyRequest) (*gen.ResolveProxyResponse, error) {
	if s.deps.ProxyResolveProvider == nil {
		return nil, status.Error(codes.Unimplemented, "代理解析能力未配置")
	}
	proxyURL, source, err := s.deps.ProxyResolveProvider.ResolveProxy(ctx, req.ExplicitUrl, req.RequestUrl)
	if err != nil {
		return nil, err
	}
	return &gen.ResolveProxyResponse{ProxyUrl: proxyURL, Source: source}, nil
}

func (s *HostServiceServer) CreateTask(ctx context.Context, req *gen.CreateTaskRequest) (*gen.CreateTaskResponse, error) {
	result, err := s.deps.CreateTask(ctx, req.Url)
	if err != nil {
		return nil, err
	}
	return &gen.CreateTaskResponse{
		Succeed:       result.Succeed,
		AddedQuantity: int32(result.AddedQuantity),
		Msg:           result.Msg,
	}, nil
}

func (s *HostServiceServer) GetPluginRoot(ctx context.Context, req *gen.GetPluginRootRequest) (*gen.GetPluginRootResponse, error) {
	path := s.deps.GetPluginRoot(ctx, req.IsRelative)
	return &gen.GetPluginRootResponse{Path: path}, nil
}

func (s *HostServiceServer) Log(ctx context.Context, req *gen.LogRequest) (*gen.Empty, error) {
	if s.deps.LogFunc != nil {
		s.deps.LogFunc(req.Level, req.Template, req.Args, req.LoggerName)
	}
	return &gen.Empty{}, nil
}

func (s *HostServiceServer) PublishToFrontend(ctx context.Context, req *gen.PublishToFrontendRequest) (*gen.Empty, error) {
	if err := s.deps.PublishToFrontend(req.Topic, req.Data); err != nil {
		return nil, err
	}
	return &gen.Empty{}, nil
}

func (s *HostServiceServer) SubscribeFrontend(req *gen.SubscribeFrontendRequest, stream grpc.ServerStreamingServer[gen.FrontendMessage]) error {
	ch := make(chan []byte, 16)
	cancel, err := s.deps.SubscribeFrontend(req.Topic, func(data []byte) {
		ch <- data
	})
	if err != nil {
		return err
	}
	defer cancel()

	for {
		select {
		case data := <-ch:
			if err := stream.Send(&gen.FrontendMessage{Topic: req.Topic, Data: data}); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

func (s *HostServiceServer) UnsubscribeFrontend(ctx context.Context, req *gen.UnsubscribeFrontendRequest) (*gen.Empty, error) {
	return &gen.Empty{}, s.deps.UnsubscribeFrontend(req.Topic)
}

// ========== Provider 接口（定义在 dto 包中，HostDeps 在此引用）==========

// ========== GRPCPluginClient ==========

// GRPCPluginClient 封装插件侧的 gRPC 客户端接口
type GRPCPluginClient struct {
	Lifecycle       gen.PluginLifecycleClient
	WorkFetch       gen.WorkFetchServiceClient
	Browser         gen.SiteBrowserServiceClient
	SiteAuthorFetch gen.SiteAuthorFetchServiceClient
	HostServiceId   uint32 // GRPCBroker 上 HostService 的 ID，传递给插件 Activate
}

// DiscoverPluginServices 通过 gRPC 连接发现插件服务
func DiscoverPluginServices(conn *grpc.ClientConn) *GRPCPluginClient {
	return &GRPCPluginClient{
		Lifecycle:       gen.NewPluginLifecycleClient(conn),
		WorkFetch:       gen.NewWorkFetchServiceClient(conn),
		Browser:         gen.NewSiteBrowserServiceClient(conn),
		SiteAuthorFetch: gen.NewSiteAuthorFetchServiceClient(conn),
	}
}

// GetGRPCConn 从 hashicorp/go-plugin client 获取 gRPC 连接
func GetGRPCConn(pluginClient *plugin.Client) (*grpc.ClientConn, error) {
	rpcClient, err := pluginClient.Client()
	if err != nil {
		return nil, fmt.Errorf("failed to get plugin client: %w", err)
	}
	_, err = rpcClient.Dispense("library_squirrel")
	if err != nil {
		return nil, fmt.Errorf("failed to dispense plugin: %w", err)
	}
	return nil, fmt.Errorf("GetGRPCConn: use rpcClient.Conn() instead")
}
