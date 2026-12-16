package liveness

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc"
)

// 本文件是「插件 RPC 超时」的集中定义点（《插件RPC超时与取消贯通方案》「方案设计」
// 第一节）：主程序与插件两个方向的每个调用按「它在等什么」归入一个类别，时限只在
// 此处定义。全部时长经包级变量持有，测试可整体缩短缩时注入（先例：
// transport/plugin_server.go 的 createDrainHeartbeatInterval）；生产取值为方案决策1
//（2026-12-11 用户拍板，与提案一致）。

var (
	// QuickQueryTimeout 类别一（快速查询与配置）：一问一答，主程序侧只做本地计算或
	// 一次读写。10 秒必须高于主程序数据库 5 秒忙等待上限（主仓 backend/database/
	// db.go:30）——否则主程序还在等数据库时插件先超时，拿到的原因失真（决策1 的
	// 核心理由；被否项「快速查询 5 秒」正是与数据库忙等待撞线）。回退成本：本行。
	QuickQueryTimeout = 10 * time.Second
	// PreresolutionTimeout 类别二（前置决议）：每个出网请求前的同步步骤（代理解析），
	// 失败即降级。原客户端自写 1 秒，数值不变。
	PreresolutionTimeout = time.Second
	// BusinessWaitTimeout 类别三（有业务等待）：对方要做一段实际工作——初始化、
	// 访问站点、保存作品信息。原 UnaryRPCTimeout（keepalive.go，30 秒）并入本类并
	// 改名，数值不变；激活取 30 秒是不给初始化慢的插件设门槛（决策1）。主程序侧
	// 代理与关停、设置变更通知的常量收拢（阶段3）引用本类与第四类。
	BusinessWaitTimeout = 30 * time.Second
	// BestEffortTimeout 类别四（尽力而为）：超时不算失败，放弃即可——关停与设置
	// 变更通知（原各自常量即 5 秒，数值不变）。
	BestEffortTimeout = 5 * time.Second
	// LogReportTimeout 类别六（日志上报）：每条日志一次调用，遍布全部业务路径，
	// 主程序无响应时不能拖住插件（决策6：超时即丢，不写错误输出——发布版没有
	// 控制台，写错误输出同样无处可去）。
	LogReportTimeout = time.Second
	// LogCooldown 日志失败后的冷却期（自决4）：期内日志调用不再发请求、直接丢弃，
	// 冷却期满后下一次调用恢复正常发送。没有冷却的话，主程序卡死时插件每条日志
	// 都要等满时限，循环里打日志的插件会被拖到每秒一条；代价是冷却期内主程序
	// 恢复了的日志也丢。
	LogCooldown = 5 * time.Second
)

// CallCategory 调用类别：按「调用在等什么」归类的封闭词汇，是两张归类表的值。
// 时限只经类别在本文件集中定义；不设总时限的类别（流式与建任务）Timeout() 为 0
// ——流式链路按 ReaderIdleTimeout（keepalive.go）判两块间隔、HeartbeatInterval 保活，
// 不由本表管。
type CallCategory int

const (
	// CategoryQuickQuery 一、快速查询与配置（QuickQueryTimeout）：插件到主程序 34 个
	//（设置读写 5、偏好 3、库查询 23、取插件根目录 1、推消息与退订 2）
	CategoryQuickQuery CallCategory = iota + 1
	// CategoryPreresolution 二、前置决议（PreresolutionTimeout）：代理解析
	CategoryPreresolution
	// CategoryBusinessWait 三、有业务等待（BusinessWaitTimeout）：主程序到插件 9 个
	//（激活、生成作品信息、重试、暂停、停止、查原站顺序、查父集关系、站点浏览器打开与关闭）
	CategoryBusinessWait
	// CategoryBestEffort 四、尽力而为（BestEffortTimeout）：主程序到插件 2 个（关停、设置变更通知）
	CategoryBestEffort
	// CategoryLongStream 五、长数据流（不设总时限，空闲窗 60 秒、心跳间隔 20 秒）：
	// 任务创建流、开始、续传、作者拉取流
	CategoryLongStream
	// CategoryLogReport 六、日志上报（LogReportTimeout，失败后 LogCooldown 冷却）：日志上报
	CategoryLogReport
	// CategoryLongSubscription 七、长连接订阅（不设）：订阅前端事件，由退订或取消结束
	CategoryLongSubscription
	// CategoryCreateTask 建任务（不设，决策2）：插件建任务同步覆盖本地导入工作台的
	// 整条创建流，记载实测 310 秒到 38 分钟，任何固定时限都会误杀；判活由主程序侧
	// 任务创建流的 60 秒空闲窗承担
	CategoryCreateTask
)

