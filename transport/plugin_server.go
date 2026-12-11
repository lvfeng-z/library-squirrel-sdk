package transport

import (
	"context"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"github.com/lvfeng-z/library-squirrel-sdk/liveness"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ========== PluginLifecycleServer ==========

type lifecycleServer struct {
	gen.UnimplementedPluginLifecycleServer
	onActivate func(pluginCtx dto.PluginContext)
	onShutdown func()
	// onSettingChanged 设置变更处置函数（可选）；SettingChanged 通知到达时分派到它
	onSettingChanged dto.SettingChangeHandler
	// pluginCtx Activate 时构造的插件上下文，供 SettingChanged 分派注入；
	// mu 保护其 Activate 写入与 SettingChanged 读取（两 RPC 可并发到达）
	pluginCtx dto.PluginContext
	mu        sync.Mutex
	broker    *plugin.GRPCBroker
}

func (s *lifecycleServer) Activate(ctx context.Context, req *gen.ActivateRequest) (*gen.ActivateResponse, error) {
	// 宿主契约版本落进程级原子值：心跳等按版本门控的能力据此判断
	//（经 HostContractVersion 读取），未 Activate 时保持 0（心跳 no-op）
	hostContractVersion.Store(req.HostContractVersion)
	if req.HostServiceId != 0 {
		// 插件回拨主程序的唯一拨号点：改用 go-plugin 的带选项版本挂上
		// liveness.HostDialOptions（一问一答式调用的默认时限拦截器，按方法名查
		// 归类表套时限，插件作者无感知）。此前用无选项的 Dial——插件侧全部宿主
		// 调用无时限，主程序处理器挂死时插件跟着挂死
		conn, err := s.broker.DialWithOptions(req.HostServiceId, liveness.HostDialOptions()...)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "dial host service: %v", err)
		}
		pluginCtx := NewPluginContextClient(conn)
		pluginCtx.SetMainWindowHandle(uintptr(req.MainWindowHandle))
		// 保存供 SettingChanged 分派注入（未注册 Activate 回调时同样保存）
		s.mu.Lock()
		s.pluginCtx = pluginCtx
		s.mu.Unlock()
		if s.onActivate != nil {
			s.onActivate(pluginCtx)
		}
	}
	return &gen.ActivateResponse{}, nil
}

func (s *lifecycleServer) Shutdown(ctx context.Context, req *gen.Empty) (*gen.Empty, error) {
	if s.onShutdown != nil {
		s.onShutdown()
	}
	return &gen.Empty{}, nil
}

// SettingChanged 宿主设置变更通知（保存/重置落库成功后异步推送）：分派到已注册的
// 处置函数，注入 Activate 构造的插件上下文并透传来源与键。未注册处置函数时空操作
// + debug 日志（宿主对全部已激活插件照发通知，未接入的插件静默忽略）；Activate 前
// 到达（无插件上下文）属时序异常，返回 FailedPrecondition。
func (s *lifecycleServer) SettingChanged(ctx context.Context, req *gen.SettingChangedRequest) (*gen.Empty, error) {
	s.mu.Lock()
	pluginCtx := s.pluginCtx
	s.mu.Unlock()
	if pluginCtx == nil {
		return nil, status.Error(codes.FailedPrecondition, "setting changed: 插件尚未 Activate, 无可注入的 PluginContext")
	}
	if s.onSettingChanged == nil {
		log.Printf("[lifecycleServer] 收到 SettingChanged 通知但未注册处置函数, 忽略: source=%s keys=%v", req.GetSource(), req.GetKeys())
		return &gen.Empty{}, nil
	}
	s.onSettingChanged(pluginCtx, req)
	return &gen.Empty{}, nil
}

// ========== WorkFetchServiceServer ==========

type workFetchServer struct {
	gen.UnimplementedWorkFetchServiceServer
	handler dto.WorkFetcher
}

