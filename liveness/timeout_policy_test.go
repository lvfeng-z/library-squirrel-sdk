package liveness

import (
	"context"
	"testing"
	"time"

	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"google.golang.org/grpc"
)

// 两方向的六个服务（proto/plugin.proto 的全部 service）。新增 service 时在此登记，
// 方法守卫才能覆盖它的全部方法。
var (
	pluginToHostServiceDescs = []grpc.ServiceDesc{
		gen.HostService_ServiceDesc,
		gen.LibraryQuery_ServiceDesc,
	}
	hostToPluginServiceDescs = []grpc.ServiceDesc{
		gen.PluginLifecycle_ServiceDesc,
		gen.WorkFetchService_ServiceDesc,
		gen.SiteBrowserService_ServiceDesc,
		gen.SiteAuthorFetchService_ServiceDesc,
	}
)

// TestAllMethodsClassified 守卫（验收2）：六个服务两方向共 53 个方法全部在归类表里
// 有一行——新增调用不归类、或删了 RPC 后表里留陈旧行，本用例失败。流式与「不设」
// 的方法必须写明豁免理由；设时限的方法不得携带豁免说明（豁免说明只属于不设的方法）。
func TestAllMethodsClassified(t *testing.T) {
	for _, table := range []struct {
		direction string
		descs     []grpc.ServiceDesc
		classes   map[string]methodClass
	}{
		{"插件到主程序", pluginToHostServiceDescs, pluginToHostMethodClasses},
		{"主程序到插件", hostToPluginServiceDescs, hostToPluginMethodClasses},
	} {
		rows := 0
		for _, desc := range table.descs {
			for _, m := range desc.Methods {
				name := "/" + desc.ServiceName + "/" + m.MethodName
				mc, ok := table.classes[name]
				if !ok {
					t.Errorf("[%s] %s 未归类：新增调用必须在归类表里有一行", table.direction, name)
					continue
				}
				rows++
				if mc.category.Timeout() > 0 {
					if mc.exempt != "" {
						t.Errorf("%s 设时限(%v)的方法不应带豁免说明: %q", name, mc.category.Timeout(), mc.exempt)
					}
				} else if mc.exempt == "" {
					t.Errorf("%s 不设时限，必须写明豁免理由（流式/建任务）", name)
				}
			}
			for _, s := range desc.Streams {
				name := "/" + desc.ServiceName + "/" + s.StreamName
				mc, ok := table.classes[name]
				if !ok {
					t.Errorf("[%s] %s 未归类：流式方法也要在表里有一行", table.direction, name)
					continue
				}
				rows++
				if mc.category.Timeout() != 0 {
					t.Errorf("%s 是流，不应设总时限（流式按空闲窗判活，不经一元拦截器）", name)
				}
				if mc.exempt == "" {
					t.Errorf("%s 是流，必须写明不设时限的豁免理由", name)
				}
			}
		}
		if rows != len(table.classes) {
			t.Errorf("[%s] 归类表含陈旧行: 表内 %d 行, 六个服务的实际方法共 %d 个", table.direction, len(table.classes), rows)
		}
	}
}

// TestMethodCategoryCensus 归类普查：各类方法个数与方案「方案设计」第一节的类别表
// 一致（快速查询 34、前置决议 1、有业务等待 9、尽力而为 2、长数据流 4、日志 1、
// 长连接订阅 1、建任务 1，合计 53）。把某方法挪类别会改动普查数，须连方案一起改。
func TestMethodCategoryCensus(t *testing.T) {
	census := make(map[CallCategory]int)
	for _, mc := range pluginToHostMethodClasses {
		census[mc.category]++
	}
	for _, mc := range hostToPluginMethodClasses {
		census[mc.category]++
	}
	want := map[CallCategory]int{
		CategoryQuickQuery:       34,
		CategoryPreresolution:    1,
		CategoryBusinessWait:     9,
		CategoryBestEffort:       2,
		CategoryLongStream:       4,
		CategoryLogReport:        1,
		CategoryLongSubscription: 1,
		CategoryCreateTask:       1,
	}
	if len(census) != len(want) {
		t.Fatalf("归类普查出现表外类别: 共 %d 类, 期望 %d 类", len(census), len(want))
	}
	for c, n := range want {
		if census[c] != n {
			t.Errorf("类别 %v 方法数 = %d, 期望 %d", c, census[c], n)
		}
	}
}