// Timeout 本类别一元调用的默认时限；0 表示不设总时限（流式判活/订阅/建任务）。
// 逐类别动态读包级变量，缩时注入即时生效。
func (c CallCategory) Timeout() time.Duration {
	switch c {
	case CategoryQuickQuery:
		return QuickQueryTimeout
	case CategoryPreresolution:
		return PreresolutionTimeout
	case CategoryBusinessWait:
		return BusinessWaitTimeout
	case CategoryBestEffort:
		return BestEffortTimeout
	case CategoryLogReport:
		return LogReportTimeout
	default:
		return 0
	}
}

// methodClass 归类表的表项。exempt 在「不设总时限」的方法上必须写明理由（流式与
// 建任务）——时限从哪来看不出来，靠表内说明与守卫用例补（自决1 的代价补偿）；
// 设时限的方法留空（守卫用例强制）。
type methodClass struct {
	category CallCategory
	exempt   string
}

// pluginToHostMethodClasses 插件到主程序的 38 个调用（HostService 15 + LibraryQuery
// 23）按 gRPC 方法全名归类。HostDialOptions 的一元拦截器按本表套默认时限；新增
// 调用不归类则守卫用例（timeout_policy_test.go）失败，运行期表外方法不设时限。
var pluginToHostMethodClasses = map[string]methodClass{
	// ===== 类别一：快速查询与配置（34 个）=====
	// 设置读写 5
	"/plugins.HostService/GetValue":          {category: CategoryQuickQuery},
	"/plugins.HostService/SetValue":          {category: CategoryQuickQuery},
	"/plugins.HostService/SetValueEncrypted": {category: CategoryQuickQuery},
	"/plugins.HostService/DeleteValue":       {category: CategoryQuickQuery},
	"/plugins.HostService/GetAllValues":      {category: CategoryQuickQuery},
	// 偏好读写 3
	"/plugins.HostService/GetPreference":     {category: CategoryQuickQuery},
	"/plugins.HostService/SetPreference":     {category: CategoryQuickQuery},
	"/plugins.HostService/ListMyPreferences": {category: CategoryQuickQuery},
	// 取插件根目录 1、推消息与退订 2
	"/plugins.HostService/GetPluginRoot":       {category: CategoryQuickQuery},
	"/plugins.HostService/PublishToFrontend":   {category: CategoryQuickQuery},
	"/plugins.HostService/UnsubscribeFrontend": {category: CategoryQuickQuery},
	// 库查询 23（Tier 1 只读面，LibraryQuery 全部方法）
	"/plugins.LibraryQuery/GetWorkById":            {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetWorkBySiteKey":       {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/QueryWorks":             {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListResourcesByWorkId":  {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetLocalAuthorById":     {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/QueryLocalAuthors":      {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetSiteAuthorBySiteKey": {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/QuerySiteAuthors":       {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListAuthorsByWorkId":    {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetLocalTagById":        {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/QueryLocalTags":         {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetSiteTagBySiteKey":    {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/QuerySiteTags":          {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListTagsByWorkId":       {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetWorkSetById":         {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetWorkSetBySiteKey":    {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListWorkSetsByWorkId":   {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListParentWorkSets":     {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListChildWorkSets":      {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/QueryLocalWorkSets":     {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListSites":              {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/ListResourceTypes":      {category: CategoryQuickQuery},
	"/plugins.LibraryQuery/GetWorkDir":             {category: CategoryQuickQuery},
	// ===== 类别二：前置决议（1 个）=====
	"/plugins.HostService/ResolveProxy": {category: CategoryPreresolution},
	// ===== 类别六：日志上报（1 个）=====
	"/plugins.HostService/Log": {category: CategoryLogReport},
	// ===== 不设总时限（2 个）=====
	"/plugins.HostService/SubmitTasks":       {category: CategoryLongStream, exempt: "插件发送心跳，宿主按 ReaderIdleTimeout 检测空闲"},
	"/plugins.HostService/CreateTask":        {category: CategoryCreateTask, exempt: "决策2：同步覆盖本地导入工作台的整条任务创建流（实测 310 秒到 38 分钟），任何固定时限都会误杀；判活由主程序侧任务创建流的空闲窗承担"},
	"/plugins.HostService/SubscribeFrontend": {category: CategoryLongSubscription, exempt: "长连接订阅：建立后一直保持，由退订或取消结束；流不经一元拦截器"},
}

// hostToPluginMethodClasses 主程序到插件的 15 个调用（PluginLifecycle 3 +
// WorkFetchService 9 + SiteBrowserService 2 + SiteAuthorFetchService 1）按 gRPC 方法
// 全名归类。主程序这一侧不挂拦截器、沿用逐调用点写时限（自决2），本表是这一方向
// 类别与时限的唯一登记处：主仓代理与关停、设置变更通知的常量收拢（阶段3）引用
// BusinessWaitTimeout / BestEffortTimeout，主程序侧守卫用例对照本表断言。
var hostToPluginMethodClasses = map[string]methodClass{
	// ===== 类别三：有业务等待（9 个）=====
	"/plugins.PluginLifecycle/Activate":               {category: CategoryBusinessWait},
	"/plugins.WorkFetchService/CreateWorkInfo":        {category: CategoryBusinessWait},
	"/plugins.WorkFetchService/Retry":                 {category: CategoryBusinessWait},
	"/plugins.WorkFetchService/Pause":                 {category: CategoryBusinessWait},
	"/plugins.WorkFetchService/Stop":                  {category: CategoryBusinessWait},
	"/plugins.WorkFetchService/QueryWorkSetOrder":     {category: CategoryBusinessWait},
	"/plugins.WorkFetchService/QueryWorkSetRelations": {category: CategoryBusinessWait},
	"/plugins.SiteBrowserService/Open":                {category: CategoryBusinessWait},
	"/plugins.SiteBrowserService/Close":               {category: CategoryBusinessWait},
	// ===== 类别四：尽力而为（2 个）=====
	"/plugins.PluginLifecycle/Shutdown":       {category: CategoryBestEffort},
	"/plugins.PluginLifecycle/SettingChanged": {category: CategoryBestEffort},
	// ===== 类别五：长数据流（4 个，不设总时限）=====
	"/plugins.WorkFetchService/Create":                    {category: CategoryLongStream, exempt: "长数据流：宿主侧空闲窗判活（ReaderIdleTimeout），插件侧等待期心跳保活（HeartbeatInterval）；首个实质块之前放宽到 5 倍由主仓 work_fetch_proxy.go 承担（SDK 侧不动）"},
	"/plugins.WorkFetchService/Start":                     {category: CategoryLongStream, exempt: "长数据流：空闲窗判活（ReaderIdleTimeout），等待期心跳保活（HeartbeatInterval）"},
	"/plugins.WorkFetchService/Resume":                    {category: CategoryLongStream, exempt: "长数据流：空闲窗判活（ReaderIdleTimeout），等待期心跳保活（HeartbeatInterval）"},
	"/plugins.SiteAuthorFetchService/FetchSiteAuthorInfo": {category: CategoryLongStream, exempt: "长数据流：主程序侧三个调用点各套 60 秒总时限（方案第三节），流自身按空闲窗判活"},
}

// HostDialOptions 返回插件回拨主程序（go-plugin GRPCBroker 的 DialWithOptions）时
// 注入的 gRPC dial options：内含一问一答式调用的默认时限拦截器，插件作者无感知
// （PluginContext 方法签名不变）。生产接线点：transport/plugin_server.go 激活处理器
// 里对宿主服务的拨号。
func HostDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithUnaryInterceptor(hostUnaryDeadline),
	}
}

// hostUnaryDeadline 插件→主程序一元调用的默认时限拦截器，规则三条：
//  1. 只管 SDK 自己定义的服务：方法全名以 "/plugins." 开头（proto/plugin.proto 的
//     package plugins；go-plugin 自身内部服务在另一个包下，源码位于
//     go-plugin@v1.8.0/internal/plugin/，不受影响）；
//  2. 到 pluginToHostMethodClasses 查时限，表里写「不设」的不动（建任务）——
//     表外方法同样不动，未归类的新调用由守卫用例在测试期拦住；
//  3. 调用方上下文已带更早的截止时间则尊重调用方（不放宽、只收紧）。
func hostUnaryDeadline(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if !strings.HasPrefix(method, "/plugins.") {
		return invoker(ctx, method, req, reply, conn, opts...)
	}
	mc, ok := pluginToHostMethodClasses[method]
	if !ok {
		return invoker(ctx, method, req, reply, conn, opts...)
	}
	timeout := mc.category.Timeout()
	if timeout <= 0 {
		return invoker(ctx, method, req, reply, conn, opts...)
	}
	if deadline, ok := ctx.Deadline(); ok && !deadline.After(time.Now().Add(timeout)) {
		// 调用方截止不晚于表时限：尊重调用方（子上下文取 min，本拦截器不放宽）
		return invoker(ctx, method, req, reply, conn, opts...)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return invoker(callCtx, method, req, reply, conn, opts...)
}
