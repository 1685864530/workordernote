# AGENTS.md

本仓库是「工作序记 / WorkOrderNote」应用本体（Go 后端 + Vue 3 前端 + Docker 部署 + 浏览器回归套件）。日常文档见 `README.md`，回归约定见 `browser-harness/README.md`。

## 目录与入口

- `server/`：Go 1.26 模块 `smallgo/server`，入口 `server/main.go` → `server/server/server.go`。
  - 业务模块（`reminder`、`timetable`、`carlog`、`assistant`、`backup` 等）在各自 `init()` 里用 `apps.Register` 注册路由、用 `database.RegisterModels` 注册 GORM 模型、向 `database.Upgrades` 追加迁移。
  - **不要随意新增跨包依赖**：`reminder` 的测试会 import 根 `server` 包，所以 `security` / `assistant` 对 `reminder` 的依赖都是在 `server/main.go` 里注入回调的，直接 import 会成环。
  - 所有日历/逾期/统计口径使用 `Asia/Shanghai`；`main.go` 刻意 import `time/tzdata`，不要删。
- `web/`：Vue 3 + TypeScript + Vite + Tailwind。路由在 `web/src/router/index.ts`（后台统一 `/admin/*`），接口封装在 `web/src/api/`，状态在 `web/src/stores/`。
- `browser-harness/`：Puppeteer 浏览器回归套件，套件清单以 `run-all.sh` 的 `SUITES` 为准。
- 生成/忽略目录：`web/dist/`、`server/static/dist/`、`build/`、`release/`、`pkg/`、`tmp/`、`web/node_modules/`。只改源码，不要手改构建产物。

## 常用命令

```bash
# 构建前端(vue-tsc 类型检查 + vite build，复制到 server/static/dist)和后端(build/reminder)，然后在 8906 启动
make dev

make build            # 仅构建两端
make build-frontend   # 构建前端并同步到 server/static/dist
make build-backend    # 仅构建 Go 后端

# Go 测试（需要 Go 1.26 + CGO + gcc/mattn sqlite3）
cd server && go test ./...
cd server && go test ./reminder -run TestName -v

# 前端开发服务器（3000，/api 与 /uploads 代理到 8906；需后端已启动）
cd web && npm run dev
```

- `web` 没有独立的 lint/单测脚本，`npm run build` 会先跑 `vue-tsc`。
- `.env` 仅用于本地开发：启动时从仓库根 `.env` 或 `server/.env` 读取，不提交真实密钥。
- 浏览器回归：

```bash
cd browser-harness && npm install
APP_URL=http://127.0.0.1:8908 node verify-xxx.js       # 跑单个套件
APP_URL=http://127.0.0.1:8908 bash run-all.sh         # 全量回归（默认打沙箱 8908）
```

  - 套件会真实写入数据、修改偏好/后台配置并尽量在 `finally` 里还原；**只对沙箱/临时容器跑，不要默认指向生产**。跑全量前清理残留「自检」数据（`clean-self-test.sh` 会做）。
  - 临时实例从生产库拷贝时，必须先删掉 `system_configs` 里的 `sync_*`（尤其 `sync_peer_url`、`sync_direction`），否则自检数据会同步进生产。
  - 浏览器默认连本机 `fygo-browser` 的 CDP `127.0.0.1:16003`（容器里跑需 `--network host`）；只在宿主机运行，禁止调用 `browser.close()`，只开关自己的标签页。脚本要避开的 ASI、`page.$`、导航超时、选择器、中文 profile 路径等坑都记在 `browser-harness/README.md`，改套件前先读。
  - 公开登录接口默认限流 20 次/分钟/IP；连续跑套件失败先怀疑限流而非功能回归。

## 后端约定

- API 统一返回 `{code, message, data}`（`server/response`）；分页列表用 `response.SuccessPage` → `{items,total,page,pageSize}`。
- 已锁定的错误码契约（`server/server/server_test.go` 有测试）：用户名已存在 = HTTP 409 + code `1001`；凭证错误 = `1002`；注册关闭 = HTTP 403 + code `1003`。不要靠匹配错误文案判定业务错误。
- 飞牛集成：只有 `-fnos-app` 模式才信任网关注入的 `X-Trim-*` 身份头并监听网关 socket；直连端口模式保持普通 JWT 认证。
- 双机同步：新增可同步模型必须有 `sync_uid` 字段与 `BeforeCreate` 钩子（并考虑 `BackfillSyncUIDs`），否则对端会整批跳过该记录；删除走墓碑，完成历史表只增不删。同步配置存于 `system_configs` 的 `sync_*`。
- 个人偏好类功能开关（如 `credit_card_enabled` / `notebook_enabled` / `ceremony_enabled`）有约 2 秒进程内缓存，新增/修改时通过 `sysconfig.RegisterChangeHook` 失效缓存，否则保存后仍按旧值过滤。参考 `server/reminder/register.go`。
- 后端数组/对象返回遵循现有 handler 风格；修改提醒/卡片/同步行为时先看对应 `*_test.go`，它们是行为契约。

