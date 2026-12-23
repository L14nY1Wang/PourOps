<p align="left">
  <img src="web/static/brand/pourops.svg" width="56" height="56" alt="PourOps Logo">
</p>

# PourOps

**PourOps** 是面向精酿酒吧与小酒馆的开源单店经营系统：后端基于 Go（`module pourops`）+ PostgreSQL 模块化单体构建，前台内置零构建的后台管理端、POS 点餐收银端与电视酒单数字大屏，单二进制直接内嵌全部 25 套页面模板、静态资源与数据库迁移脚本。

---

## 核心能力

- **酒单 · 桶装与盈亏测算（`/admin/beers`、`/admin/kegs`）**：进货入库、按号位开桶上架、下架不挪位自动标为售罄；结桶损耗与超打冲回记入只追加成本调整台账（`keg_cost_adjustments`）；支持按桶进价、容量与可配置**默认可售比例**（默认 `80%`，预留打酒损耗）及**目标毛利率**（默认 `50%`）自动计算回本线与单杯推荐价，并在入库/编辑/单桶页提供实时交互式试算滑块。
- **历史酒单管理与本地酒标存储（`/admin/catalog`、`/admin/settings`）**：进货与编辑自动按「厂牌 + 酒名」去重沉淀历史资料并支持多源搜索自动填充；支持历史酒单后台检索、按分类筛选、删除冗余记录及一键清理磁盘孤儿酒标；上传或外链抓取的酒标统一保存为本地唯一文件名图片（`/posters/{name}`），异步本地化完成后自动推送大屏刷新；支持导出含本地酒标的 `.zip` 完整备份包或纯文本 `JSON` / `CSV` 备份文件。
- **会员储值、月卡与优惠畅饮（`/admin/members`、`/admin/passes`、`/admin/discounts`）**：支持会员储值本金与赠金分账、消费攒积分与积分抵现、31 天月卡（免单杯数卡 / 包月折扣卡 / 免杯+折扣混合卡，核销时按单杯分摊额确认营收，支持退卡与到期余值结转）、单人畅饮活动，以及打折 / 立减 / 抹零 / 免单预设折扣规则。
- **POS 点餐、拆单结账与收款冲正退款（`/pos/`）**：支持固定吧台/小桌与临时台位管理、多杯型（`150 / 330 / 500ml`）子行独立增减、会员快捷建档与绑定、月卡/畅饮/折扣核销与勾选拆单；结账在单事务内串行锁单并落库 `keg_pours` / `retail_sales` / `payments`，库存不足整单回滚；订单详情页支持对单笔已付收款发起**退款冲正**（`POST /admin/records/payment/{id}/refund`），单事务写 `payment_refunds`、作废关联出酒与零售扣减、退回会员储值与积分并恢复月卡杯数。
- **经营概览、数据分析（含活动营收统计）与只读审计流水（`/admin/`、`/admin/analytics`、`/admin/records`）**：统一按营业日（北京时间 `07:00`–次日 `07:00`）统计营收/毛利趋势、100% 容量摊销与结桶损耗口径、POS 分时段实收、零售低库存预警、客户群口味画像以及**活动营收专项统计**（月卡方案按杯折算/到期余值/递延负债、畅饮活动真实出酒盈亏、折扣规则净毛利、储值本金与赠金消耗）；销售订单与营运流水基于 PostgreSQL `RepeatableRead + ReadOnly` 单快照审计聚合。
- **账号权限、两步验证与安全基线（`/admin/users`、`/account/security`）**：BOSS / 店长 / 店员三角色隔离；支持 TOTP 两步验证（AES-GCM 密钥加密 + 一次性恢复码 + 阶梯试错锁定 + `auth_version` 全端会话失效）；启动期强校验 `SESSION_SECRET >= 32` 字节与 `TWO_FACTOR_KEY` Fail-Fast；全局下发 `X-Frame-Options`、`X-Content-Type-Options`、`Referrer-Policy` 与 HTTPS HSTS 安全响应头，配合跨站写请求防护、请求体限流与一次性 `bar_flash` Cookie。
- **电视酒单大屏（`/screen/`）**：适配 1920×1080 与竖屏的固定网格大屏，通过 `/api/screen/events` SSE 毫秒级同步上下架、售罄、门店品牌/分类变更与酒标本地化更新，断连自动退回 60s 轮询与内置 `playlist.json` 兜底展示。
- **门店设置与异步 Webhook（`/admin/settings`）**：BOSS 可在线调整门店品牌名、默认可售比例/目标毛利率、固定台位数量、酒款分类、Webhook 地址/密钥与订阅事件；在数据库事务 `Commit` 成功后异步发送带 HMAC-SHA256 `X-Bar-Signature` 与带时间戳防重放的 `X-Bar-Signature-V2` 双签名头通知，内置 SSRF 防护与失败熔断重试。