// Create 处理插件任务创建请求的流式响应。协议语义：error 块承载插件业务失败原因
// （用户可读文本），必为流的最后一块——Create 错误返回时仅发单个 error 块即结束流
// （不发 mode 块）；正常返回时 mode 块在前，全部数据块（task 块/子行批次块，契约 21
// 条目形态可交错）之后按结果声明追加收尾块——声明意图时为 intent 块（零任务的成功
// 收尾），否则声明 reason 时为 error 块。
// gRPC status 错误专属基础设施故障（进程崩溃/连接中断/传输异常），不承载插件业务错误。
// handler 实现 dto.HeartbeatCreateFetcher 时走 CreateWithHeartbeat：handler 执行期
// 心跳块可上线（handler 内长等待点显式上报），handler 返回后上报器关闭，
// 结果块发送独占流；未实现时走 Create，行为零变化。
// 调用上下文（stream.Context）透传给 handler（契约 24）：宿主取消/超时本次调用时
// 取消信号随之到达插件，插件在长流程等待点监听 ctx 并尽快收尾。
func (s *workFetchServer) Create(req *gen.CreateRequest, stream grpc.ServerStreamingServer[gen.CreateChunk]) error {
	ctx := stream.Context()
	var result *dto.TaskCreateResult
	var err error
	if hf, ok := s.handler.(dto.HeartbeatCreateFetcher); ok {
		reporter := newCreateHeartbeatReporter(stream.Send, liveness.HeartbeatInterval)
		result, err = hf.CreateWithHeartbeat(ctx, req.Url, reporter)
		reporter.Close()
	} else {
		result, err = s.handler.Create(ctx, req.Url)
	}
	if err != nil {
		return stream.Send(&gen.CreateChunk{
			Payload: &gen.CreateChunk_Error{Error: err.Error()},
		})
	}
	return sendCreateResult(result, stream)
}

// sendCreateResult 发送 Create 成功结果的块序列：mode → 数据块… → 收尾块（声明意图时为
// intent 块，否则声明 reason 时为 error 块）。流式结果双形态（契约 21）：条目形态
//（Items）按条目顺序发 task 块/子行批次块（children_batch 仅流式 mode 合法——条目形态
// 恒为流式，mode 块 is_stream=true）；旧应答形态（Stream）逐条发 task 块，行为零变化。
func sendCreateResult(result *dto.TaskCreateResult, stream grpc.ServerStreamingServer[gen.CreateChunk]) error {
	if err := stream.Send(&gen.CreateChunk{
		Payload: &gen.CreateChunk_Mode{
			Mode: &gen.CreateMode{IsStream: result.IsStream()},
		},
	}); err != nil {
		return err
	}

	if result.IsStream() {
		if err := sendCreateStreamItems(result, stream); err != nil {
			return err
		}
	} else {
		for _, resp := range result.Array() {
			if err := stream.Send(&gen.CreateChunk{
				Payload: &gen.CreateChunk_Task{
					Task: resp,
				},
			}); err != nil {
				return err
			}
		}
	}

	// range 在 channel close 后退出，此处读取意图/reason 满足其「流消费完毕后调用」的时序约定。
	// 意图与 reason 同设时意图生效（意图=成功收尾、error=失败收尾，互斥语义，不发混杂块）
	if kind, message := result.Intent(); kind != dto.CreateIntentNone {
		return stream.Send(&gen.CreateChunk{
			Payload: &gen.CreateChunk_Intent{
				Intent: &gen.CreateIntent{Kind: createIntentKindToProto(kind), Message: message},
			},
		})
	}
	if reason := result.Reason(); reason != "" {
		return stream.Send(&gen.CreateChunk{
			Payload: &gen.CreateChunk_Error{Error: reason},
		})
	}
	return nil
}

// createDrainHeartbeatInterval 排水期空闲心跳间隔（包级变量=测试注入缝；生产取
// liveness.HeartbeatInterval 与 handler 期上报器同源同拍）
var createDrainHeartbeatInterval = liveness.HeartbeatInterval

