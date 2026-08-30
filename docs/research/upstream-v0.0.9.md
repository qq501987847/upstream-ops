# UpstreamOps v0.0.9 远程版本研究

**研究日期：** 2026-08-30  
**仓库：** `https://github.com/bejix/upstream-ops.git`  
**比较范围：** `v0.0.8` (`dd82bfb0683fd3769a5b6d3b0fd36eeb4dfafdaa`) 到 `v0.0.9` 的剥离提交 `f7a47138ac35611f82caeb139ff80f73a50cf942`。  
**标签对象：** `v0.0.9` (`f121910e1326f5d57aeaad8ac9c6705f58383893`)。提交时间为 2026-08-10 18:50:20 +08:00。

所有远程代码链接都固定到提交哈希，便于复核；对当前工作区的判断以本地文件和行号为准。该工作区存在大量未提交改动，本文不将它们视为可丢弃的基线。

## 结论

不建议直接 cherry-pick 或整体合并 `v0.0.9`。该版本的提交标题和正文明确标注 **BREAKING CHANGE**：它删除了 Sub2API 上游动态同步的 API、存储、syncer、AdminClient 和设置页；当前工作区仍在 `backend/api/api.go:67,120` 注册 `UpstreamSync`，并保留 `backend/api/upstream_sync.go`、`backend/syncer/service.go`、`frontend/components/settings/upstream-sync-settings.tsx`。整体合并会使现有同步、账号落库和分组调度链路消失。

可考虑以小补丁方式移植的优先级如下：

1. 先补流式响应的可配置保活、空闲超时和最大 SSE 行长度（低风险，但需对照本地流式错误语义）。
2. 在不替换本地 `PricingCatalog` 和组级 `token`/`per_request` 语义的前提下，选择性移植图片/视频请求解析及 Responses 嵌套 usage 解析（中风险）。
3. 只有确定下游需要时，才评估系统提示词注入或 `service_tier` 规则（会改变请求内容/服务等级，需管理员审计）。
4. Responses WebSocket、Responses 工具桥接属于高风险协议改动，当前版本没有实际需求证据，应单独立项和测试，不随本次合并带入。

## 破坏性变更

