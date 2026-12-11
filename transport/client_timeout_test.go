package transport

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/liveness"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// ========== 缩时注入 ==========
//
// shrinkTimeouts 把全部类别时限与日志冷却整体缩为 d 并注册恢复。注入入口即
// liveness 的包级时限变量（方案「方案设计」第一节，先例：plugin_server.go 的
// createDrainHeartbeatInterval）。注入值取 50ms 量级：足以区分「主程序挂死」与
// 「按类别时限返回」，且全套 36 个方法跑完约 2 秒。

func shrinkTimeouts(t *testing.T, d time.Duration) {
	t.Helper()
	vars := []*time.Duration{
		&liveness.QuickQueryTimeout,
		&liveness.PreresolutionTimeout,
		&liveness.BusinessWaitTimeout,
		&liveness.BestEffortTimeout,
		&liveness.LogReportTimeout,
		&liveness.LogCooldown,
	}
	saved := make([]time.Duration, len(vars))
	for i, v := range vars {
		saved[i] = *v
		*v = d
	}
	t.Cleanup(func() {
		for i, v := range vars {
			*v = saved[i]
		}
	})
}

// hangHost 起一个「主程序处理器全部挂死」的宿主面（HostService + LibraryQuery 的一元
// 调用在服务端拦截器里挂起，直到调用方放弃），客户端拨号挂上 liveness.HostDialOptions
//（与 plugin_server.go 激活处理器里 broker.DialWithOptions 的生产接线同构）。
// passThrough 内的方法放行到真实 HostDeps 处理器（建任务用例的慢而成功路径）。
// 返回的 logCalls 统计 Log 请求实际到达数（冷却用例据此断言「期内丢弃＝不再发请求」）。
func hangHost(t *testing.T, deps HostDeps, passThrough map[string]bool) (*PluginContextClient, *atomic.Int64) {
	t.Helper()
	logCalls := &atomic.Int64{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听环回端口失败: %v", err)
	}
	s := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if info.FullMethod == "/plugins.HostService/Log" {
			logCalls.Add(1)
		}
		if passThrough[info.FullMethod] {
			return handler(ctx, req)
		}
		// 主程序处理器挂死：永不回包，直到调用方放弃（上下文随调用方取消而结束，
		// 无残留 goroutine）
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	RegisterHostService(s, deps)
	go s.Serve(lis)
	conn, err := grpc.NewClient(lis.Addr().String(), append(
		liveness.HostDialOptions(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)...)
	if err != nil {
		s.Stop()
		t.Fatalf("连接测试 server 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		s.Stop()
	})
	return NewPluginContextClient(conn), logCalls
}

// TestPluginContextUnaryMethodsTimeoutWhenHostHangs 验收1（逐方法超时）：主程序处理器
// 全部阻塞，逐个调用插件上下文带时限的一问一答式方法——36 个（快速查询与配置 34
// = 设置读写 5 + 偏好 3 + 库查询 23 + 取插件根目录 1 + 推消息与退订 2；前置决议 1 =
// 代理解析；日志上报 1 = Log），各自在类别时限（缩时注入 50ms）内返回超时错误。
// GetPluginRoot 与 Log 的错误按既有契约被吞掉（空串/静默丢弃），以耗时断言时限生效。
func TestPluginContextUnaryMethodsTimeoutWhenHostHangs(t *testing.T) {
	shrinkTimeouts(t, 50*time.Millisecond)
	// LibraryQueryProvider 仅为让 LibraryQuery 服务注册到位——方法全部被拦截器
	// 挂死，provider 不会被调到（嵌入 nil 接口占位安全）
	ctx, _ := hangHost(t, HostDeps{LibraryQueryProvider: &queryProviderStub{}}, nil)

	cases := []struct {
		name    string
		call    func() error
		swallow bool // 错误被既有契约吞掉的方法（GetPluginRoot/Log），以耗时断言
	}{
		// ===== 快速查询与配置：设置读写 5 =====
		{"GetValue", func() error { _, err := ctx.GetValue("k"); return err }, false},
		{"SetValue", func() error { return ctx.SetValue("k", "v") }, false},
		{"SetValueEncrypted", func() error { return ctx.SetValueEncrypted("k", "v") }, false},
		{"DeleteValue", func() error { return ctx.DeleteValue("k") }, false},
		{"GetAllValues", func() error { _, err := ctx.GetAllValues(); return err }, false},
		// ===== 快速查询与配置：偏好读写 3 =====
		{"GetPreference", func() error { _, _, err := ctx.GetPreference("k"); return err }, false},
		{"SetPreference", func() error { return ctx.SetPreference("k", &dto.PreferenceValue{}) }, false},
		{"ListMyPreferences", func() error { _, err := ctx.ListMyPreferences(); return err }, false},
		// ===== 快速查询与配置：取插件根目录 1（错误吞掉，返回空串）=====
		{"GetPluginRoot", func() error { ctx.GetPluginRoot(false); return nil }, true},
		// ===== 快速查询与配置：推消息与退订 2 =====
		{"PublishToFrontend", func() error { return ctx.PublishToFrontend("topic", []byte("d")) }, false},
		{"UnsubscribeFrontend", func() error { return ctx.UnsubscribeFrontend("topic") }, false},
		// ===== 快速查询与配置：库查询 23 =====
		{"GetWorkById", func() error { _, err := ctx.GetWorkById(1); return err }, false},
		{"GetWorkBySiteKey", func() error { _, err := ctx.GetWorkBySiteKey("site", "w"); return err }, false},
		{"QueryWorks", func() error { _, err := ctx.QueryWorks(&dto.QueryWorksRequest{}); return err }, false},
		{"ListResourcesByWorkId", func() error { _, err := ctx.ListResourcesByWorkId(1); return err }, false},
		{"GetLocalAuthorById", func() error { _, err := ctx.GetLocalAuthorById(1); return err }, false},
		{"QueryLocalAuthors", func() error { _, err := ctx.QueryLocalAuthors(&dto.QueryLocalAuthorsRequest{}); return err }, false},
		{"GetSiteAuthorBySiteKey", func() error { _, err := ctx.GetSiteAuthorBySiteKey("site", "a"); return err }, false},
		{"QuerySiteAuthors", func() error { _, err := ctx.QuerySiteAuthors(&dto.QuerySiteAuthorsRequest{}); return err }, false},
		{"ListAuthorsByWorkId", func() error { _, err := ctx.ListAuthorsByWorkId(1); return err }, false},
		{"GetLocalTagById", func() error { _, err := ctx.GetLocalTagById(1); return err }, false},
		{"QueryLocalTags", func() error { _, err := ctx.QueryLocalTags(&dto.QueryLocalTagsRequest{}); return err }, false},
		{"GetSiteTagBySiteKey", func() error { _, err := ctx.GetSiteTagBySiteKey("site", "t"); return err }, false},
		{"QuerySiteTags", func() error { _, err := ctx.QuerySiteTags(&dto.QuerySiteTagsRequest{}); return err }, false},
		{"ListTagsByWorkId", func() error { _, err := ctx.ListTagsByWorkId(1); return err }, false},
		{"GetWorkSetById", func() error { _, err := ctx.GetWorkSetById(1); return err }, false},
		{"GetWorkSetBySiteKey", func() error { _, err := ctx.GetWorkSetBySiteKey("site", "s"); return err }, false},
		{"ListWorkSetsByWorkId", func() error { _, err := ctx.ListWorkSetsByWorkId(1); return err }, false},
		{"ListParentWorkSets", func() error { _, err := ctx.ListParentWorkSets(1); return err }, false},
		{"ListChildWorkSets", func() error { _, err := ctx.ListChildWorkSets(1); return err }, false},
		{"QueryLocalWorkSets", func() error { _, err := ctx.QueryLocalWorkSets(&dto.QueryLocalWorkSetsRequest{}); return err }, false},
		{"ListSites", func() error { _, err := ctx.ListSites(); return err }, false},
		{"ListResourceTypes", func() error { _, err := ctx.ListResourceTypes(); return err }, false},
		{"GetWorkDir", func() error { _, err := ctx.GetWorkDir(); return err }, false},
		// ===== 前置决议：代理解析 1 =====
		{"ResolveProxy", func() error { _, _, err := ctx.ResolveProxy("", "https://example.com/a"); return err }, false},
		// ===== 日志上报 1（错误静默丢弃，冷却用例另验）=====
		{"Log", func() error { ctx.Infof("主程序挂死时的一条日志"); return nil }, true},
	}
	if len(cases) != 36 {
		t.Fatalf("表驱动用例数 = %d, 期望 36（快速查询 34 + 代理解析 1 + 日志 1）", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			err := tc.call()
			elapsed := time.Since(start)
			if elapsed >= time.Second {
				t.Fatalf("耗时 %v：应按类别时限（缩时 50ms）返回，不应等满生产时限", elapsed)
			}
			if elapsed < 30*time.Millisecond {
				t.Fatalf("耗时 %v：未等满缩时时限，疑似未套上时限（提前失败？）", elapsed)
			}
			if !tc.swallow && status.Code(err) != codes.DeadlineExceeded {
				t.Fatalf("错误码 = %v, 期望 codes.DeadlineExceeded (err=%v)", status.Code(err), err)
			}
		})
	}
}