// sendCreateStreamItems 发送流式结果的数据块序列：条目形态（Items 非 nil）按条目形态发
// task 块/children_batch 块（块序即条目序）；旧应答形态（Stream）逐条发 task 块。
// 条目无有效形态（task/children_batch 皆空）属插件侧编程错误，中止流并返回错误
//（不静默跳过——半途丢块会破坏按父 ID 聚合的收批语义）。
// 排水期空闲心跳（延迟发射形态的批间隙喂窗，2026-10-31 真实库批间隙 >60s 误杀收流的
// 根治点）：延迟发射插件（如 localImport 工作台创建链）的 handler 提前返回条目通道、
// 核对与发射长活在其后台 goroutine——handler 期上报器已随 handler 返回关闭（Create
// :101-104），排水环是流的唯一写者，条目间隙（插件侧域核对/批构造等待点）静默逾心跳
// 间隔时由本环直发心跳块，宿主接收泵的空闲窗由此得喂（心跳块豁免窗口重置）。
func sendCreateStreamItems(result *dto.TaskCreateResult, stream grpc.ServerStreamingServer[gen.CreateChunk]) error {
	heartbeat := time.NewTicker(createDrainHeartbeatInterval)
	defer heartbeat.Stop()
	if items := result.Items(); items != nil {
		for {
			it, ok, err := recvStreamItemWithHeartbeat(items, stream, heartbeat)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			var chunk *gen.CreateChunk
			switch {
			case it == nil:
				return fmt.Errorf("create 流发射条目为 nil，流中止")
			case it.Task() != nil:
				chunk = &gen.CreateChunk{Payload: &gen.CreateChunk_Task{Task: it.Task()}}
			case it.ChildrenBatch() != nil:
				chunk = &gen.CreateChunk{Payload: &gen.CreateChunk_ChildrenBatch{ChildrenBatch: it.ChildrenBatch()}}
			default:
				return fmt.Errorf("create 流发射条目无有效形态（task/children_batch 皆空），流中止")
			}
			if err := stream.Send(chunk); err != nil {
				return err
			}
		}
	}
	for {
		resp, ok, err := recvStreamItemWithHeartbeat(result.Stream(), stream, heartbeat)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := stream.Send(&gen.CreateChunk{
			Payload: &gen.CreateChunk_Task{
				Task: resp,
			},
		}); err != nil {
			return err
		}
	}
}

// recvStreamItemWithHeartbeat 排水期带空闲心跳的条目接收：条目到达即返回（心跳窗口按次
// 独立起算，条目/心跳任一到达即重置）；等待逾心跳间隔时向流发送一个心跳块并继续等待。
// 单写者纪律：仅由 sendCreateStreamItems 排水环调用（handler 期上报器已随 handler 返回
// 关闭，流上无并发写）；心跳块发送失败按流错误透出中止排水。
func recvStreamItemWithHeartbeat[T any](ch <-chan T, stream grpc.ServerStreamingServer[gen.CreateChunk], heartbeat *time.Ticker) (T, bool, error) {
	for {
		select {
		case v, ok := <-ch:
			if !ok {
				var zero T
				return zero, false, nil
			}
			return v, true, nil
		case <-heartbeat.C:
			if err := stream.Send(&gen.CreateChunk{Payload: &gen.CreateChunk_Heartbeat{Heartbeat: &gen.Heartbeat{}}}); err != nil {
				var zero T
				return zero, false, err
			}
		}
	}
}

// createIntentKindToProto 意图信号两态 DTO → proto（未声明意图的 None 不到达此处：
// 调用方已按 kind != CreateIntentNone 判定在场）
func createIntentKindToProto(kind dto.CreateIntentKind) gen.CreateIntentKind {
	switch kind {
	case dto.CreateIntentToParse:
		return gen.CreateIntentKind_CREATE_INTENT_KIND_TO_PARSE
	case dto.CreateIntentCancelled:
		return gen.CreateIntentKind_CREATE_INTENT_KIND_CANCELLED
	default:
		return gen.CreateIntentKind_CREATE_INTENT_KIND_UNSPECIFIED
	}
}

