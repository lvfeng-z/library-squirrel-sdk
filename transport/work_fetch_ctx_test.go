package transport

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"google.golang.org/grpc"
)

// ========== 取消信号送进插件处理器（契约 24） ==========

// ctxProbeHandler 取消探针替身：五个处理方法（Create/CreateWorkInfo/Retry/
// Pause/Stop）各自记录收到的上下文并阻塞至该上下文 Done，随后报告方法名并
// 返回取消原因——供断言「调用方取消后，五个处理器收到的上下文随之取消」。
// Start/Resume 本就把 stream ctx 交给处理器，不在本用例范围，嵌入 nil
// dto.WorkFetcher 占位其余方法。
type ctxProbeHandler struct {
	dto.WorkFetcher
	mu        sync.Mutex
	received  map[string]context.Context
	seen      chan string
	unblocked chan string
}

func newCtxProbeHandler() *ctxProbeHandler {
	return &ctxProbeHandler{
		received:  make(map[string]context.Context),
		seen:      make(chan string, 5),
		unblocked: make(chan string, 5),
	}
}

// probe 记录方法收到的上下文，阻塞至其取消，随后报告方法名
func (h *ctxProbeHandler) probe(method string, ctx context.Context) error {
	h.mu.Lock()
	h.received[method] = ctx
	h.mu.Unlock()
	h.seen <- method
	<-ctx.Done()
	h.unblocked <- method
	return ctx.Err()
}

func (h *ctxProbeHandler) Create(ctx context.Context, url string) (*dto.TaskCreateResult, error) {
	return nil, h.probe("Create", ctx)
}

func (h *ctxProbeHandler) CreateWorkInfo(ctx context.Context, task *dto.TaskDTO) (*dto.WorkResponse, error) {
	return nil, h.probe("CreateWorkInfo", ctx)
}

func (h *ctxProbeHandler) Retry(ctx context.Context, task *dto.TaskDTO) (*dto.WorkResponse, error) {
	return nil, h.probe("Retry", ctx)
}

func (h *ctxProbeHandler) Pause(ctx context.Context, param *dto.TaskResParam) error {
	return h.probe("Pause", ctx)
}

func (h *ctxProbeHandler) Stop(ctx context.Context, param *dto.TaskResParam) error {
	return h.probe("Stop", ctx)
}

// pending 报告尚未出现的方法名（失败信息用）
func pending(hit map[string]bool) []string {
	var miss []string
	for m, ok := range hit {
		if !ok {
			miss = append(miss, m)
		}
	}
	return miss
}

// TestWorkFetchHandlersContextCancelledByCaller 调用方取消后，五个处理器
//（Create/CreateWorkInfo/Retry/Pause/Stop）收到的上下文随之取消：
// 真实 gRPC 链路上客户端以可取消上下文并发发起五路调用，五个处理器全部收到
// 上下文后调用方 cancel——断言每个处理器都阻塞至其收到的上下文 Done 才退出
//（若服务端不透传调用上下文，处理器收到的上下文永不取消，用例超时失败），
// 且收到的上下文错误恰为 context.Canceled
func TestWorkFetchHandlersContextCancelledByCaller(t *testing.T) {
	h := newCtxProbeHandler()
	conn := serveGRPC(t, func(s *grpc.Server) {
		if err := (&LSPlugin{Handler: h}).GRPCServer(nil, s); err != nil {
			t.Fatalf("GRPCServer 注册失败: %v", err)
		}
	})
	client := gen.NewWorkFetchServiceClient(conn)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 五路并发发起；取消后各路以错误收尾属预期，调用结果不参与断言
	go func() { _, _ = client.Create(ctx, &gen.CreateRequest{Url: "https://example.com/work"}) }()
	go func() { _, _ = client.CreateWorkInfo(ctx, &gen.CreateWorkInfoRequest{}) }()
	go func() { _, _ = client.Retry(ctx, &gen.RetryRequest{}) }()
	go func() { _, _ = client.Pause(ctx, &gen.TaskResParamMessage{}) }()
	go func() { _, _ = client.Stop(ctx, &gen.TaskResParamMessage{}) }()

	// 等五个处理器全部收到上下文（服务端把调用上下文交给处理器）
	const methods = 5
	arrived := make(map[string]bool)
	for range methods {
		select {
		case m := <-h.seen:
			arrived[m] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("5 秒内五个处理器未全部收到上下文, 缺: %v", pending(arrived))
		}
	}

	// 调用方取消，等五个处理器各自随其收到的上下文取消而退出
	cancel()
	exited := make(map[string]bool)
	for range methods {
		select {
		case m := <-h.unblocked:
			exited[m] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("取消后 5 秒内处理器未随上下文取消退出, 未退出: %v", pending(exited))
		}
	}

	// 收到的上下文错误恰为 Canceled（而非 DeadlineExceeded 等其他取消原因）
	h.mu.Lock()
	defer h.mu.Unlock()
	for m, c := range h.received {
		if c.Err() != context.Canceled {
			t.Errorf("%s 收到的上下文错误 = %v, 期望 context.Canceled", m, c.Err())
		}
	}
}