| 区域 | `v0.0.9` 的事实 | 对当前工作区的影响 | 建议 |
| --- | --- | --- | --- |
| 上游同步 API | 删除 `backend/api/upstream_sync.go`（294 行），并从 `backend/api/api.go` 移除 `Deps.UpstreamSync` 与 `registerUpstreamSync`。证据：[删除 diff](https://github.com/bejix/upstream-ops/commit/f7a47138ac35611f82caeb139ff80f73a50cf942)。 | 当前 API 仍用于分组/账号同步、模型同步和管理员操作。 | 保留本地 API；若需吸收网关代码，逐文件移植，禁止合并 API 删除。 |
| 同步服务与测试 | 删除 `backend/syncer/service.go`（2538 行）及其测试（2290 行）。 | 当前 `syncer` 还承载账号状态、模型和价格同步相关逻辑。 | 不删除；先为新增健康探测/状态复用建立独立接口。 |
| 同步存储 | 删除 `backend/storage/upstream_sync.go`（418 行）。 | 本地数据库中的同步组、账号和映射表仍被使用。 | 保留模型与迁移；不要按远程版本重做 AutoMigrate。 |
| Sub2API AdminClient | 删除 `backend/connector/sub2api/admin.go` 与测试。 | 当前工作区仍有 `backend/connector/sub2api/admin.go`，且用户希望继续同步上游账号。 | 保留；未来可把网关增强与 AdminClient 解耦。 |
| 同步设置 UI | 删除 `frontend/components/settings/upstream-sync-settings.tsx`（2415 行）。 | 当前页面仍是账号/分组配置入口。 | 保留，并继续显示账号名称、倍率和状态，而不是远程版本的删除结果。 |
| 通知与调度 | 提交正文声明 `upstream_sync_group_changed`、`upstream_sync_profit_price_changed` 失效，移除 `scheduler.profitCron`/利润同步任务；`runRates` 不再调用 `SyncAllOnRateScan`。 | 当前调度器仍维护同步和倍率重排；用户要求复用上游状态以降低探测成本。 | 保留同步事件；把“上游状态可复用”接到现有监测结果，不恢复已删除的利润任务假设。 |
| 数据库历史表 | 提交正文说明 `upstream_sync_*` 历史表保留但不再由 AutoMigrate 维护，且需自行清理。 | 直接应用远程迁移可能造成未来 schema 漂移或误删数据。 | 不执行表删除；先导出/核对数据，再设计显式迁移。 |

提交正文原文：[f7a47138 commit message](https://github.com/bejix/upstream-ops/commit/f7a47138ac35611f82caeb139ff80f73a50cf942)。对 `v0.0.8` 的代码检索没有发现实际的 `profitCron` 或 `profit_price` 字段；因此这两项应视为发布说明兼容性提醒，不能据此假设当前数据库已有可直接迁移的利润任务。

## 网关增强对照

| 能力 | 远程代码证据 | 对本项目的价值 | 风险与迁移判断 |
| --- | --- | --- | --- |
| 动态价格目录与多模式计费 | `backend/gateway/pricing.go:26-97` 扩展 priority、缓存、长上下文、图片/视频字段和 `token`/`per_request`/`image`/`video`；`:204-364` 实现远程价目 hash、缓存和轮询；`:712-958` 计算分桶、服务等级、尺寸和时长价格。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/pricing.go#L26-L97) | 可作为“按 token”和未来媒体计费的算法参考；当前工作区已经有组级 `token` 与 `per_request`，见 `backend/gateway/pricing.go:15-54,487-514`。 | 不要整体替换本地价格模型。远程价目自动下载会改变客户账单；`fetchBytes` 使用 `io.ReadAll`（`:366-382`）没有响应大小上限，hash 不一致只记录日志仍写入（`:331-363`）。若采用，必须增加大小上限、签名/审批、版本锁定和变更审计。 |
| 图片/视频计费输入解析 | `backend/gateway/billing_request.go:8-155` 从路径、`n`、`size`/`resolution`、`duration` 和 Responses `image_generation` 工具输出推导请求数、尺寸和时长。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/billing_request.go#L8-L155) | 能补足当前按次/按 token 之外的媒体请求计量。 | 先抽成纯函数并覆盖异常 JSON、流式终态和上游未返回 usage；不要改变现有“失败重试不重复扣费”规则。 |
| Responses/缓存 usage 解析 | `backend/gateway/usage_parse.go:20-180` 支持顶层和嵌套 `response.usage`、cache buckets、image/reasoning tokens；`pricing_dynamic_test.go:13-101` 覆盖动态价格和多种计费。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/usage_parse.go#L20-L180) | 可提高用量/积分扣费在不同兼容上游下的完整性。 | 保持本地 `SplitOpenAIUsageBuckets` 互斥分桶约定，避免 cache token 双重计费；增加账单回放测试后再合入。 |
| 组级系统提示词注入 | `backend/gateway/system_prompt.go:17-67` 定义按顺序、按 key、可覆盖的规则；`:232-365` 注入 Chat/Responses/Anthropic；`:375-383` 处理 Responses WebSocket。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/system_prompt.go#L17-L67) | 对多租户统一约束有用，但不是账号探测或计费必需项。 | 会修改用户请求语义，需明确告知租户、权限控制、审计和敏感信息策略；还需要迁移 `GatewayGroup.SystemPromptRulesJSON`（远程 `backend/storage/model.go:382-386`）及 key 删除清理。中风险，延后。 |
| `service_tier` 策略 | `backend/gateway/service_tier.go:24-35` 定义规则；`:147-200` 支持过滤、拦截、强制 priority；`:203-275` 支持 key/model 匹配。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/service_tier.go#L147-L200) | 可按客户或模型控制 OpenAI 服务等级。 | 发布 README 声称支持 `default` 及 force `default`/`priority`，但实际 `normalizeServiceTier`（`:119-130`）只接受 `all`、`priority`、`flex`，动作实现也只有 `force_priority`。以代码而非 README 为准；移植前先决定是否补齐 `default`，否则会产生配置误导。 |
| Responses WebSocket | `backend/gateway/runtime_ws.go:20-145` 升级、鉴权、选择原生 Responses 路由；`:162-249` 双向转发和 usage；`:285-367` 终态与 URL 辅助。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/runtime_ws.go#L20-L145) | 仅满足使用原生 Responses WebSocket 的客户端。 | 当前工作区 `backend/gateway/runtime_public.go:278-299` 明确返回 501，属于有意未实现。远程 `wsResponsesTerminal` 在 `runtime_ws.go:298-300` 将 `response.incomplete` 判为成功，可能导致不完整响应仍计费；必须先定义结算策略。高风险，暂缓。 |
| Responses 工具桥接 | `backend/gateway/protocol/responses_tools_bridge.go:33-54,183-275` 处理 custom、namespace、`tool_search` 工具及命名冲突；`protocol_bridge.go:67-105,129-152` 在 Responses 与 Chat/Anthropic 间使用桥接。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/gateway/protocol/responses_tools_bridge.go#L183-L275) | 让 Responses 请求落到非 Responses 上游时保留工具调用。 | 改动跨请求转换、流式转换和 usage；当前工作区已移除这些文件，不能只复制一个文件。仅在实测有该协议需求时单独合入，并补端到端工具调用测试。 |
| 流式连接硬化 | `backend/config/config.go:228-275` 增加保活间隔、空闲超时、SSE 行上限；远程 `backend/gateway/runtime_stream.go` 使用配置并识别无终态 EOF，`stream_sse.go:91-129` 分类终态。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/config/config.go#L228-L275) | 对长响应和异常上游更可控，能减少连接假死。 | 当前工作区仍使用固定默认值；这是最适合先移植的独立改动，但需确保客户端断开后的 drain/计费行为不回归。 |
| Key 删除事务 | 远程 `backend/storage/gateway.go:274-292` 增加 `DeleteWithGroupMutation`，在同一事务内更新组规则并删除 key。[源码](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/backend/storage/gateway.go#L274-L292) | 可借鉴解决“分组/账号删除后规则引用残留”问题。 | 当前工作区已有同名实现，说明该部分已被保留；合并时只需确认测试覆盖，不要重复 cherry-pick。 |

远程 `go.mod` 仅为 WebSocket 增加 `github.com/coder/websocket` 间接依赖（[go.mod](https://github.com/bejix/upstream-ops/blob/f7a47138ac35611f82caeb139ff80f73a50cf942/go.mod)）；Provider CRUD、路由 CRUD 并不是该版本新增能力，不能把 v0.0.9 当作账号管理 API 的替代实现。

## 与当前账号、映射和计费需求的对应

当前工作区已经形成了较清晰的配置边界，实施时应保持这个边界：

1. **上游账号/渠道**：直连渠道通过 `CreateProviderInput` 的 `name`、`base_url`、`api_key`、协议和默认计费倍率保存（`backend/gateway/admin_types.go:85-110`）；同步型账号继续走现有 `UpstreamSync`/`syncer`，不要因远程删除而改成只能手工录入。
2. **路由与模型映射**：路由输入包含源渠道/源分组、权重、倍率转换、`billing_rate_multiplier`、启用状态和 `model_mapping`（`backend/gateway/admin_types.go:113-132`）。组的 `models_mode`、`models_json` 和 `model_mapping` 共同决定对外模型列表与上游模型名；模型同步/测试结果已携带渠道名、源分组名、上游模型和延迟（`:159-246`），应继续向管理员显示真实名称和倍率。
3. **价格覆盖**：当前价格面板说明覆盖表优先于内置价，输入单位是 `$/MTok`，未覆盖模型费用为 0（`frontend/components/gateway/prices-panel.tsx:46-49`）。先设置每个公开模型的 input/output（及 cache）价格，再做一次真实请求回放验证。
4. **两种扣费**：组创建/更新 DTO 已有 `billing_mode` 和 `per_request_price`（`backend/gateway/admin_types.go:12-55`）；当前实现只允许 `token` 与 `per_request`，按次价是管理员设置的最终 USD 售价，成功客户端请求扣一次，失败重试/顺延尝试为 0（`backend/gateway/pricing.go:15-54,487-514`）。这正是用户当前提出的两种模式，不应被远程新增的媒体模式覆盖。
5. **积分换算**：若向外按积分展示，建议保留内部 USD 作为唯一结算基准，再由管理员设置 `points_per_usd`（或等价比例）转换展示与扣减；不要把积分直接混入上游倍率，避免倍率和售价重复相乘。当前公开用量返回已读取 `PointsPerUSD`（`backend/gateway/runtime_public.go:250-274`），应沿用该方向。

## 推荐迁移顺序与验收

### 第一阶段：不改变账单

- 将远程流式配置字段和默认值以小提交移植；配置缺省时保持当前行为。
- 为 SSE 正常终态、上游 EOF、空闲超时、客户端断开后的 usage drain 增加测试。
- 用一组固定 token/倍率/按次价格样本回放，断言 USD 和积分结果完全不变。

### 第二阶段：补齐 usage 输入

- 独立移植 `billing_request.go` 的纯解析逻辑和 Responses 嵌套 usage 解析。
- 对未知尺寸、负时长、缺失 usage、失败响应明确采用 0 费用或拒绝策略，并写入审计字段。
- 增加媒体计费开关前的管理员预览，不自动启用远程价格。

### 第三阶段：按需协议能力

- 先确认真实客户端是否使用 Responses WebSocket/工具桥接，再建立端到端测试矩阵（原生 Responses、Chat、Anthropic、流式和工具调用）。
- 明确 `response.incomplete` 是否收费；在规则落地前禁止复用远程的 `success=true` 判定。
- 系统提示词和 `service_tier` 需加版本化配置、审计日志和按 key 的权限范围。

**验收门槛：** `git diff --check` 通过；现有同步 API、同步表和前端入口仍可用；同一请求在 `token` 与 `per_request` 模式下的扣费结果可解释且可回放；远程价格源不可在无管理员确认时改变已生效价格；所有新增协议能力都有失败/超时/断线测试。

## 可复核命令

```bash
git show --no-ext-diff --format=fuller f7a47138ac35611f82caeb139ff80f73a50cf942
git diff --no-ext-diff --stat v0.0.8..f7a47138ac35611f82caeb139ff80f73a50cf942
git diff --no-ext-diff v0.0.9 -- backend/api backend/syncer backend/gateway backend/storage frontend/components/settings
```