// CreateWorkInfo 调用上下文透传给 handler（契约 24）：宿主取消/超时本次调用时随之取消
func (s *workFetchServer) CreateWorkInfo(ctx context.Context, req *gen.CreateWorkInfoRequest) (*gen.WorkResponse, error) {
	task := req.Task
	workResp, err := s.handler.CreateWorkInfo(ctx, task)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "createWorkInfo failed: %v", err)
	}
	return workResp, nil
}

func (s *workFetchServer) Start(stream gen.WorkFetchService_StartServer) error {
	ctx := stream.Context()
	// 首帧:StartRequest
	frame, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.Internal, "start: 收首帧失败: %v", err)
	}
	startReq := frame.GetStart()
	if startReq == nil {
		return status.Errorf(codes.InvalidArgument, "start: 首帧必须为 StartRequest")
	}
	task := startReq.Task
	// 心跳上报器随 ctx 注入（handler 内经 dto.HeartbeatFromContext 取用），
	// handler 返回后立即关闭，serveSpecsPull 的首响应与数据块发送独占流
	reporter := newStreamHeartbeatReporter(stream.Send, liveness.HeartbeatInterval)
	specs, workResp, err := s.handler.Start(dto.WithHeartbeat(ctx, reporter), task, startReq.StoreRoles)
	reporter.Close()
	if err != nil {
		return status.Errorf(codes.Internal, "start failed: %v", err)
	}
	return serveSpecsPull(ctx, stream.Send, func() (*gen.PullRequest, error) {
		f, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		return f.GetPull(), nil
	}, specs, workResp)
}

// Retry 调用上下文透传给 handler（契约 24）：宿主取消/超时本次调用时随之取消
func (s *workFetchServer) Retry(ctx context.Context, req *gen.RetryRequest) (*gen.WorkResponse, error) {
	task := req.Task
	workResp, err := s.handler.Retry(ctx, task)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "retry failed: %v", err)
	}
	return workResp, nil
}

// Pause 调用上下文透传给 handler（契约 24）：宿主取消/超时本次调用时随之取消
func (s *workFetchServer) Pause(ctx context.Context, req *gen.TaskResParamMessage) (*gen.Empty, error) {
	param := req.Param
	if err := s.handler.Pause(ctx, param); err != nil {
		return nil, status.Errorf(codes.Internal, "pause failed: %v", err)
	}
	return &gen.Empty{}, nil
}

// Stop 调用上下文透传给 handler（契约 24）：宿主取消/超时本次调用时随之取消
func (s *workFetchServer) Stop(ctx context.Context, req *gen.TaskResParamMessage) (*gen.Empty, error) {
	param := req.Param
	if err := s.handler.Stop(ctx, param); err != nil {
		return nil, status.Errorf(codes.Internal, "stop failed: %v", err)
	}
	return &gen.Empty{}, nil
}

func (s *workFetchServer) Resume(stream gen.WorkFetchService_ResumeServer) error {
	ctx := stream.Context()
	// 首帧:TaskResumeParamMessage
	frame, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.Internal, "resume: 收首帧失败: %v", err)
	}
	resumeReq := frame.GetResume()
	if resumeReq == nil {
		return status.Errorf(codes.InvalidArgument, "resume: 首帧必须为 TaskResumeParamMessage")
	}
	param := protoToTaskResumeParam(resumeReq.Param)
	// 心跳上报器随 ctx 注入，handler 返回后立即关闭，首响应与数据块发送独占流
	//（语义同 Start，三流同一生命周期舞步）
	reporter := newStreamHeartbeatReporter(stream.Send, liveness.HeartbeatInterval)
	specs, workResp, err := s.handler.Resume(dto.WithHeartbeat(ctx, reporter), param)
	reporter.Close()
	if err != nil {
		return status.Errorf(codes.Internal, "resume failed: %v", err)
	}
	return serveSpecsPull(ctx, stream.Send, func() (*gen.PullRequest, error) {
		f, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		return f.GetPull(), nil
	}, specs, workResp)
}