// slowTaskProvider 建任务慢速桩：成功返回前睡满 delay；若错误地被套了时限，
// ctx.Done 先到，返回取消错误暴露违约
type slowTaskProvider struct {
	delay time.Duration
}

func (p slowTaskProvider) CreateTask(ctx context.Context, url string) (*dto.CreateTaskResult, error) {
	select {
	case <-time.After(p.delay):
		return &dto.CreateTaskResult{Succeed: true, AddedQuantity: 2, Msg: "ok"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestCreateTaskHasNoDeadline 验收12（建任务不设时限）：全部类别时限缩为 50ms，
// 主程序端睡 250ms（超过任何一类时限），建任务调用仍然成功——决策2：该调用同步
// 覆盖本地导入工作台的整条任务创建流（实测 310 秒到 38 分钟），判活由主程序侧
// 任务创建流的空闲窗承担，插件侧不设固定时限。
func TestCreateTaskHasNoDeadline(t *testing.T) {
	shrinkTimeouts(t, 50*time.Millisecond)
	const hostDelay = 250 * time.Millisecond
	ctx, _ := hangHost(t,
		HostDeps{TaskCreateProvider: slowTaskProvider{delay: hostDelay}},
		map[string]bool{"/plugins.HostService/CreateTask": true},
	)
	start := time.Now()
	res, err := ctx.CreateTask("https://example.com/work")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("建任务应成功（表里写不设）: %v", err)
	}
	if !res.Succeed || res.AddedQuantity != 2 {
		t.Fatalf("建任务结果不符: %+v", res)
	}
	if elapsed < hostDelay-50*time.Millisecond {
		t.Fatalf("建任务应等主程序端完成(%v), 实耗时 %v——疑似被提前打断", hostDelay, elapsed)
	}
	if elapsed >= time.Second {
		t.Fatalf("建任务实耗时 %v：不应撞上任何类别时限", elapsed)
	}
}

// TestLoggerCooldownWhenHostHangs 验收11（日志冷却）：主程序不可达（处理器挂死）时
// 第一条日志在 1 秒内返回（缩时时限 50ms，错误按契约静默丢弃）；冷却期（缩时
// 600ms）内的后续日志立即返回并丢弃——不再发请求，服务端收到的 Log 请求数不增；
// 冷却期满后下一次调用恢复正常发送。
func TestLoggerCooldownWhenHostHangs(t *testing.T) {
	origLog, origCooldown := liveness.LogReportTimeout, liveness.LogCooldown
	liveness.LogReportTimeout, liveness.LogCooldown = 50*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() { liveness.LogReportTimeout, liveness.LogCooldown = origLog, origCooldown })
	ctx, logCalls := hangHost(t, HostDeps{}, nil)

	// 第一条：等满缩时时限后返回（1 秒内），恰发 1 次请求
	start := time.Now()
	ctx.Infof("主程序挂死时的第一条日志")
	first := time.Since(start)
	if first >= time.Second {
		t.Fatalf("第一条日志应在 1 秒内返回, 实耗时 %v", first)
	}
	if first < 30*time.Millisecond {
		t.Fatalf("第一条日志应等满时限(50ms)再失败, 实耗时 %v", first)
	}
	if got := logCalls.Load(); got != 1 {
		t.Fatalf("第一条日志应恰发 1 次请求, 实得 %d", got)
	}

	// 冷却期内：后续日志立即返回并丢弃（不再发请求）
	for i := range 3 {
		start = time.Now()
		ctx.Infof("冷却期内的日志 %d", i)
		if d := time.Since(start); d >= 100*time.Millisecond {
			t.Fatalf("冷却期内日志 %d 应立即返回, 实耗时 %v", i, d)
		}
	}
	if got := logCalls.Load(); got != 1 {
		t.Fatalf("冷却期内日志应被丢弃（服务端 Log 请求数不增）, 实得 %d", got)
	}

	// 冷却期满：下一次调用恢复正常发送（服务端收到第 2 次请求，再等满时限）
	time.Sleep(700 * time.Millisecond)
	start = time.Now()
	ctx.Infof("冷却期满后的恢复日志")
	recovered := time.Since(start)
	if got := logCalls.Load(); got != 2 {
		t.Fatalf("冷却期满后应恢复发送（第 2 次请求）, 实得 %d", got)
	}
	if recovered < 30*time.Millisecond {
		t.Fatalf("恢复日志应重新等满时限, 实耗时 %v", recovered)
	}
}
