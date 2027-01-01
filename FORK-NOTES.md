# Fork 说明(自用构建)

上游: https://github.com/QuantumNous/new-api
基础标签: `v1.0.0`(upstream/main ed47b314 = v1.0.0 tag + 6 个发布后修复,2027-01-02 合入)
分支: `custom/v1.0.0-gemini-embed-usage`

## 改动内容

~~`relay/channel/gemini/relay-gemini-native.go` gemini usageMetadata 补丁~~ **已弃用(2026-11-05)**:
上游 PR #8182 随 rc.48 收编,且覆盖面更全——原生 `:embedContent` 与 `batchEmbedContents` 双路径均优先采用
`usageMetadata`(含 `promptTokenDetails` 明细),非原生路径(`GeminiEmbeddingHandler`)同步修复;
fork 版补丁(仅原生单请求路径,gjson 后处理)已从合并结果中移除,`relay-gemini-native.go` 与上游一致。

## Fork 功能:请求详情日志(2026-10-16 新增)

记录每次 relay 请求的完整请求体/响应体,通过 `request_id` 与消费日志(`Log` 表)关联。

- **模型/落库**: `model/request_detail.go` — `RequestDetail` 表(挂日志库,ClickHouse 日志库不支持);列表接口不含 body,正文按 id 单取;含精细耗时指标 `use_time_ms`/`first_response_ms`/`upstream_ms`(上游耗时由 `DoApiRequest`/`DoFormRequest` 打点写入 context,重试取最后一次),token 用量查询时 LEFT JOIN 同 request_id 消费日志(`gorm:"->"` 只读字段,不落库)
- **捕获**: `middleware/body_capture.go` — 包一层 `c.Writer` 截留响应体(流式 SSE 原文),请求体从 BodyStorage/原始流限量读;挂载于 `/v1` HTTP relay、`/pg` playground、`/v1beta` gemini 原生(不含 `/mj`、WS、task plugin 协议路由)
- **开关**(运营设置 → 日志维护页有 UI;默认关):
  - `DetailLogEnabled` — 总开关
  - `DetailLogMaxBodyKB` — 单侧截断上限,默认 64KB,超出置 `truncated=true`
  - `DetailLogRetentionDays` — 保留天数,默认 7;`0` 永不自动清;随"日志清理"系统任务执行
- **查询 API**(仅管理员,access-token scope `log:read`):
  - `GET /api/request_detail/?request_id=&user_id=&channel_id=&model_name=&token_name=&start_timestamp=&end_timestamp=&p=&page_size=`
  - `GET /api/request_detail/:id` — 含完整请求/响应体
- **WebUI**: 侧边栏「使用日志」分组 → 「请求详情」(`RequiredRole ADMIN`),`/usage-logs/details`;feature 代码在 `web/src/features/usage-logs/request-details/`,列表 + 筛选(模型/渠道/用户/令牌/请求 ID/时间)+ 详情弹窗(JSON 美化 + 复制);侧边栏显隐跟随「通用日志」模块配置
- **注意**: 内容为明文 prompt/回复,体量约每请求 KB 级 × 全部 relay 流量,开启前评估磁盘;表格随启动 AutoMigrate 自动建;落库前对请求/响应体做 `strings.ToValidUTF8` 合法化(截断切在多字节字符中间或客户端坏字节会触发 MySQL 1366 丢整条记录,10/19 修复)
- **读取优化(2026-12-09)**: 列表查询原对全量过滤集 `LEFT JOIN logs + GROUP BY`,37 万行时整页物化约 2.6s(COUNT 另占 0.4s);改为两步——分页查询去 JOIN(主键倒序,毫秒级)+ 按本页 request_id 批量点查 logs 回填 token 用量(走 `idx_logs_request_id`,MAX 语义不变);新增 `idx_request_details_model_name` / `idx_request_details_token_name` 索引(过滤 + id 倒序免 filesort,随启动 AutoMigrate 自动加);API 字段结构不变,前端无需改动;单条正文查询(`GetRequestDetailBody`)保留原 join(单行,毫秒级);查询侧测试补于 `model/request_detail_test.go`(分页/过滤/多消费日志 MAX 语义/索引存在性)。Windows 本地 `controller` 包 `TestAuditDatabaseMatrix`/`TestAdminUserRiskOperations*` 因 SQLite `audit.db` 句柄未释放致 `TempDir` 清理失败,干净树同样复现,系平台清理竞态,CI(Linux)不受影响