// QueryWorkSetOrder 查询作品集内作品原站顺序（主程序作品入库后拉取，仅写 site_sort_order）
// 可选能力：插件未实现 dto.WorkOrderQuerier 时返回空响应（site_sort_order 保持空，仅本地序）
func (s *workFetchServer) QueryWorkSetOrder(ctx context.Context, req *gen.QueryWorkSetOrderRequest) (*gen.QueryWorkSetOrderResponse, error) {
	querier, ok := s.handler.(dto.WorkOrderQuerier)
	if !ok {
		return &gen.QueryWorkSetOrderResponse{}, nil
	}
	entries, err := querier.QueryWorkSetOrder(req.GetSiteId(), req.GetSiteWorkSetId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "queryWorkSetOrder failed: %v", err)
	}
	return &gen.QueryWorkSetOrderResponse{Entries: entries}, nil
}

// QueryWorkSetRelations 查询本作品集的父集关系 + 在各父集下的原站序（主程序作品入库后拉取，仅写 site_sort_order）
// 可选能力：插件未实现 dto.WorkSetRelationQuerier 时返回空响应（site_sort_order 保持空，作品集层级不生效）
func (s *workFetchServer) QueryWorkSetRelations(ctx context.Context, req *gen.QueryWorkSetRelationsRequest) (*gen.QueryWorkSetRelationsResponse, error) {
	querier, ok := s.handler.(dto.WorkSetRelationQuerier)
	if !ok {
		return &gen.QueryWorkSetRelationsResponse{}, nil
	}
	parents, err := querier.QueryWorkSetRelations(req.GetSiteId(), req.GetSiteWorkSetId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "queryWorkSetRelations failed: %v", err)
	}
	return &gen.QueryWorkSetRelationsResponse{Parents: parents}, nil
}

// closeSpecReaders 关闭所有 spec 的 reader(忽略 nil)
func closeSpecReaders(specs []*dto.StoreSpec) {
	for _, sp := range specs {
		if sp != nil && sp.ReadCloser != nil {
			_ = sp.ReadCloser.Close()
		}
	}
}

// pullReadResult 单次 reader.Read 的结果,供 goroutine + select 把阻塞读的结果传回主循环
type pullReadResult struct {
	n   int
	err error
}

