# 即时通用事件查询 + 菜单独立化

## Context

现状：

* [approval\_instant.go](file:///c:/Users/minqi/beholder-go/internal/service/instant-common/approval_instant.go) 只支持 Approval 事件的即时查询，过滤条件固定为 `Addresses=[tokenAddr] + topic0=ApprovalEventTopic`，去重键固定为 `ApprovalEvent.gorm primary_key = spender`，硬编码在 model 里。

* [web/approval.html](file:///c:/Users/minqi/beholder-go/web/approval.html) 等 7 个 HTML 页面各自维护一份相同的 `<nav class="top">` 菜单，新增页面要改 7 处。

* [event\_model.go L736-L748](file:///c:/Users/minqi/beholder-go/internal/service/getEvent/event_model.go#L736-L748) 的 `NewCollector` 第二个参数是 model，去重键由其 gorm `primary_key` 决定，**不能在不修改 model 的前提下临时指定去重字段**。但其 `processCollector` 模式（[L724-L729](file:///c:/Users/minqi/beholder-go/internal/service/getEvent/event_model.go#L724-L729)）支持自定义 process，无内置收集状态。

目标：

1. 新增通用即时查询：前端可指定 topic0/1/2/3 与 address 筛选，可选单字段去重，配套前端页面。
2. 把菜单从各 HTML 抽到独立 `web/nav.js`，加新页面只需改 nav.js 一处。

## 实施方案

### Part 1：通用即时事件查询

#### 1.1 后端 service：[internal/service/instant-common/event\_instant.go](file:///c:/Users/minqi/beholder-go/internal/service/instant-common/event_instant.go)（新建）

仿 [approval\_instant.go](file:///c:/Users/minqi/beholder-go/internal/service/instant-common/approval_instant.go) 的整体结构（`clients` 字段、`chainName`、缺省区块逻辑），但**不复用 ApprovalEvent model**——因为去重键要由用户参数临时指定。

核心设计：

* `EventResult` DTO 暴露事件全部原始字段：`chainId/blockNumber/txHash/address/topic0..3/data/logIndex/repeatCount`（data 为完整 hex 字符串，不做 ABI 解码——通用性优先）

* `EventInstantService` 结构体持有 `clients map[string]*utils.Web3Client`

* `GetEvents(ctx, chainId, address, topic0, topic1, topic2, topic3, dedupField, startBlock, endBlock)` 返回 `([]EventResult, actualStart, actualEnd, error)`

* `dedupField` 单字段，取值集合：`""` / `topic1` / `topic2` / `topic3` / `address` / `txHash` / `blockNumber`；空 = 不去重（每条 log 用 `txHash|logIndex` 作 key，效果等同不去重但 repeatCount 仍为 1）

去重实现：**不复用** **`getevent.NewCollector`**（其 model 模式去重键硬绑 model primary\_key，processCollector 模式无收集状态）。自己写一个轻量 `genericCollector`，仿 [event\_model.go L751-L826](file:///c:/Users/minqi/beholder-go/internal/service/getEvent/event_model.go#L751-L826) 的 `eventCollector`/`segmentCollector` 模式，但 `DedupKey(l *types.Log) (string, bool)` 用闭包注入；调用 `getevent.BackwardConcurrent(ctx, client, start, end, filter, genericCollector, ConcurrentConfig{SegmentSize:999, MaxWorkers:18})` 复用其分段并发拉取与合并框架（`BackwardConcurrent` 接受任何 `ConcurrentCollector` 实现，[get\_event.go L172-L207](file:///c:/Users/minqi/beholder-go/internal/service/getEvent/get_event.go#L172-L207)）。

字段值提取（仿 [event\_model.go L315-L335](file:///c:/Users/minqi/beholder-go/internal/service/getEvent/event_model.go#L315-L335) 的 `fieldValue`，但只处理通用查询支持的 6 种来源）：

* topic1/2/3：取 `l.Topics[idx]` 后 20 字节小写 hex（与 `formatTopic` 一致）

* address：`strings.ToLower(l.Address.Hex())`

* txHash：`strings.ToLower(l.TxHash.Hex())`

* blockNumber：`strconv.FormatUint(l.BlockNumber, 10)`

FilterQuery 构造：

* `Addresses`：当 `address` 非空时填入（支持单值；多值需求暂不实现，避免不同链浏览器跳转复杂化）

* `Topics`：4 槽位，用户给定的 topic0/1/2/3 各填一个 hash；空槽位为 `nil`（eth\_getLogs 通配语义）

* `FromBlock/ToBlock` 不设置（由 `BackwardConcurrent` 内部填，与 [approval\_instant.go L123-L126](file:///c:/Users/minqi/beholder-go/internal/service/instant-common/approval_instant.go#L123-L126) 注释一致）

#### 1.2 HTTP handler：[internal/controller/beholder\_controller.go](file:///c:/Users/minqi/beholder-go/internal/controller/beholder_controller.go)（修改）

* L24 附近：`BeholderController` 新增字段 `eventInstant *instantcommon.EventInstantService`

* L33 附近：`NewBeholderController` 中追加 `eventInstant: instantcommon.NewEventInstantService(clients)`

* L65-68：`instant` 路由组追加 `instant.GET("/events", c.getEvents)`

* 新增 `getEvents(ctx *gin.Context)` 方法（仿 [getApprovals L131-L171](file:///c:/Users/minqi/beholder-go/internal/controller/beholder_controller.go#L131-L171)）：

  * 参数：`chainId`(默认 1)、`address`、`topic0/1/2/3`、`dedupField`、`startBlock`、`endBlock`

  * 校验：chainId 在 1-6；address 与 topicN 若非空需通过 `ethcommon.IsHexAddress`（address）/`ethcommon.HexToHash`（topicN）校验

  * `dedupField` 校验值集合，非法值返回 400

  * 响应 envelope：`{chainId, address, topic0, topic1, topic2, topic3, dedupField, count, scannedStart, scannedEnd, content}`

#### 1.3 前端页面：[web/event\_query.html](file:///c:/Users/minqi/beholder-go/web/event_query.html)（新建）

仿 [approval.html](file:///c:/Users/minqi/beholder-go/web/approval.html) 整体结构（卡片样式、表格、status/meta/tableWrap、Phalcon 链接、地址 shortAddr、chainId explorer 映射），但：

* 表单字段：chainId / address / topic0 / topic1 / topic2 / topic3 / dedupField(下拉) / startBlock / endBlock

* dedupField 下拉选项：`不去重` / `topic1` / `topic2` / `topic3` / `address` / `txHash` / `blockNumber`

* 表格列序：`# / Block / TxHash / Address / Topic0 / Topic1 / Topic2 / Topic3 / Data / LogIndex / RepeatCount`

* 默认按 `repeatCount` 降序排序（与 approval.html 一致）

* 顶部菜单用新的 `data-active` 占位模式（见 Part 2）

#### 1.4 路由注册：[cmd/main.go](file:///c:/Users/minqi/beholder-go/cmd/main.go) L91-104（修改）

追加：`r.StaticFile("/event-query", "./web/event_query.html")`

### Part 2：菜单独立化（前端 JS 注入）

#### 2.1 新建 [web/nav.js](file:///c:/Users/minqi/beholder-go/web/nav.js)

```js
const NAV_ITEMS = [
    { href: "/approval",             label: "即时 Approval" },
    { href: "/event-query",          label: "通用事件查询" },  // 新增项
    { href: "/pair-sync-burn",       label: "Pair·Sync·Burn" },
    { href: "/burn-events",          label: "Burn Events" },
    { href: "/solidary-sync-events", label: "Solidary Sync" },
    { href: "/solidary-burn-cross",   label: "Sync × Burn Old" },
    { href: "/send-event",           label: "发送任务" },
    { href: "/watchlist",            label: "函数监控" },
];

function renderNav(navEl) {
    if (!navEl) return;
    const active = navEl.dataset.active;
    navEl.innerHTML = NAV_ITEMS.map(it =>
        `<a href="${it.href}"${it.href === active ? ' class="active"' : ''}>${it.label}</a>`
    ).join("");
}

document.addEventListener("DOMContentLoaded", () => {
    document.querySelectorAll('nav.top[data-active]').forEach(renderNav);
});
```

菜单源数据来自 [approval.html L55-L63](file:///c:/Users/minqi/beholder-go/web/approval.html#L55-L63) 的现有 nav 块（顺序与文案保持一致），仅在"即时 Approval"之后插入新加的"通用事件查询"项。

#### 2.2 静态文件路由：[cmd/main.go](file:///c:/Users/minqi/beholder-go/cmd/main.go) L91-104（修改）

追加：`r.StaticFile("/web/nav.js", "./web/nav.js")`（保持现有逐个 StaticFile 风格，不引入 `r.Static` 整目录以免暴露其他文件）

#### 2.3 改造 7 个现有 HTML 页面

统一替换模式：把每个文件中的 `<nav class="top">...7 行 <a>...</nav>` 块替换为：

```html
<nav class="top" data-active="<本页 href>"></nav>
<script src="/web/nav.js"></script>
```

涉及文件（含 `data-active` 值）：

* [web/approval.html](file:///c:/Users/minqi/beholder-go/web/approval.html) → `data-active="/approval"`

* [web/pair\_sync\_burn.html](file:///c:/Users/minqi/beholder-go/web/pair_sync_burn.html) → `data-active="/pair-sync-burn"`

* [web/burn\_events.html](file:///c:/Users/minqi/beholder-go/web/burn_events.html) → `data-active="/burn-events"`

* [web/solidary\_sync\_events.html](file:///c:/Users/minqi/beholder-go/web/solidary_sync_events.html) → `data-active="/solidary-sync-events"`

* [web/solidary\_burn\_cross.html](file:///c:/Users/minqi/beholder-go/web/solidary_burn_cross.html) → `data-active="/solidary-burn-cross"`

* [web/send\_event.html](file:///c:/Users/minqi/beholder-go/web/send_event.html) → `data-active="/send-event"`

* [web/watchlist.html](file:///c:/Users/minqi/beholder-go/web/watchlist.html) → `data-active="/watchlist"`

`<script src="/web/nav.js"></script>` 统一放在 `<nav>` 之后、原页面 `<script>` 之前。新建的 `event_query.html` 同样采用此模式。

`nav.top` 的 CSS 样式保持原样（在各页面 `<style>` 中保留），不迁到 nav.js——避免 CSS 改动叠加，最小化风险。

## 验证步骤

1. `go build ./...` 确保编译通过
2. 启动服务后用浏览器访问：

   * `http://localhost:8090/approval` —— 检查菜单 8 项正常显示、"即时 Approval" 高亮

   * `http://localhost:8090/event-query` —— 新页面菜单"通用事件查询"高亮

   * 其他 6 个页面逐一访问，确认菜单与高亮正确
3. 在 `/event-query` 跑两组对照测试（用 chainId=1, address=USDC 合约 `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48`, topic0=Approval 事件签名 `0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925`, 10000 区块范围）：

   * `dedupField=topic2`：结果条数与 [`/approval?chainId=1&tokenAddress=0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48`](http://localhost:8090/approval) 一致（按 spender 去重）

   * `dedupField=`（不去重）：结果条数 ≥ 上一组（每条原始 log 单独一行）
4. 临时在 `web/nav.js` 加一个测试项，刷新任一页面确认菜单实时更新（验证"加新页只改 nav.js"诉求成立）
5. 浏览器 DevTools Network 面板检查 `/web/nav.js` 返回 200