## 前端约定

- 飞牛网关前缀构建：`VITE_BASE_PATH` 写入 Vite `base`；应用中心包使用 `/app/com-cyberzero-workordernote-main/`，本地包使用 `/app/workordernote/`。后端启动时会把 `index.html` 中的 `__FNOS_GATEWAY_FLAG__` 替换为真实布尔值，别改坏这个字符串字面量占位。
- **网关域上不要发送应用自己的 `Authorization: Bearer <jwt>`**：飞牛网关会把它当成自己的会话 token 并返回纯文本 `invalid token`。用 `web/src/utils/gateway.ts` 的 `onFnOSGatewayOrigin()` 判断；网关域登录态由服务端按 `X-Trim-*` 解析（`web/src/api/request.ts` 已处理）。
- 所有 localStorage/sessionStorage 键必须走 `web/src/utils/storage-keys.ts` 的 `SK`（带 `reminders.` 前缀）；网关域与其它飞牛应用共享存储，裸键会互相覆盖。
- 手机端（`max-width: 640px` / `matchMedia`）没有日历视图：路由守卫会把 `/admin/calendar` 送回 `/admin`，改动日历/打印/侧栏时注意窄屏分支。
- 主题切换统一调用 `web/src/stores/theme.ts` 的 `toggle()`（深色 → 浅色 → 跟随系统 → 深色），不要在各组件里另写循环。
- 大量 E2E 依赖 `data-*` 属性与固定文案/无障碍标签；改 UI 时同步检查 `browser-harness/verify-*.js`，不要随意删改测试依赖的 data 属性。

## 数据库升级与版本发布

- 软件版本在根目录 `VERSION`；发版时同步更新 `web/src/data/release-notes.ts`（当前只保留当前版本条目）。
- 日常开发**不要自行 bump `VERSION`**，等明确要求发版时再更新版本号与发布信息。
- 数据库迁移用 `database.Upgrades`（`server/reminder/register.go` 等处追加）：
  - **只增不改**：不要修改或删除已发布条目的 `Version`/逻辑；`Version` 是执行记录的唯一依据，已执行过不会重跑。
  - `Version` 高于当前程序版本 `VERSION` 的升级会被跳过；若库里已执行版本高于二进制版本，服务会拒绝启动。新迁移版本号不得大于当前发版版本。
  - 上游继承的 `0.1.2` / `0.3.0` / `0.3.2` 由 `database.inheritedUpstreamUpgrades` 豁免版本比较，保留原编号。
  - 只增列/建表由 `database.RegisterModels` + AutoMigrate 处理，数据搬迁才写 Upgrade。

## 打包与发行

- 发行目录 `release/<VERSION>/` 必备内容：各平台二进制包 `workordernote-<VERSION>-{linux,darwin}-{amd64,arm64}.tar.gz`、`workordernote-<VERSION>-windows-amd64.zip`（包内含 `reminder` 二进制 + `static/dist` + `LICENSE`/`NOTICE`）；`scripts/build-all.sh` 会按需附带截图与 `CHANGELOG.md`（两者当前已从仓库移除，脚本会自动跳过）。
- Docker：公开镜像 `ghcr.io/magicindex/workordernote:<VERSION>` 与 `:latest`；内网环境用 `Dockerfile.custom`，构建参数传 `VERSION` / `BUILD_TIME` / `GIT_COMMIT`。运行镜像必须带 `tzdata`（或由 `time/tzdata` 兜底），且容器 `user` 必须与数据目录属主一致，否则 SQLite 会静默写失败。
- 根 `docker-compose.yml` 的镜像 tag 随版本更新，部署端口 8906；数据卷 `/app/data`。

## 参考文档

- `README.md`：功能与 Docker Compose 部署。
- `browser-harness/README.md`：浏览器环境、登录注入方式、已知坑与各套件覆盖范围。