// serveSpecsPull 发送 WorkResponse(可选)+ Specs 声明,随后进入 pull 循环:
// Recv(PullRequest) → 按 role 选 reader → reader.Read(max_bytes) 一批 → Send(data/eof/error)。
// reader.Read 由主程序按需驱动,reader 不领先主程序落盘(主程序保证持久化的前提)。
// ctx 为 gRPC stream context:主程序取消任务时 ctx Done,若 reader.Read 正阻塞在网络,
// 通过 Close reader 令其返回(合规 reader 的 Close 可中断在途 Read),使 serveSpecsPull 及时退出。
func serveSpecsPull(
	ctx context.Context,
	send func(*gen.StreamChunk) error,
	recvPull func() (*gen.PullRequest, error),
	specs []*dto.StoreSpec, workResp *dto.WorkResponse,
) error {
	defer closeSpecReaders(specs)
	if workResp != nil {
		if err := send(&gen.StreamChunk{Payload: &gen.StreamChunk_WorkResponse{WorkResponse: workResp}}); err != nil {
			return err
		}
	}
	if err := send(&gen.StreamChunk{Payload: &gen.StreamChunk_Specs{Specs: storeSpecsToProto(specs)}}); err != nil {
		return err
	}

	// readers 按 spec 顺序(specIndex 索引);同 role 多 spec 各自独立 reader,替代旧 map[role] 同 role 覆盖
	readers := make([]io.ReadCloser, len(specs))
	for i, sp := range specs {
		if sp != nil && sp.ReadCloser != nil {
			readers[i] = sp.ReadCloser
		}
	}
	completed := make([]bool, len(readers))
	completedCount := 0
	totalReaders := 0
	for _, r := range readers {
		if r != nil {
			totalReaders++
		}
	}
	buf := make([]byte, 32*1024)
	for {
		pull, err := recvPull()
		if err == io.EOF {
			return nil // 主程序关闭发送侧
		}
		if err != nil {
			return err
		}
		if pull == nil {
			continue
		}
		// role 字段编码 "role#specIndex"(主程序 recvSpecsAndPull 编码),解析回纯 role + spec 索引
		encodedRole := pull.GetRole()
		role, specIdx := DecodePullRole(encodedRole)
		if specIdx < 0 || specIdx >= len(readers) || readers[specIdx] == nil {
			if e := send(&gen.StreamChunk{Role: encodedRole, Payload: &gen.StreamChunk_Error{Error: fmt.Sprintf("未知 spec 索引: %d (role=%s)", specIdx, role)}}); e != nil {
				return e
			}
			continue
		}
		if completed[specIdx] {
			if e := send(&gen.StreamChunk{Role: encodedRole, Payload: &gen.StreamChunk_Eof{Eof: true}}); e != nil {
				return e
			}
			continue
		}
		reader := readers[specIdx]
		maxN := int(pull.GetMaxBytes())
		if maxN <= 0 || maxN > len(buf) {
			maxN = len(buf)
		}
		// reader.Read 可能阻塞在网络、不响应 ctx;用 goroutine + select 让 ctx 取消可中断:
		// ctx Done 时 Close reader,合规 reader 的 Close 会让阻塞的 Read 返回,
		// goroutine 随后写入 buffered channel 退出,无泄漏。
		ch := make(chan pullReadResult, 1)
		go func() {
			n, err := reader.Read(buf[:maxN])
			ch <- pullReadResult{n, err}
		}()
		select {
		case <-ctx.Done():
			// ctx 取消时 reader.Read 可能恰好完成,chunk 被丢弃(reader 内部 offset 已推进而主程序未落盘)。
			// 仅记录丢包窗口命中(n>0)作长期哨兵;常态(Read 阻塞或 n=0)静默。
			select {
			case res := <-ch:
				if res.n > 0 {
					log.Printf("[serveSpecsPull] 丢包窗口命中: ctx 取消时 reader.Read 已完成, 丢弃 %d 字节 role=%s err=%v", res.n, role, res.err)
				}
			default:
			}
			reader.Close()
			return ctx.Err()
		case res := <-ch:
			n, readErr := res.n, res.err
			if n > 0 {
				if e := send(&gen.StreamChunk{Role: encodedRole, Payload: &gen.StreamChunk_Data{Data: append([]byte(nil), buf[:n]...)}}); e != nil {
					return e
				}
			}
			if readErr == io.EOF {
				if e := send(&gen.StreamChunk{Role: encodedRole, Payload: &gen.StreamChunk_Eof{Eof: true}}); e != nil {
					return e
				}
				completed[specIdx] = true
				completedCount++
				if completedCount == totalReaders {
					return nil // 全部 reader EOF
				}
			} else if readErr != nil {
				if e := send(&gen.StreamChunk{Role: encodedRole, Payload: &gen.StreamChunk_Error{Error: readErr.Error()}}); e != nil {
					return e
				}
				completed[specIdx] = true
				completedCount++
				if completedCount == totalReaders {
					return nil
				}
			}
		}
	}
}

// ========== SiteBrowserServiceServer ==========

type siteBrowserServer struct {
	gen.UnimplementedSiteBrowserServiceServer
	browser dto.SiteBrowser
}

func (s *siteBrowserServer) Open(ctx context.Context, req *gen.BrowserRequest) (*gen.Empty, error) {
	if err := s.browser.Open(); err != nil {
		return nil, status.Errorf(codes.Internal, "open browser failed: %v", err)
	}
	return &gen.Empty{}, nil
}

