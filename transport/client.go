package transport

import (
	"context"
	"errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"io"
	"time"

	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"github.com/lvfeng-z/library-squirrel-sdk/liveness"
	"google.golang.org/grpc"
)

// callOpts 插件侧向宿主发起调用时的 per-call 选项:放开单条消息接收上限,使插件收宿主
// 响应(GetValue/GetAllValues 等,如大库会话快照)不受 grpc-go 客户端 4MB 默认值限制。
// 与 liveness.MaxRecvMsgSize 同源,宿主与插件双向通道使用同一常量。
var callOpts = []grpc.CallOption{grpc.MaxCallRecvMsgSize(liveness.MaxRecvMsgSize)}

func (c *PluginContextClient) SubmitTasks(ctx context.Context, extension string, source dto.SubmitSource) (*dto.SubmitReceipt, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.hostClient.SubmitTasks(ctx, grpc.MaxCallRecvMsgSize(liveness.MaxRecvMsgSize), grpc.MaxCallSendMsgSize(liveness.MaxRecvMsgSize))
	attempted := false
	lost := func(err error) (*dto.SubmitReceipt, error) {
		state := dto.SubmitRejected
		if attempted {
			state = dto.SubmitUnknown
		}
		if status.Code(err) == codes.Unimplemented {
			err = errors.New("宿主不支持直接提交，请升级宿主")
		}
		return &dto.SubmitReceipt{State: state, Detail: err.Error()}, err
	}
	if err != nil {
		return lost(err)
	}
	finish := func() (*dto.SubmitReceipt, error) {
		r, e := stream.CloseAndRecv()
		if e != nil {
			return lost(e)
		}
		if r == nil || r.State == "" {
			return lost(io.ErrUnexpectedEOF)
		}
		return r, nil
	}
	if err = stream.Send(&gen.SubmitFrame{Body: &gen.SubmitFrame_ExtensionId{ExtensionId: extension}}); err != nil {
		return finish()
	}
	frames := make(chan *gen.SubmitFrame)
	go func() {
		emit := func(id string, it *dto.CreateStreamItem) error {
			f := &gen.SubmitFrame{ItemId: id}
			switch {
			case it == nil:
				return errors.New("空任务")
			case it.Task() != nil:
				f.Body = &gen.SubmitFrame_Task{Task: it.Task()}
			case it.ChildrenBatch() != nil:
				f.Body = &gen.SubmitFrame_Batch{Batch: it.ChildrenBatch()}
			default:
				return errors.New("空任务")
			}
			if proto.Size(f) > liveness.MaxRecvMsgSize {
				return errors.New("提交帧过大")
			}
			select {
			case frames <- proto.Clone(f).(*gen.SubmitFrame):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		end := gen.SubmitEnd_COMPLETE
		if e := source(ctx, emit); errors.Is(e, context.Canceled) {
			end = gen.SubmitEnd_CANCELLED
		} else if e != nil {
			end = gen.SubmitEnd_FAILED
		}
		select {
		case frames <- &gen.SubmitFrame{Body: &gen.SubmitFrame_End{End: end}}:
		case <-ctx.Done():
		}
	}()
	tick := time.NewTicker(liveness.HeartbeatInterval)
	defer tick.Stop()
	for {
		var f *gen.SubmitFrame
		select {
		case <-ctx.Done():
			return lost(ctx.Err())
		case <-stream.Context().Done():
			return finish()
		case <-tick.C:
			f = &gen.SubmitFrame{Body: &gen.SubmitFrame_Heartbeat{Heartbeat: &gen.Heartbeat{}}}
		case f = <-frames:
			if f.GetTask() != nil || f.GetBatch() != nil {
				attempted = true
			}
		}
		if err = stream.Send(f); err != nil || f.GetEnd() != 0 {
			return finish()
		}
	}
}

// PluginContextClient 插件侧的 PluginContext 实现，通过 gRPC 调用主程序的 HostService 与 LibraryQuery
type PluginContextClient struct {
	hostClient     gen.HostServiceClient
	queryClient    gen.LibraryQueryClient
	logger         dto.Logger
	mainWindowHWND uintptr
	subCancelFuncs map[string]context.CancelFunc
}

// NewPluginContextClient 创建基于 gRPC 的 PluginContext 客户端
func NewPluginContextClient(conn *grpc.ClientConn) *PluginContextClient {
	return &PluginContextClient{
		hostClient:     gen.NewHostServiceClient(conn),
		queryClient:    gen.NewLibraryQueryClient(conn),
		logger:         NewGRPCLogger(gen.NewHostServiceClient(conn)),
		subCancelFuncs: make(map[string]context.CancelFunc),
	}
}

// SetMainWindowHandle 设置主窗口句柄
func (c *PluginContextClient) SetMainWindowHandle(hwnd uintptr) {
	c.mainWindowHWND = hwnd
}

func (c *PluginContextClient) GetValue(key string) (*dto.StorageValue, error) {
	resp, err := c.hostClient.GetValue(context.Background(), &gen.StorageKeyRequest{Key: key}, callOpts...)
	if err != nil {
		return nil, err
	}
	return &dto.StorageValue{Value: resp.Value, SchemaVersion: resp.SchemaVersion}, nil
}

func (c *PluginContextClient) SetValue(key string, value string) error {
	_, err := c.hostClient.SetValue(context.Background(), &gen.StorageEntryRequest{
		Key:   key,
		Value: value,
	}, callOpts...)
	return err
}

func (c *PluginContextClient) SetValueEncrypted(key string, value string) error {
	_, err := c.hostClient.SetValueEncrypted(context.Background(), &gen.StorageEntryRequest{
		Key:   key,
		Value: value,
	}, callOpts...)
	return err
}

func (c *PluginContextClient) DeleteValue(key string) error {
	_, err := c.hostClient.DeleteValue(context.Background(), &gen.StorageKeyRequest{Key: key}, callOpts...)
	return err
}

func (c *PluginContextClient) GetAllValues() (map[string]*dto.StorageValue, error) {
	resp, err := c.hostClient.GetAllValues(context.Background(), &gen.Empty{}, callOpts...)
	if err != nil {
		return nil, err
	}
	return resp.Values, nil
}

func (c *PluginContextClient) GetPreference(key string) (*dto.PreferenceValue, bool, error) {
	resp, err := c.hostClient.GetPreference(context.Background(), &gen.PreferenceKeyRequest{Key: key}, callOpts...)
	if err != nil {
		return nil, false, err
	}
	if !resp.Ok {
		// 无记录是合法状态（用户已删除或从未写入），不是错误——调用方据此重新发起问答
		return nil, false, nil
	}
	return resp.Value, true, nil
}

func (c *PluginContextClient) SetPreference(key string, value *dto.PreferenceValue) error {
	_, err := c.hostClient.SetPreference(context.Background(), &gen.PreferenceEntryRequest{
		Key:   key,
		Value: value,
	}, callOpts...)
	return err
}

func (c *PluginContextClient) ListMyPreferences() ([]string, error) {
	resp, err := c.hostClient.ListMyPreferences(context.Background(), &gen.Empty{}, callOpts...)
	if err != nil {
		return nil, err
	}
	return resp.Keys, nil
}

// ResolveProxy 代理解析。时限（1 秒）由插件→主程序拨号的一元拦截器经归类表自动
// 套上（liveness.PreresolutionTimeout，插件回拨主程序的拨号点见 plugin_server.go
// 激活处理器）；原客户端自写的 1 秒常量与显式时限移除，数值不变。失败/超时由
// proxy 包的降级链接住，出网请求不因解析失败或超时而失败
func (c *PluginContextClient) ResolveProxy(explicitURL, requestURL string) (string, string, error) {
	resp, err := c.hostClient.ResolveProxy(context.Background(), &gen.ResolveProxyRequest{
		ExplicitUrl: explicitURL,
		RequestUrl:  requestURL,
	}, callOpts...)
	if err != nil {
		return "", "", err
	}
	return resp.ProxyUrl, resp.Source, nil
}

func (c *PluginContextClient) CreateTask(url string) (*dto.CreateTaskResult, error) {
	resp, err := c.hostClient.CreateTask(context.Background(), &gen.CreateTaskRequest{Url: url}, callOpts...)
	if err != nil {
		return nil, err
	}
	return &dto.CreateTaskResult{
		Succeed:       resp.Succeed,
		AddedQuantity: int(resp.AddedQuantity),
		Msg:           resp.Msg,
	}, nil
}

func (c *PluginContextClient) GetPluginRoot(isRelative bool) string {
	resp, err := c.hostClient.GetPluginRoot(context.Background(), &gen.GetPluginRootRequest{
		IsRelative: isRelative,
	}, callOpts...)
	if err != nil {
		return ""
	}
	return resp.Path
}

func (c *PluginContextClient) GetMainWindowHandle() uintptr {
	return c.mainWindowHWND
}

func (c *PluginContextClient) Infof(template string, args ...any) { c.logger.Infof(template, args...) }
func (c *PluginContextClient) Debugf(template string, args ...any) {
	c.logger.Debugf(template, args...)
}
func (c *PluginContextClient) Warnf(template string, args ...any) { c.logger.Warnf(template, args...) }
func (c *PluginContextClient) Errorf(template string, args ...any) {
	c.logger.Errorf(template, args...)
}
func (c *PluginContextClient) GetLogger() dto.Logger { return c.logger }

func (c *PluginContextClient) PublishToFrontend(topic string, data []byte) error {
	_, err := c.hostClient.PublishToFrontend(context.Background(), &gen.PublishToFrontendRequest{
		Topic: topic,
		Data:  data,
	}, callOpts...)
	return err
}

func (c *PluginContextClient) SubscribeFrontend(topic string) (<-chan []byte, error) {
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := c.hostClient.SubscribeFrontend(ctx, &gen.SubscribeFrontendRequest{Topic: topic}, callOpts...)
	if err != nil {
		cancel()
		return nil, err
	}
	c.subCancelFuncs[topic] = cancel

	ch := make(chan []byte, 16)
	go func() {
		defer close(ch)
		for {
			msg, err := stream.Recv()
			if err == io.EOF || err != nil {
				return
			}
			select {
			case ch <- msg.Data:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (c *PluginContextClient) UnsubscribeFrontend(topic string) error {
	if cancel, ok := c.subCancelFuncs[topic]; ok {
		cancel()
		delete(c.subCancelFuncs, topic)
	}
	_, err := c.hostClient.UnsubscribeFrontend(context.Background(), &gen.UnsubscribeFrontendRequest{Topic: topic}, callOpts...)
	return err
}

// 能力族满足性编译期断言：PluginContextClient 实现全部能力族与复合接口
// （族定义见 dto/context.go——任一族增改方法而客户端未跟进，此处编译期即失败，
// 与 dto 包内 TestContextFamiliesPartition 的划分不变量互为表里）
var (
	_ dto.KVStore        = (*PluginContextClient)(nil)
	_ dto.Preference     = (*PluginContextClient)(nil)
	_ dto.Proxy          = (*PluginContextClient)(nil)
	_ dto.TaskTrigger    = (*PluginContextClient)(nil)
	_ dto.FrontendEvents = (*PluginContextClient)(nil)
	_ dto.Environment    = (*PluginContextClient)(nil)
	_ dto.LibraryQuery   = (*PluginContextClient)(nil)
	_ dto.LogSink        = (*PluginContextClient)(nil)
	_ dto.PluginContext  = (*PluginContextClient)(nil)
)
