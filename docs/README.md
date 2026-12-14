# 文档导航

| 需要做什么 | 从这里开始 |
| --- | --- |
| 获取发行包、迁移旧站、设置 CDN、恢复备份 | [部署与回滚](../部署.md) |
| 查询程序命令和环境变量 | [命令入口](../cmd/review/main.go) · [裸机配置](../.env.example) · [容器配置](../docker/.env.example) |
| 修改页面或样式 | [页面入口](../internal/site/site.go) · [模板](../internal/site/templates) · [静态资源](../internal/site/assets) |
| 核对接口与页面覆盖 | [迁移基线](go-baseline.json) · [路由与缓存测试](../cmd/review/main_test.go) |
| 检查数据结构与升级逻辑 | [SQL 版本历史](../internal/schema) · [迁移器](../internal/core/db.go) |
| 查看构建流程 | [Go CI](../.github/workflows/go.yml) |

## 维护约定

- 路由基线记录旧版的 138 个 HTTP 操作和 48 个页面。JSON 中的路径与行号对应历史提交 `9dd81e1`，不是当前 Go 文件位置。新增功能应补行为测试，不要通过删除基线规避检查。
- 已发布 SQL 文件的名称和顺序属于升级契约。更改数据结构时追加版本，同步更新迁移测试；不要把真实数据库作为初始化文件。
- [历史归档](archive/) 收录旧版技术选型、原接口、交接、设计与页面原型。历史命令、路径和版本号不适用于当前部署，不应直接执行。