// TestCategoryTimeoutProductionValues 生产取值锚定（决策1 表，2026-12-11 拍板）：
// 改取值须连方案一起改。快速查询 10 秒须高于主程序数据库 5 秒忙等待上限，理由
// 见 QuickQueryTimeout 注释。
func TestCategoryTimeoutProductionValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  time.Duration
		want time.Duration
	}{
		{"快速查询与配置", QuickQueryTimeout, 10 * time.Second},
		{"前置决议", PreresolutionTimeout, time.Second},
		{"有业务等待", BusinessWaitTimeout, 30 * time.Second},
		{"尽力而为", BestEffortTimeout, 5 * time.Second},
		{"日志上报", LogReportTimeout, time.Second},
		{"日志冷却", LogCooldown, 5 * time.Second},
	} {
		if tc.got != tc.want {
			t.Errorf("%s时限 = %v, 期望 %v（决策1）", tc.name, tc.got, tc.want)
		}
	}
}

// TestHostUnaryDeadlineRules 拦截器三条规则的单元用例（端到端覆盖见
// transport/client_timeout_test.go 的逐方法超时用例）：
//  1. 只管方法全名以 /plugins. 开头的 SDK 服务——go-plugin 内部服务不动；
//  2. 表里「不设」（建任务）不动，表外方法同样不动；
//  3. 调用方已带不晚于表时限的截止时间则尊重调用方，晚于表时限则套表时限。
func TestHostUnaryDeadlineRules(t *testing.T) {
	// 录制 invoker 收到的上下文（顺序调用，无并发）
	var gotDeadline time.Time
	var gotHasDeadline bool
	invoker := func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, opts ...grpc.CallOption) error {
		gotDeadline, gotHasDeadline = ctx.Deadline()
		return nil
	}
	assertNoDeadline := func(label string) {
		t.Helper()
		if gotHasDeadline {
			t.Errorf("%s: 不应被套上截止时间, 实得 %v", label, time.Until(gotDeadline))
		}
	}
	assertDeadlineAbout := func(label string, want time.Duration) {
		t.Helper()
		if !gotHasDeadline {
			t.Errorf("%s: 应被套上截止时间(约 %v)", label, want)
			return
		}
		if d := time.Until(gotDeadline); d > want || d < want-2*time.Second {
			t.Errorf("%s: 截止时间约 %v, 期望约 %v", label, d, want)
		}
	}
	invoke := func(ctx context.Context, method string) {
		t.Helper()
		if err := hostUnaryDeadline(ctx, method, nil, nil, nil, invoker); err != nil {
			t.Fatalf("拦截器返回错误: %v", err)
		}
	}

	// 规则 2 正例：表内设时限的方法套表时限
	invoke(context.Background(), "/plugins.HostService/GetValue")
	assertDeadlineAbout("GetValue 应套快速查询时限", QuickQueryTimeout)
	invoke(context.Background(), "/plugins.HostService/ResolveProxy")
	assertDeadlineAbout("ResolveProxy 应套前置决议时限", PreresolutionTimeout)

	// 规则 2 反例：表里写「不设」的不动（建任务）
	invoke(context.Background(), "/plugins.HostService/CreateTask")
	assertNoDeadline("CreateTask 表里写不设")

	// 规则 2 反例：表外方法不动（未归类的新调用由守卫用例拦，运行期不设）
	invoke(context.Background(), "/plugins.HostService/NotYetClassified")
	assertNoDeadline("表外方法不设")

	// 规则 1：非 /plugins. 前缀（go-plugin 自身内部服务）不动
	invoke(context.Background(), "/plugin.GRPCController/Shutdown")
	assertNoDeadline("go-plugin 内部服务不动")

	// 规则 3：调用方截止早于表时限——尊重调用方（不放宽）
	early, cancelEarly := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelEarly()
	invoke(early, "/plugins.HostService/GetValue")
	if !gotHasDeadline || time.Until(gotDeadline) > 90*time.Millisecond {
		t.Errorf("调用方更早的截止时间被改动: got=%v has=%t", gotDeadline, gotHasDeadline)
	}

	// 规则 3：调用方截止晚于表时限——套表时限（收紧到 10 秒而非放任 10 分钟）
	late, cancelLate := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelLate()
	invoke(late, "/plugins.HostService/GetValue")
	assertDeadlineAbout("调用方更晚的截止应被收紧到表时限", QuickQueryTimeout)
}