---

## 架构与目录结构

项目遵循标准 Go 工程布局，采用**薄入口 + 严格单向依赖 DAG 分包**的模块化单体设计（9 个领域服务 + 基础设施 + 仅测试隔离夹具，生产二进制不引入 `testing` 依赖）：

```text
├── cmd/pourops/
│   └── main.go                     # CLI 入口：env 校验、DB 迁移、BOSS 初始化、2FA 启动期 Fail-Fast 与优雅关停
├── internal/
│   ├── app/                        # 应用组合根：静态资源清单、25 套模板渲染器、9 个领域服务装配与安全中间件链
│   ├── platform/                   # 基础设施（零 testing 依赖）：迁移锁与校验和、表单校验、Flash Cookie、营运台账、安全头/CSRF/限流/SSRF
│   ├── testutil/                   # 测试专用 Postgres 隔离 schema 夹具（NewTestPool / MigrateOneForTest）
│   ├── event/                      # 进程内异步事件总线（EventBus）与 HMAC-SHA256 V1/V2 Webhook 分发器
│   ├── ui/                         # 布局 ViewModel（Layout/Page）、角色守卫、{{asset}} 指纹与 25 套模板渲染器
│   ├── settings/                   # 门店系统参数缓存（SettingsStore）与 BOSS 设置页面
│   ├── auth/                       # 会话签名、权限守卫、账号管理、TOTP 2FA、恢复码与启动期 Fail-Fast 校验
│   ├── catalog/                    # 酒款主档、/admin/catalog 历史酒单管理、本地酒标存储（PosterStore）与 ZIP/JSON/CSV Codec
│   ├── lookup/                     # 多源酒款检索聚合（Provider 接口与本地/远端检索实现）
│   ├── screen/                     # 电视大屏接口（/screen/、/screen/playlist.json、/api/screen/playlist、SSE Hub）
│   ├── inventory/                  # 酒桶进销存、开/结桶状态机与成本调整台账、可配置盈亏测算与零售 SKU 管理
│   ├── loyalty/                    # 会员档案、储值本金/赠金与积分、31 天月卡、折扣与单人畅饮规则及纯算价管线
│   ├── pos/                        # POS 台位、加减单品、拆单结账、收款冲正退款与 PaymentGateway / ReceiptPrinter 扩展点
│   └── report/                     # 经营概览、销售趋势、客户群画像、活动营收统计、POS 分时段实收与只读审计流水
├── migrations/                     # 0001–0018 PostgreSQL 结构迁移（go:embed，启动自动执行并校验 SHA-256）
└── web/
    ├── embed.go                    # 统一导出 TemplatesFS 与 StaticFS
    ├── templates/                  # Go html/template 页面（layouts/、admin/、pos/、screen/，共 25 套）
    ├── static/                     # 静态资源（brand/、css/、js/、screen/playlist.json、vendor/）
    └── tests/                      # 零依赖 Node 前端回归脚本（5 套）
```

### 编译期扩展点与事件机制

- **`catalog.Codec` / `CodecRegistry`**：注册历史酒单导入导出格式（支持带本地酒标图片的 `.zip` 压缩包以及纯文本 `JSON` / `CSV` 导出）。
- **`lookup.Provider` / `Service`**：扩展酒款检索数据源，支持按序聚合与单源故障降级。
- **`pos.PaymentGateway` & `pos.ReceiptPrinter`**：替换或扩展 POS 收款渠道确认与热敏小票打印（默认 `ManualGateway` / `NoopPrinter`）。
- **`event.EventBus` & `WebhookDispatcher`**：支持 `screen.changed`、`beer.purchased`、`beer.tapped`、`keg.finished`、`order.paid`、`retail.low_stock`、`member.recharged`、`pass.purchased`、`pass.redeemed`、`webhook.test` 领域事件（均在数据库事务 `Commit` 成功后发布）；Webhook 出站同时附带 `X-Bar-Signature` 与含时间戳防重放的 `X-Bar-Signature-V2`（`t=<unix>,v2=<hmac>`）签名头。

---

## 快速部署

### 1. 环境准备与本地快速启动

前置依赖：**Go 1.24+** 与 **PostgreSQL**（推荐 14–17）。

```bash
# 获取源码并构建单二进制文件
git clone https://github.com/L14nY1Wang/PourOps.git
cd PourOps
go build -o pourops ./cmd/pourops

# 创建空数据库（名称需与 DATABASE_URL 一致）
createdb bar

# 首次启动（users 表为空时必须提供 ≥6 位的 BOSS_PASSWORD）
BOSS_PASSWORD='请更换为至少六位密码' \
DATABASE_URL='postgres://localhost:5432/bar?sslmode=disable' \
ADDR='127.0.0.1:8080' \
./pourops
```