func (s *siteBrowserServer) Close(ctx context.Context, req *gen.BrowserRequest) (*gen.Empty, error) {
	if err := s.browser.Close(); err != nil {
		return nil, status.Errorf(codes.Internal, "close browser failed: %v", err)
	}
	return &gen.Empty{}, nil
}

// ========== SiteAuthorFetchServiceServer ==========

type siteAuthorFetchServer struct {
	gen.UnimplementedSiteAuthorFetchServiceServer
	fetchers map[string]dto.SiteAuthorFetcher
}

// FetchSiteAuthorInfo 服务端流式拉取：按请求 extensionId 分派到对应条目实现（表内未命中
// 该条目 id 返回 InvalidArgument），流与 stream.Send 直通给插件处理器（dto 层 send 回调，
// 复用 gen 生成的 stream.Send，无中间缓冲）。处理器错误按 Internal 转译。
func (s *siteAuthorFetchServer) FetchSiteAuthorInfo(req *gen.FetchSiteAuthorInfoRequest, stream grpc.ServerStreamingServer[gen.AuthorInfoChunk]) error {
	fetcher, ok := s.fetchers[req.GetExtensionId()]
	if !ok {
		return status.Errorf(codes.InvalidArgument, "siteAuthorFetch 条目未注册: %q", req.GetExtensionId())
	}
	if err := fetcher.FetchSiteAuthorInfo(stream.Context(), req, stream.Send); err != nil {
		return status.Errorf(codes.Internal, "fetchSiteAuthorInfo failed: %v", err)
	}
	return nil
}

// ========== 转换函数 ==========
// 别名类型(dto=gen,如 TaskDTO/WorkDTO/WorkResponse/TaskCreateResponse 等)在 gRPC 边界直传,无需转换。
// 仅 TaskResumeParam(含 OffsetForRole 方法)/StoreResumeOffset(含 String 方法)保留为 struct,
// 及 StoreSpec(手写 io.ReadCloser)需手工 proto↔DTO 转换。

// protoToTaskResumeParam 续传参数 proto → DTO(TaskResumeParam 非别名:含 OffsetForRole 方法)
func protoToTaskResumeParam(pb *gen.TaskResumeParam) *dto.TaskResumeParam {
	if pb == nil {
		return nil
	}
	offsets := make([]*dto.StoreResumeOffset, 0, len(pb.StreamOffsets))
	for _, o := range pb.StreamOffsets {
		offsets = append(offsets, protoToStoreResumeOffset(o))
	}
	return &dto.TaskResumeParam{
		Task:          pb.Task,
		StreamOffsets: offsets,
	}
}

// protoToStoreResumeOffset 把续传偏移从 proto 转为 DTO(身份化:role+store_seq)
func protoToStoreResumeOffset(pb *gen.StoreResumeOffset) *dto.StoreResumeOffset {
	if pb == nil {
		return nil
	}
	return &dto.StoreResumeOffset{
		Role:     pb.Role,
		StoreSeq: pb.StoreSeq,
		Offset:   pb.Offset,
	}
}

func storeSpecsToProto(specs []*dto.StoreSpec) *gen.StoreSpecs {
	pb := &gen.StoreSpecs{}
	for _, sp := range specs {
		if sp == nil {
			continue
		}
		meta := &gen.StoreSpecMeta{
			Role:        sp.Role,
			Generation:  sp.Generation,
			Format:      sp.Format,
			Size:        sp.Size,
			SuggestName: sp.SuggestName,
			Description: sp.Description,
		}
		if sp.Continuable != nil {
			meta.Continuable = sp.Continuable
		}
		if sp.ResumeWriteOffset != nil {
			meta.ResumeWriteOffset = sp.ResumeWriteOffset
		}
		if sp.ExpectedSha256 != nil {
			meta.ExpectedSha256 = sp.ExpectedSha256
		}
		pb.Items = append(pb.Items, meta)
	}
	return pb
}
