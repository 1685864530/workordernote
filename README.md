# 工作序记 · WorkOrderNote

任务、记事与日历一体的提醒应用。支持清单管理、定时提醒、记事归档、月历/周历总览，以及站内消息、电子邮件、飞书机器人、QQ 机器人通知。

- 源码：<https://github.com/magicindex/workordernote>
- 镜像：`ghcr.io/magicindex/workordernote`
- 当前版本：`0.55.0`

> 本项目基于开源项目 [TechFunWay/reminders](https://github.com/TechFunWay/reminders)（MIT 许可）衍生开发，原项目著作权与出处均予保留。

## 功能

- **任务 / 记事**：任务确认完成，记事只归档不发通知；待办卡片显示创建到结束时间。
- **清单与提醒**：多清单、优先级、重复提醒（含农历）、逾期提醒、垃圾箱恢复。
- **视图**：列表、全屏日历（公历/农历/节气/节日）、周视图、首页看板、倒计时卡片。
- **课程表**：按周排课，自动沿用上一周课程，支持课程/课外活动、打印与多账号共享。
- **养车录**：保养、维修、改装、审车、保险等记录与花费统计，按账号隔离并支持双机同步。
- **随手记事本**：随手记录、按时间倒序归档、搜索。
- **仪式感卡片**：生日、纪念日、节日、考试倒计时，公历/农历双行显示与卡面自动适配。
- **信用卡账单**：多卡管理、账单日/还款日/额度/本期金额、刷卡与还款记录、账单打印。
- **通知渠道**：站内消息、电子邮件、飞书机器人、QQ 机器人，支持免打扰；邮件同时用于找回密码。
- **AI 小秘**：接入多家模型服务商，按工作数据回答问题并给出来源引用；未接模型时可生成数据草稿。
- **数据与同步**：本机/WebDAV 每日自动备份、导入导出、双机同步、手机只读 ICS 订阅与 `.ics` 导入。
- **多端**：桌面与手机自适应，支持 PWA 安装与打印。

## Docker Compose 快速开始

```bash
docker pull ghcr.io/magicindex/workordernote:0.55.0
mkdir -p ~/workordernote && cd ~/workordernote
curl -fsSLO https://raw.githubusercontent.com/magicindex/workordernote/main/docker-compose.yml
docker compose up -d
```

启动后访问 `http://<主机>:8906`，首次打开按页面提示注册管理员账号。

仓库根目录的 `docker-compose.yml`：

```yaml
services:
  workordernote:
    image: ghcr.io/magicindex/workordernote:0.55.0
    container_name: workordernote
    # 数据目录属主是 1000:1001 时必须对齐，否则容器写不进 SQLite 且不报错
    user: "1000:1001"
    ports:
      - "8906:8906"
    volumes:
      - workordernote-data:/app/data
      - /etc/localtime:/etc/localtime:ro
    environment:
      - ENV=release
      - DATA_DIR=/app/data
      - TZ=Asia/Shanghai
    command: ["-data-dir", "/app/data", "-web-dir", "./static/dist", "-log-console"]
    restart: unless-stopped
    labels:
      com.centurylinklabs.watchtower.enable: "false"

volumes:
  workordernote-data:
```

常用操作：

```bash
docker compose logs -f        # 查看日志
docker compose ps             # 查看状态
docker compose down           # 停止并删除容器，保留数据卷
docker compose pull && docker compose up -d   # 升级镜像后重建
```

注意：

- 数据默认存命名卷 `workordernote-data`；如需改用本机目录，把卷替换为 `./data:/app/data`，并确保 `user` 与目录属主一致，否则 SQLite 写入会静默失败。
- 宿主端口 8906 被占用时修改端口映射左侧端口。
- 若本机运行 watchtower，保留 `com.centurylinklabs.watchtower.enable: "false"` 避免镜像被覆盖。

## 本地开发

```bash
# 构建前端与后端，并在 8906 启动（数据目录 ./data）
make dev

# 仅构建
make build

# Go 测试（需要 Go 1.26 + CGO）
cd server && go test ./...
```

前端在 `web/`，后端在 `server/`。前端构建会执行 `vue-tsc && vite build`，并输出到 `server/static/dist/` 供后端托管。

## 版本与许可

- 软件版本在根目录 `VERSION`；发版时同步更新 `web/src/data/release-notes.ts` 最前一条。
- 数据库结构由 `database.RegisterModels`（AutoMigrate）与 `database.Upgrades`（只增不改的版本化迁移）维护。
- 本衍生作品遵循上游 MIT 许可，见 [LICENSE](LICENSE) 与 [NOTICE](NOTICE)。
