package transport

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"github.com/lvfeng-z/library-squirrel-sdk/liveness"
)

// grpcLogger 通过 HostService gRPC 发送日志。时限由插件→主程序拨号的一元拦截器
// 套上（liveness.LogReportTimeout，见 liveness/timeout_policy.go）；本类型只负责
// 失败后的冷却。日志失败即丢（决策6）：不落盘、不写错误输出——发布版没有控制台，
// 崩溃前遗言的缓冲与落盘归任务树 C 节点。
type grpcLogger struct {
	client gen.HostServiceClient
	name   string
	// cooldown 失败冷却状态；Named 派生实例共享（冷却表示「宿主日志入口最近一次
	// 失败」，同一宿主连接的日志入口是同一个）
	cooldown *logCooldown
}

// NewGRPCLogger 创建基于 gRPC 的 Logger
func NewGRPCLogger(client gen.HostServiceClient) *grpcLogger {
	return &grpcLogger{client: client, cooldown: &logCooldown{}}
}

func (l *grpcLogger) Debugf(template string, args ...any) { l.log(0, template, args) }
func (l *grpcLogger) Infof(template string, args ...any)  { l.log(1, template, args) }
func (l *grpcLogger) Warnf(template string, args ...any)  { l.log(2, template, args) }
func (l *grpcLogger) Errorf(template string, args ...any) { l.log(3, template, args) }

func (l *grpcLogger) Named(name string) dto.Logger {
	newName := name
	if l.name != "" {
		newName = l.name + "." + name
	}
	return &grpcLogger{client: l.client, name: newName, cooldown: l.cooldown}
}

// logCooldown 日志失败冷却（自决4）：一次失败后进入冷却，期内日志调用不再发请求、
// 直接丢弃，冷却期满后下一次调用恢复正常发送。没有冷却的话，主程序卡死时插件
// 每条日志都要等满时限，循环里打日志的插件会被拖到每秒一条；代价是冷却期内主
// 程序恢复了的日志也丢。
type logCooldown struct {
	mu    sync.Mutex
	until time.Time
}

// active 当前是否处于冷却期
func (c *logCooldown) active() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Before(c.until)
}

// arm 一次失败后进入冷却
func (c *logCooldown) arm() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until = time.Now().Add(liveness.LogCooldown)
}

func (l *grpcLogger) log(level int32, template string, args []any) {
	if l.cooldown.active() {
		return // 冷却期内直接丢弃（失败即丢，决策6）
	}
	strArgs := make([]string, len(args))
	for i, a := range args {
		strArgs[i] = fmt.Sprintf("%v", a)
	}
	if _, err := l.client.Log(context.Background(), &gen.LogRequest{
		Level:      level,
		Template:   template,
		Args:       strArgs,
		LoggerName: l.name,
	}); err != nil {
		l.cooldown.arm()
	}
}