## Fork 功能:模型路由(2026-10-19 新增)

一个对外模型名(别名)可映射到多个真实模型(可限定渠道标签),跨多渠道复用既有优先级/权重/重试机制。

- **配置**: option `model_route_setting.routes`(JSON 数组,经 `setting/config` 注册;`GET/PUT /api/option/` 读写,校验挂 `validateOptionValue`,更新后 `handleConfigUpdate` 重建渠道缓存)
- **结构**: `[{name, targets:[{model, tag?, weight?}], enabled, remark}]`;targets 自上而下匹配,`tag` 过滤渠道;`weight` 显式替换该目标参与渠道的自身权重参与加权随机(不设则用渠道权重,内存缓存与 DB 兜底两路径一致);别名不得与自身互指、不得指向其他别名(单层展开),重复别名拒绝
- **测试**: `GET /api/model_route/test?name=`(AdminAuth,PAT scope `channel:read`)干跑解析:各目标命中渠道数 + 渠道列表(生效权重/改写目标/优先级/启停)+ 别名可用分组;`GET /api/model_route/simulate?name=&group=&times=`(≤100)用生产选择逻辑跑 N 次加权随机并按渠道聚中;真实请求走前端调 `/pg/chat/completions`(以别名为模型名,计入管理员账户)。WebUI 每条路由行有测试按钮,弹窗含三块:配置解析/模拟选择/真实请求
- **选择**: `model/model_route.go` `ExpandModelRoutes` 在 `InitChannelCache` 构建时把别名注入 `group2model2channels`(该组已有同名真实模型则跳过);内存缓存关闭路径走 `model/ability.go` `GetChannelForRoute`(合并各目标模型 abilities,同渠道首目标优先)
- **改写**: `SetupContextForSelectedChannel` 写入 `ContextKeyRoutedModel` = 命中目标(`ResolveModelRouteUpstream` 为纯函数:路由配置×渠道,两种缓存模式通用);`InitChannelMeta` 用其覆盖 `UpstreamModelName`;渠道级 model_mapping 在改写结果之上继续生效;重试时按新渠道重新解析
- **计费/日志**: `relay/helper/price.go` `ModelPriceHelper`/`ModelPriceHelperPerCall` 按改写名计价(别名无需配倍率,零配置即按真实模型价格);计费快照在 `PrepareRequestBilling` 一次生成,跨渠道重试沿用首次选中渠道目标的价格;消费日志 `ModelName` 经 `RelayInfo.GetLogModelName` 记录——路由命中记别名(用户请求名),未路由记计费名,真实模型在 admin 可见的 `other.upstream_model_name`、生效计费名在 `billing_model_name`
- **模型列表**: `/v1/models` 注入当前分组下已生效的别名(`controller/model.go` `routedModelAliases`,豁免「未配倍率」过滤;令牌模型限制照常约束别名)
- **WebUI**: 系统设置 → 请求策略 → 「模型路由」(`web/src/features/system-settings/request-policies/model-routing/`),规则表+编辑弹窗+启停开关,保存走 `PUT /api/option/`(Root 权限);i18n 六语言已补
- **注意**: 别名勿与现有真实模型重名(重名时真实模型优先);别名不进渠道模型列表/能力表,纯运行时展开

## Fork 功能:Gemini Decisions API 透传(2026-12-09 新增)