启动完成后即可访问：

- 运营后台登录：`http://127.0.0.1:8080/admin/login`
- 吧台 POS 点餐：`http://127.0.0.1:8080/pos/`
- 电视酒单大屏：`http://127.0.0.1:8080/screen/`

### 2. 环境变量说明

所有环境变量均支持按需覆盖，空串按未设置处理：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `DATABASE_URL` | `postgres://localhost:5432/bar?sslmode=disable` | PostgreSQL 连接串 |
| `ADDR` | `:8080` | HTTP 监听地址 |
| `BRAND` | `PourOps` | 默认门店名称（首次后可在 `/admin/settings` 持久化修改） |
| `POSTER_DIR` | `posters` | 本地酒标图片持久化目录（生产部署建议放在可写持久卷或随二进制目录同级） |
| `BOSS_PASSWORD` | 无 | 仅在 `users` 表为空时初始化 `boss` 账号，要求 ≥6 位，不写入日志 |
| `SESSION_SECRET` | 进程随机 | 会话与 2FA 挑战签名密钥；显式设置时强校验长度 **≥ 32 字节**（不足拒绝启动）；不设则每次重启后现有会话失效 |
| `TWO_FACTOR_KEY` | 无 | 32 字节十六进制密钥（`openssl rand -hex 32`），用于加密 TOTP 密钥；启动期执行 Fail-Fast 校验（格式非法或已有账号启用 2FA 却缺失直接拒绝启动） |
| `TRUST_PROXY` | `false` | 设为 `1`/`true`/`yes` 时信任反向代理 `X-Forwarded-Proto`（取最右侧值）用于判定 HTTPS、Secure Cookie 与 HSTS |
| `COOKIE_SECURE` | `false` | 设为 `1`/`true`/`yes` 时强制所有会话/Flash/2FA Cookie 带 `Secure` 标记并下发 HSTS |
| `WEBHOOK_ALLOW_PRIVATE` | `false` | 设为 `1`/`true`/`yes` 时允许 Webhook 访问私网/回环地址（云元数据与链路本地地址仍无条件拦截） |
| `JIUHE_API_BASE` | `https://mall.jiuhehe.com/api` | 远端酒款检索 API 地址（置空可禁用远端检索） |
| `TEST_DATABASE_URL` | 无 | 集成测试专用数据库 DSN；未设时自动跳过数据库集成用例 |

### 3. 单二进制生产部署

`./pourops` 已通过 `go:embed` 将全部 25 套模板、静态资源、字体图标与 `0001–0018` 数据库迁移脚本打包进单个可执行文件，**不依赖仓库源码或额外目录**：

1. 将编译产物 `./pourops` 复制到目标主机任意目录（如 `/opt/pourops/pourops`），支持跨平台交叉编译（如 `GOOS=linux GOARCH=amd64 go build -o pourops ./cmd/pourops`）。
2. 在目标主机准备独立的环境变量文件（务必固定 ≥32 字节的 `SESSION_SECRET` 与 64 位十六进制 `TWO_FACTOR_KEY`；在 HTTPS 反向代理后建议设置 `TRUST_PROXY=1` 与 `COOKIE_SECURE=1`；首次初始化完成后可移除 `BOSS_PASSWORD`），由 `systemd` 或进程守护器托管运行（默认监听 `127.0.0.1:8080` 供反向代理接入）。
3. 建议使用 Nginx / Caddy 等反向代理提供 HTTPS 与 `/api/screen/events` SSE 长连接转发（注意关闭 SSE 路径响应缓冲）。
4. 升级时只需替换新二进制并重启进程；服务启动时会自动获取 PostgreSQL advisory lock 并按序执行尚未运行的数据库迁移（带 SHA-256 校验和防篡改检查）。

---

## 测试与回归验证

```bash
# Go 纯单元测试（无 TEST_DATABASE_URL 时自动跳过数据库集成用例）
go test ./...

# Go 全量集成与并发测试（请使用独立测试库，每个测试会自动创建并清理隔离 schema）
createdb bar_review_test
TEST_DATABASE_URL='postgres://localhost:5432/bar_review_test?sslmode=disable' go test -race -count=1 ./...

# 前端 JS 与电视大屏回归（零依赖原生 Node，共 5 套）
node web/tests/screen_test.mjs
node web/tests/keg_pricing_test.mjs
node web/tests/beer_lookup_test.mjs
node web/tests/pos_loyalty_test.mjs
node web/tests/pos_admin_test.mjs
```
