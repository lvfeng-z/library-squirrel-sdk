# library-squirrel-sdk

[LibrarySquirrel](https://gitee.com/lv__feng/library-squirrel) 的插件开发 SDK：定义插件与宿主之间的 gRPC 协议（proto 契约与生成代码）、`PluginContext` 宿主能力访问绑定，以及插件渲染契约类型（`dto/render`）。

插件以独立进程运行，经本 SDK 与宿主通信——主程序与插件之间是进程边界，互不传染对方协议义务。

## 用户决策偏好域（PluginContext 三方法，契约 v13）

插件经用户问答沉淀的**决策记忆**存储：插件问（自建 dialog + 前端通信）→ 用户答 → 落宿主偏好域 → 用户可在主程序记忆管理页查看与删除，删除后插件下次**重新问**。三方法挂在 `PluginContext`（`dto.PluginContext`）：

```go
// 读：无记录返回 (nil, false, nil) 不报错——据此回落重新发起问答
v, ok, err := ctx.GetPreference("illust.form")

// 写：整值覆写（同键已存在则整体重写），值恒为完整信封
err = ctx.SetPreference("illust.form", &sdkdto.PreferenceValue{
    SchemaVersion: 1,             // 值结构版本，初值 1，规则类值演进时自管升版
    Title:    "图文形态",          // 写入时随值携带，供宿主记忆管理页展示
    Data:     `{"form":"multi"}`, // 插件自定义负载（JSON 文本），宿主只存不解释
})

// 列：本插件全部偏好键（跨插件键互不可见）
keys, err := ctx.ListMyPreferences()
```

要点：

- **与 GetValue/SetValue 的边界**（一句话判据）：删掉它之后用户会被重新问吗？会 → 偏好域；不会 → settings/plugin_storage。偏好域存「用户的决策」，plugin_storage 存「插件的配置」。
- **写入纪律**（约定不强制）：仅写经用户问答确认的决策——偏好用户可见（宿主记忆管理页），把插件内部状态当偏好写入会污染用户可见的记忆列表。
- **无删除方法**：「忘掉」是用户权利，删除仅经宿主管理面——插件只能覆写不能销毁记忆。
- **旧宿主降级**：契约 <13 的宿主未实现对应 RPC，调用得 gRPC `Unimplemented`，应优雅降级（回落为每次都问），不当数据错误处理。

## 流等待期心跳（契约 v14）

插件在流式 RPC（`Create`/`Start`/`Resume`）的 handler 执行期可周期上报**心跳块**保活当前流，越过宿主 60 秒空闲超时窗（`liveness.ReaderIdleTimeout`）——适用 handler 内的长等待（等用户输入、串行外部请求、重试退避循环）。语义＝「本等待点有界且仍在推进」：**每个上报心跳的等待点须保有自身超时**（弹窗 dismiss 上限、二维码有效期、HTTP 超时），在永不收口的等待里上报会让宿主失效 hang 检测。

- **接入**：`Create` 实现可选接口 `dto.HeartbeatCreateFetcher`（`CreateWithHeartbeat(ctx, url, reporter)`，ctx 首参为契约 v24 的调用上下文）；`Start`/`Resume` 经 `dto.HeartbeatFromContext(ctx)` 取用（未注入返回 `dto.NoopHeartbeat`，免判空）。上报器随每次 RPC 调用到达、按流程独立。
- **调用**：`reporter.Heartbeat()` 并发安全、限频 20 秒（`liveness.HeartbeatInterval`），可任意 tick 频率调用；生命周期由 SDK 管理（handler 返回即关闭），等待终结时须停止自挂的 ticker。旧宿主（契约 <14，含未协商）为 no-op，可按 `transport.HostContractVersion()` 自适应。
- **不支持**：`Start`/`Resume` 返回后的 pull 数据传输期无心跳——传输停滞超窗被杀是正确的 hang 检测。完整约定见主仓 `doc/plugin-dev-guide.md` 6.1「流等待期心跳」。

## 调用超时集中定义（liveness 归类表）

主程序与插件两个方向全部 53 个 RPC 调用按「它在等什么」归入八类，时限只在 `liveness/timeout_policy.go` 集中定义（两张按 gRPC 方法全名的归类表；全部时长经包级变量持有，测试可整体缩短注入）：

| 类别 | 时限 | 归入的调用 |
| --- | --- | --- |
| 一、快速查询与配置 | 10 秒 | 插件→主程序 34 个（设置读写 5、偏好 3、库查询 23、取插件根目录 1、推消息与退订 2） |
| 二、前置决议 | 1 秒 | 代理解析（失败即降级） |
| 三、有业务等待 | 30 秒 | 主程序→插件 9 个（激活、生成作品信息、重试、暂停、停止、查原站顺序、查父集关系、站点浏览器打开与关闭） |
| 四、尽力而为 | 5 秒 | 主程序→插件 2 个（关停、设置变更通知） |
| 五、长数据流 | 空闲窗 60 秒、心跳间隔 20 秒（不设总时限） | 任务创建流、开始、续传、作者拉取流 |
| 六、日志上报 | 1 秒，失败后 5 秒冷却 | 日志上报（每条日志一次调用） |
| 七、长连接订阅 | 不设 | 订阅前端事件（由退订或取消结束） |
| 建任务 | 不设 | `CreateTask`——同步覆盖本地导入工作台的整条创建流（记载实测 310 秒到 38 分钟），判活由主程序侧任务创建流的空闲窗承担 |

- **插件→主程序自动套时限**：`liveness.HostDialOptions()` 返回带一问一答式调用拦截器的 dial options（生产接线点＝`transport/plugin_server.go` 激活处理器里对宿主服务的拨号），插件作者无感知——`PluginContext` 方法签名不变。拦截器规则三条：只管 SDK 自己定义的服务（方法全名以 `/plugins.` 开头，go-plugin 内部服务不受影响）；表里「不设」的不动、**表外方法同样不动**——新增调用不归类则守卫用例（`liveness/timeout_policy_test.go`）失败；调用方上下文已带更早的截止时间则尊重调用方（只收紧、不放宽）。
- **主程序→插件逐处套时限**：不挂拦截器（主仓代理的用例靠假客户端），主仓代理与关停、设置变更通知的常量收拢引用 `BusinessWaitTimeout` / `BestEffortTimeout`，主程序侧守卫用例对照本表断言逐调用点带截止时间。
- **日志冷却**：日志上报失败后 5 秒（`LogCooldown`）内不再发请求、直接丢弃，期满后下一次调用恢复正常发送——主程序卡死时循环里打日志的插件不会被拖到每秒一条；代价是冷却期内主程序恢复了的日志也丢。
- 原 `UnaryRPCTimeout`（30 秒）已并入类别三并改名 `BusinessWaitTimeout`，数值不变；`ReaderIdleTimeout`、`HeartbeatInterval` 两个常量不动。

## 取消信号送进插件处理器（契约 v24）

`dto.WorkFetcher` 的五个方法（`Create`/`CreateWorkInfo`/`Retry`/`Pause`/`Stop`）与 Create 的可选心跳接口 `HeartbeatCreateFetcher.CreateWithHeartbeat` 均以 `context.Context` 为首参——SDK 服务端把调用上下文透传给插件处理器：宿主放弃等待（超时或主动取消）时，取消信号随本次调用到达插件，插件应在长流程等待点监听 ctx 并尽快收尾返回（此前这五个处理器拿不到调用上下文，主程序超时放弃后插件手里的活照旧跑完）。`Start`/`Resume` 原本就带 ctx，语义不变。线上协议（proto 消息与流形态）不变。

- **源码级破坏、契约 23 升 24**：SDK 接口签名更换，旧编译插件须随新签名重编。主程序最低支持同步上移到 24——声明 23 及以下的插件包在新主程序加载期被拒载并提示升级，捆绑包随之重建；与第 9、10、12 代同派（源码级破坏即升版并同步上移最低支持），并承第 19、20 代先例（立硬边界、不留混装载）。
- 插件内部等待点如何接入（本地导入文件核对循环等长流程）见各插件仓实现与主仓 `doc/plugin-dev-guide.md` 的「调用超时与取消」章节。

## 设置驱动的派生面热生效（resolver 契约）

插件可自带 resolver 脚本：宿主在激活完成后与每次设置落库后，以插件全量设置为输入求值它，得到各派生面（作品拉取/作者拉取/站点浏览器/资源类型/前端扩展）上已声明条目的参与度快照。`settingresolver/` 提供 TS 契约类型与本地 harness，**非破坏交付**——gRPC/proto 零改动、契约版本零 bump：

- **`settingresolver/contract.d.ts`** — resolver 契约类型（输入 `ResolverInput`、输出 `ResolverOutput`、条目 `ResolverEntry`、入口函数 `ResolverFn`），逐字镜像宿主 `backend/plugin/settingresolver/contract.go` 文档化的调用约定。宿主为契约权威源，本文件只提供类型面。纯 JS 脚本仓可经 JSDoc 引用：`/** @type {import('library-squirrel-sdk/settingresolver/contract').ResolverFn} */`（按本仓实际检出路径调整导入串）。
- **`settingresolver/harness.mjs`** — 本地 harness（零依赖，node 运行）：在镜像宿主求值环境的沙箱（全新运行时、零宿主绑定、`Date`/`Math.random` 已删除、500ms 超时、64KB 体积上限）中对样本设置跑插件自己的 resolver，报告通过/失败与输出 shape 校验结果；给 `--manifest plugin.json` 时以清单默认设置 dry-run 并核对声明集（镜像安装闸门）。

```bash
node settingresolver/harness.mjs resolver.js --manifest plugin.json \
  --settings '{"enableParticipation": "false"}'
```

脚本编写要点：顶层定义 `function resolve(input)`；输入 `input.settings` 的值以存储形态喂入（设置值统一以 string 存储，boolean 设置为 `"true"`/`"false"`，比较前自行归一）；输出 `{version: 1, entries: [...]}` 为快照语义（未列出条目 = 基线参与）；纯函数纪律（同一输入必产出同一输出）；语法面锚定 ES2015 常用语法（const/箭头/模板串/解构可用，async/await 与可选链等 ES2017+ 勿用——node harness 的语法面宽于宿主引擎，harness 通过不代表宿主语法面通过）。完整契约与失败语义见主仓 `doc/plugin-dev-guide.md` 的 resolver 章节。

## 许可协议

本项目采用 [MIT](LICENSE) 许可协议。

Copyright (c) 2026 lvfeng

## 主动提交任务

契约 25。将下段存入使用本 SDK 的 Go 模块的独立目录 `submit_test.go`，运行 `go test . -run TestCreateExamples` 可离线核对两种生产函数的帧序列。实际插件从上下文取得 `host, ok := any(pluginContext).(dto.TaskSubmitter)`，检查 ok 后在后台调用以下任一示例，按执行器需要补充站点、URL 和插件数据。

1. 仅执行任务的已启用 workFetch 条目 main 省略 urlPatterns，调用 `r, err := host.SubmitTasks(ctx,"main",single)`。
2. 同时声明 urlPatterns 的 main 条目保留原 Create 方法供宿主输入链接使用，主动创建时调用 `r, err := host.SubmitTasks(ctx,"main",tree)`。父任务的 PluginTaskId 在流内唯一，首帧携带首批子行，余批共用该标识和同一提交项 ID，最后一批 Last 为真。

SDK 自动保活、发送结束消息。生产者遇 emit 错误立即返回，主动取消请返回 context.Canceled 并保留 RPC 等待清理。每流最多 4096 项，每个项 ID 最长 128 字节。回执 Retained、Failed、RolledBack 按叶子计，部分完成按 Items 定位独立任务或整棵树。先检查 err 与回执，丢失回执或 unknown 时核对任务管理，不自动重放。仅逐项 none 可调用 retry 重提，complete、partial、unknown 均不能原样重提。

```go
package main

import (
    "context"
    "testing"
    "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

func single(ctx context.Context, emit func(string,*dto.CreateStreamItem) error) error {
    return emit("book", dto.TaskItem(&dto.TaskCreateResponse{
        TaskName:"封面", SiteWorkId:"cover", ResourceType:"image",
        Url:"https://example.org/cover.jpg",
    }))
}

func tree(ctx context.Context, emit func(string,*dto.CreateStreamItem) error) error {
    child := func(id string) []*dto.TaskCreateChildResponse {
        return []*dto.TaskCreateChildResponse{{
            TaskName:id, SiteWorkId:id, ResourceType:"image",
            Url:"https://example.org/"+id+".jpg",
        }}
    }
    parent := &dto.TaskCreateResponse{
        PluginTaskId:"album", TaskName:"相册", Children:child("a"),
    }
    if err := emit("collection", dto.TaskItem(parent)); err != nil { return err }
    if err := ctx.Err(); err != nil { return err }
    return emit("collection", dto.ChildrenBatchItem("album",child("b"),true))
}

// 仅供用户确认重试时调用。每个示例单独提交一项。
func retry(ctx context.Context, host dto.TaskSubmitter, r *dto.SubmitReceipt) (*dto.SubmitReceipt,error) {
    if r == nil || r.State == dto.SubmitUnknown { return r,nil }
    for _,item := range r.Items {
        if item.State != dto.SubmitNone { continue }
        switch item.ItemId {
        case "book": return host.SubmitTasks(ctx,"main",single)
        case "collection": return host.SubmitTasks(ctx,"main",tree)
        }
    }
    return r,nil
}

func TestCreateExamples(t *testing.T) {
    for id,source := range map[string]dto.SubmitSource{"book":single,"collection":tree} {
        n:=0
        err:=source(context.Background(),func(key string,item *dto.CreateStreamItem) error {
            n++
            if key!=id || (n==1 && item.Task()==nil) { t.Fatal(key,n) }
            if n==2 && !item.ChildrenBatch().Last { t.Fatal("缺末批") }
            return nil
        })
        if err!=nil || (id=="book" && n!=1) || (id=="collection" && n!=2) { t.Fatal(err,n) }
    }
}
```