把 Google Decisions API(决策模型 `gemini-decision-1`,yes/no、choice、score 校准概率打分,非生成式,2026-11-11 发布)暴露为网关原生端点 `POST /v1beta/decisions`。上游只认该专用端点,generateContent 形式的调用返回 404;上游 new-api 维护者明确"新厂商协议插件优先、暂不收原生 relay"(PR #7797 被关,decisions 插件无时间表),故在 fork 实现。

- **路由**: `router/relay-router.go` `/v1beta` 组新增 `POST /decisions`(与 generateContent 同中间件链:TokenAuth → ModelRequestRateLimit → Distribute → RequestDetailCapture,请求详情日志自动生效);`relay/constant/relay_mode.go` 新增 `RelayModeGeminiDecisions` + 路径映射;`controller/relay.go` 重试循环按 `RelayFormatGeminiDecisions` 分发
- **鉴权**: `middleware/auth.go` TokenAuth 的 gemini 风格取 key(`?key=` / `x-goog-api-key` header)路径列表扩展到 `/v1beta/decisions`,google-genai SDK 可直接指向网关;OpenAI 风格 `Authorization: Bearer` 照常
- **协议**: `relaykit/dto/gemini_decisions.go` — body 按 `{model, input, questions{}}` 原样透传(input/questions 存 RawMessage,不深解析);轻校验:model 必填、input 存在、questions 1–1000 条且 type ∈ noul/choice/score,题型深层语义(criteria 形状等)留给上游;`GetTokenCountMeta` 只抽 text/instructions/criteria 文本,media 走 FileMeta(base64 不进分词器)
- **转发**: `relay/gemini_decisions_handler.go` — 模型映射(`ModelMappedHelper`)→ requestplugin Outbound/Egress → 参数覆盖(覆盖后再校验)→ `adaptor.DoRequest`;`relay/channel/gemini/adaptor.go` `GetRequestURL` 按 RelayMode 返回 `{base}/v1beta/decisions`(端点 v1beta 专用、模型在 body 不在 path),渠道密钥经 `x-goog-api-key` 沿用
- **计费**: 响应 usage 字段为 `usage{total_input_tokens, total_output_tokens, total_cached_tokens, total_tokens}`(注意不是 generateContent 的 usageMetadata 命名)→ `dto.Usage{PromptTokens, CompletionTokens(恒 0), PromptTokensDetails.CachedTokens}`;内置价格 `setting/billing_setting/builtin_billing.go` `"gemini-decision-1": tier("base", p * 0.1)`(官方 $0.10/1M 输入;缓存读取不单列、留在 p 同价,输出恒 0 免费);usage 缺失/负数/超 int32/缓存超输入 → 502 并退款,渠道重试只结算一次;别名请求按 fork 语义以别名计价(需为别名配表达式或倍率)
- **业务拒绝**: 响应 `promptFeedback.blockReason` 置 `PerformanceBusinessRejection` + admin reject reason,与 generateContent 路径一致
- **测试**: `router/gemini_decisions_test.go` — 三种鉴权样式、模型映射 + 别名计价、重试单次结算、校验 400、缺 usage 502 退款、上游错误透传
- **限制**: 仅 `ChannelTypeGemini` 渠道(Vertex 未接,Decisions 在 Vertex 的可用性未验证);协议无流式;`RelayModeGeminiDecisions` 下 `GetRequestURL` 短路于版本判断之前,不受渠道 gemini 版本设置影响

### rc.52 发布后修复合入 + Decisions 功能并线(2026-12-09)

合并 `upstream/main`(rc.52 tag 04dfcbb7 之后 9 个发布后修复,无新 tag,基线保持 rc.52),同时并入 `feat/gemini-decisions`(Gemini Decisions API 透传,见上文功能章节)。两次合并均零手工冲突:

- 上游 9 修复:自定义页脚 HTML 走 HtmlContent 消毒(#8558)、Claude 流开始输出后不再换渠道重试(#8550)、Redis 限流取消返回 499(#8512)、gemini 流仅在专用终止块发 finish_reason(#8522)、/pg/ 路径规范化(#8534)、订阅用量结算封顶替代拒绝(#8523)、任务状态索引查未完成任务(#8529)、首个非空流输出记首响应时间(#8531)、VolcEngine 上游模型发现(#8306)
- 冲突面全部自动合并;fork 的 `relay/gemini_decisions_handler.go` 为新文件与上游无交集,`valid_request.go`/`relay_mode.go`/`relay_info.go`/`controller/relay.go` 的插入行上游未触及
- 验证:`go build ./...`、`cd relaykit && GOWORK=off go build ./...` 通过;`router`/`relay/...`/`middleware/...`/`setting/billing_setting`/`controller` 测试与 `relaykit` 全量测试通过(含上游新增 subscription_settle、stream_first_response 用例);`relay/channel` 整包中 `TestUpstreamGetBody_HTTP2RetryAfterGracefulGoAway_PassThrough` 在 Windows 本地时序性偶发失败(GOAWAY 重连断言,约 20-30% 轮次),合并前 rc52 树同样复现(同轮采样 33% vs 20%),系同族平台 flake(参见 rc.45→rc.47 记录的 `...CannotRetryWithoutGetBody`),CI(Linux)不受影响

### rc.52→v1.0.0 合并记录(2027-01-02)

合并 `upstream/main`(v1.0.0 正式版 tag 之后的 ed47b314,含 rc.53 + v1.0.0 共 141 提交、v1.0.0 后 6 个发布后修复;908 文件 +48335/−17182),冲突与处置:

- `model/channel_cache.go`:上游重写加权随机选择——缓存按优先级降序带(band)单次遍历定位重试档位,免 map/sort 分配。处置:fork `routeWeight` 钩子保留——排序快路径选中 band 后以 `sumWeight = bandWeight + Σ(routeWeight−GetWeight)` 差值重算总权重,未排序回退与最终选取循环均直接用 routeWeight,加总与选取口径一致;零权重平滑语义不变(路由权重只在 `target.Weight > 0` 时存储,只会抬高权重,无 `rand.Intn` 负值风险);上游新增导出的 `PickWeightedChannel`(plugin_read.go 调用,无别名上下文)保持上游原样(git 自动合并曾把 fork 的 routeWeight 调用错位带入该函数,已还原 `GetWeight`)
- `controller/model.go`:上游引入 `modelListPolicy`(token 模型限制 + 未设倍率容忍)。处置:fork 别名注入(`routedModelAliases`)保留在 models 构建后;别名计价并入 policy fallback——`priced = helper.HasModelBillingConfig(modelName) || routedAliasSet[modelName]`(`prices` 在别名注入前计算,别名必走 fallback),循环条件取上游 `policy.allows`;token 模型限制仍按 `policy.models[name]` 正常约束别名
- `relay/channel/gemini/adaptor.go`:上游 `GetRequestURL` 重构(新增 `common.EncodeModelPath` 路径合法编码 + `isEmbeddingRequest` 按解析后请求类型判断,取代 fork 的前缀串判断)。处置:取上游新版函数体,fork 的 Decisions 分支嫁接在编码之后、embedding 判断之前(embedding 分支与 imagen 分支的 `info.UpstreamModelName` 串接同步改用 `encodedModel`)
- `relay/common/relay_info.go`:双方同位各增函数,union 保留——fork `GenRelayInfoGeminiDecisions` + 上游 `IsNativeGeminiEmbedding`;fork 的 `ModelRouted`/`ContextKeyRoutedModel` 改写块不受影响
- `web/src/components/ui/combobox-input.tsx`:上游 `computeDropdownLayout`/`getFixedContainingBlock` 重写是 fork 弹窗内下拉定位修复的超集(transform 弹窗 containing block + 上下翻转 + maxHeight + 移动端 visualViewport),整取上游版本
- 6 个 `web/src/i18n/locales/*.json`:沿用三方 JSON union 脚本——上游权威(净增后每语言 7935 key,含删除 2 个 Electron 相关 key),fork 62 个 key 追加块保留,共有键零分歧,合并后每语言 7997 key;六语言 JSON 解析与 fork key 抽查通过
- 上游重点变更:v1.0.0 正式版(2026-12-31)、Electron 桌面端退役(#8916)、控制台圆角统一(#8930)、渠道卡片与优先级拖拽重做(#8931)、dashboard 用量趋势/排行/输入缓存率(#8922)、渠道「无输出失败不扣费」开关(默认关)、OpenAI custom tools 在 Chat Completions/Responses 双向互转(#8520)、任务/提供商插件只读 GET 路由(#8616)、`PLUGIN_CONCURRENCY`/`PLUGIN_MAX_PARKED`/`PLUGIN_IDLE_POOL_SIZE` 环境变量、holiday-cn 节假日计费表达式(pkg/billingexpr)、prompt cache 计费、pluginkit OIDC、gpt-6.3-astra 参数规则、happywan 视频模型、AstrLink 一键导入、Epay RSA 可跳过 create-response 校验(#8933);依赖面 x/net v0.55→v0.65、x/crypto v0.61、moego alpha.6 等
- 验证:`go build ./...`、`cd relaykit && GOWORK=off go build ./...`、`go vet` model/controller/relay 通过;`service`/`authz`/`model`/`billing_setting`/`model_route_setting`/`router`/`dto`/`middleware`/`relaykit` 全量测试通过;`relay/channel` 整包中 `TestUpstreamGetBody_HTTP2RetryAfterGracefulGoAway_PassThrough` 偶发 wsarecv 连接中断(采样 3 连挂→A/B 交替复测双侧全过→整包 3 轮 1 挂,与 rc.52 记录的同族 20-30% Windows 环境瞬时 flake 一致;测试文件、`api_request.go`、x/net 版本三方树完全相同,排除代码回归),CI(Linux)不受影响;`controller` 包 `TestAuditDatabaseMatrix`/`TestAdminUserRisk*`/`TestAdminUserVerificationPolicy`/`TestSecurityLoginCodeCompletesOnce` 等 Windows 上 TempDir 清理 unlinkat 失败(audit.db 句柄未释放,2026-12-09 已记录的同族问题),本轮 rc52 基线树与 upstream/main 裸树同日复现同样失败,断言本体全过,系上游测试套件在 Windows 的既有文件锁问题,CI(Linux)不受影响
- 审查修复(2027-01-02,commit `0a1c8025`):① `GetRequestURL` 的 Decisions 分支移到 `EncodeModelPath` 校验之前——Decisions 模型名在 body 不在 URL,极端 model_mapping 目标含非法路径字符时不应报 invalid upstream model name(恢复 fork 原语义);② 路由权重查询改用无锁内部变体 `getModelRouteChannelWeightLocked`——`GetRandomSatisfiedChannel` 已持 `channelSyncLock.RLock`,嵌套 RLock 在缓存重建写锁等待时会死锁(fork 既有隐患,本次顺手修复,公开 API 行为不变)。修复后 model/relay.channel.gemini/router(含 Decisions e2e)复测通过

## 构建与部署

- 推送 `custom/**` 分支或手动触发 `Build custom image` workflow
- 产物: `ghcr.io/anyuluo996/new-api:v1.0.0-gemini-embed-usage` + Release 附件镜像 tar.gz(docker load 兜底)
- wo4: `/root/new-api/docker-compose.yml` 的 image 字段指向上述镜像

## 升级到新上游版本时

1. 从新标签(如 `v1.0.0-rc.4x`)拉新分支
2. 确认 `NativeGeminiEmbeddingHandler` 是否仍丢弃 usageMetadata(若上游已修,该补丁可弃)
3. 重放 fork 提交(gemini 补丁 + workflow + 本文档),更新 workflow 中的 tag
4. fork 自有文件(`model/request_detail.go`、`middleware/body_capture*.go`、`controller/request_detail.go`、`model/model_route.go`、`setting/model_route_setting/`、`relay/gemini_decisions_handler.go`、`relaykit/dto/gemini_decisions.go`、`router/gemini_decisions_test.go`)与上游无交集,rebase 冲突面主要在 `router/*`、`model/option.go`、`model/main.go`、`model/channel_cache.go`、`model/ability.go`、`middleware/distributor.go`、`middleware/auth.go`、`relay/common/relay_info.go`、`relay/helper/price.go`、`relay/helper/valid_request.go`、`relay/constant/relay_mode.go`、`relay/channel/gemini/adaptor.go`、`controller/relay.go`、`controller/model.go`、`middleware/access_token_routes.go`、`service/system_task.go`、`setting/billing_setting/builtin_billing.go` 的少量插入行

### rc.44→rc.45 合并记录(2026-10-20)

合并 `upstream/main`(rc.45 + 4 个发布后修复),冲突与处置:

- `model/ability.go`:上游重写 `GetChannel`(选渠道逻辑内联回函数体,并新增 DeepSeek `@` 修饰符回退 `ratio_setting.RoutingMatchModelName`)。处置:保留上游回退逻辑,fork 抽取的 `selectChannelFromAbilities` helper 继续作为 GetChannel 尾部与 `GetChannelForRoute` 的共用选择器(语义与上游内联版等价)
- `relay/channel/api_request.go`:双方各自改了 constant 包导入别名(fork `rootconstant` / 上游 `appconstant`),统一用上游 `appconstant`,fork 的 `ContextKeyUpstreamLatencyMs` 打点两处引用随之改名
- 6 个 `web/src/i18n/locales/*.json`:双方在同一字母序位置各插入一个 key,union 双保留
- `model/ability.go` 的 `GetChannelForRoute`(缓存关闭路径)未加 @ 修饰符回退:路由目标是真实模型名,别名场景不适用,暂不处理

### rc.45→rc.47 合并记录(2026-10-26)

合并 `upstream/main`(rc.47 + 6 个发布后修复,34003e9c2,共 44 个提交),冲突与处置:

- `relay/channel/api_request.go`:上游把 Header Override 重构为 `ApplyHeaderOverride(info, c, req)` 并移入 `DoApiRequest`/`DoFormRequest` 内部(`SetupRequestHeader` 之后调用),fork 残留的 `applyHeaderOverrideToRequest(req, headerOverride)` 直调删除;fork 的 `upstreamStart := time.Now()` 耗时打点保留(两处)
- 6 个 `web/src/i18n/locales/*.json`:同字母序位置双方各插 key,union 双保留(合并后 key 数 = fork ∪ upstream,已校验)
- `model/ability.go`、`relay/helper/price.go`、`relay/common/relay_info.go`、`middleware/distributor.go` 等其余冲突面自动合并,无手工处置
- 上游重点变更:Go 1.26.10(CVE-2026-111943)、scoped access tokens 替换 dashboard access token、admin 用户管理 step-up 验证、prompt cache 计费修正(#7965/#7909/#8010)、Claude 流式保活与 Responses 断连误报修复、新增 `tokenkit` 子模块(Dockerfile 构建需 checkout)
- 验证:`go build ./...`、`cd relaykit && GOWORK=off go build ./...`、`go vet` relay/channel+middleware+model 通过;fork 功能测试(body_capture/request_detail/model_route)通过;`relay/channel` 整包测试中 `TestUpstreamGetBody_HTTP2CannotRetryWithoutGetBody` 在 Windows 本地偶发失败(wsarecv 连接复位),合并前 rc45 分支同样复现,系平台 flake 与合并无关,CI(Linux)不受影响

### rc.47→rc.48 合并记录(2026-11-05)

合并 `upstream/main`(与 rc.48 tag 同点 706144769,无发布后修复,含 #8182/#8200 等),冲突与处置:

- `middleware/distributor.go`:上游把 `pinnedEndpointCandidateForChannel` 返回值从 candidate 结构改为 index,并重写 pinned endpoint 块体(新增 previousPlugin/selected/generation 与 PinnedRoute 分支)。处置:保留 fork 的 `ContextKeyRoutedModel` 路由改写两行,块体整体取上游新版
- `relay/channel/gemini/relay-gemini-native.go`:上游 #8182 重写 `NativeGeminiEmbeddingHandler`(双路径 usageMetadata 优先 + `buildUsageFromGeminiMetadata`),fork 的 gjson 后处理补丁语义被完全覆盖,直接取上游版本,补丁弃用
- 其余冲突面(`common/constants.go`、`router/*`、`relay/common/relay_info.go`、6 个 i18n locales)自动合并无手工处置;`model/ability.go`、`model/channel_cache.go`、`relay/channel/api_request.go` 上游自 merge-base(34003e9c2)起未改动,fork 侧无冲突
- 上游重点变更:Redis 用户/令牌/会话缓存签名(#8200,多节点需整体升级,单机无影响,旧缓存自动回读 DB)、gemini embedding usageMetadata 计费(#8182)、`cache_creation_input_tokens` 计费修复(#7909)、任务模型"价格待处理"提醒、请求改写仅动需改字段(字段顺序/数字保持原样)、任务插件厂商原生路径接入(#8117,Kling/Vidu/MiniMax/方舟带 callback_url 的请求会被拒)、Vertex v1beta1 开关、Azure Responses WebSocket、gemini-4-argon 思考强度、DOMPurify 3.4.17 / go-jose 4.1.6 升级
- 验证:`go build ./...`、`cd relaykit && GOWORK=off go build ./...`、`go vet` relay/channel+middleware+model 通过;fork 功能测试(request_detail capture 5 项/model_route/model_route_setting)与 `relay/channel/gemini`、`relaykit/dto` 测试通过;上游新测试 `TestAccessAndPanicLogsFollowLogRotation`(#8098 日志轮转)在 Windows 本地失败,纯 upstream/main worktree 同样复现,系上游/平台问题与合并无关,CI(Linux)不受影响

### rc.48→rc.51 合并记录(2026-11-13)

合并 `upstream/main`(与 rc.51 tag 同点 c9c6da27,无发布后修复,rc.49/rc.50/rc.51 共 30 个提交),冲突与处置:

- `relay/channel/api_request.go`:上游 #8271 引入 `RequestSigner` 接口,`DoApiRequest`/`DoFormRequest` 在 `doRequest` 前新增 `signUpstreamRequest(...)` 调用。处置:union 保留——上游签名调用在前,fork 的 `upstreamStart := time.Now()` 耗时打点紧随其后(两处同型)
- `relay/common/relay_info.go` `InitChannelMeta`:上游新增 `providerPlugin` 判定(task plugin 渠道强制 `APITypeProviderPlugin`),fork 的 `ContextKeyRoutedModel` 路由改写 `upstreamModelName` 块保留,两者并存,后续引用(`ChannelMeta.UpstreamModelName` 与 pass-through 判定)均不受影响
- `web/src/features/system-settings/request-policies/section-registry.tsx`:上游 #8271 重构请求策略页,把 Request checks 区块迁出该注册表(迁至安全设置),fork 的 model-routing 区块与 `ModelRoutingSection` 导入保留,`RequestChecksSection` 导入随上游删除
- 6 个 `web/src/i18n/locales/*.json`:同字母序位置双方各插 key,union 双保留;三方语义校验通过——fork 新增 key 全保留、上游新增 key 全保留、上游删除的 70 个插件市场旧文案 key(#8271 重构换文案)正确应用删除且 fork 代码零引用;上游删 key 致 union 后出现"fork 末尾无逗号 key 拼接上游首 key"缺逗号,已按 JSON 相邻 key 规则补齐
- 上游重点变更:任务插件体系大重构(#8271 provider/request 插件 + 社区插件市场)、MoeForge moejs/moego 升级与请求体按需流式读取(#8311)、moego v0.1.0-alpha.3 修复无 AVX x86-64 SIGILL 崩溃(#8322)、Redis 用户/令牌缓存跨槽修复(#8218)、Vertex SA token 缓存至过期、多 key 渠道恢复与手动禁用保持、DeepSeek Responses reasoning 补全/developer role 映射(#8162/#8287)、高级自定义渠道 DeepSeek 搜索抓取路径(#8250)、`HOST` env 监听地址(#8269)、易支付 RSA 签名(#8291)、gpt-image-2.6 复杂度转发(#8208)、`SQLITE_PATH` 纯路径修复
- 验证:`go build ./...`、`cd relaykit && GOWORK=off go build ./...`、`go vet` relay/channel+middleware+model 通过;fork 功能测试(request_detail capture/model_route/model_route_setting)与 `relay/channel/gemini`、`relaykit/dto` 测试通过

### rc.51→rc.52 合并记录(2026-11-29)

合并 `upstream/main`(与 rc.52 tag 同点 04dfcbb7,无发布后修复,rc.52 共 50 个提交),冲突与处置:

- 仅 6 个 `web/src/i18n/locales/*.json` 冲突,首次改用三方 JSON union 脚本解决:以上游版本为基(顺序/取值/删除全部随上游),按 merge-base 差集补回 fork 新增的 62 个 key(请求详情 + 模型路由文案);上游净增 68(7751→7819,含删除),合并后 7881;六语言 JSON 解析与 fork key 抽查通过
- 其余冲突面(`model/ability.go`、`middleware/distributor.go`、`relay/common/relay_info.go`、`relay/channel/api_request.go`、`model/option.go`、`router/api-router.go`、`middleware/access_token_routes.go`、`controller/model.go`)本次上游改动未触及 fork 插入行,全部自动合并,无手工处置
- 上游重点变更:私有安全修复(2026-11-27 Merge commit from fork)、已删用户 API key 返回 401(#8381)、匿名请求公开分组接口跳过用户分组查询(#8461)、Epay RSA 回调校验 partner ID(#8422)、请求触发错误不再自动禁用渠道(#8345)、Gemini usageMetadata 回报 cached tokens(#8333)、`thinking_tokens` 映射 reasoning_tokens(#8431)、Gemini audio inlineData 按长度计费(#8193)、插件 API v1 拆分独立模块 pluginkit(#8475)、Responses → Anthropic Messages 路由转换(#8465)、提供商插件路由按渠道开关(#8482)、全组缺模型返回 404(#8480,与模型路由语义交互——别名在缓存构建期注入 `group2model2channels`,命中前不会走到该分支,合并后已跑 model_route 测试)、MiniMax-H3-Max(#8453)、kling-4.0 横竖幅(#8348)
- 验证:`go build ./...`、`cd relaykit && GOWORK=off go build ./...`、`go vet` relay/channel+middleware+model 通过;fork 功能测试(request_detail capture/model_route/model_route_setting)与 `relay/channel/gemini`、`relaykit/dto` 测试通过
