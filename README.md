# DSH 插件评测

面向 DSH 用户的插件目录、整合包和社区评测站。支持评测投稿与审核、讨论区、收藏、精选专栏和反馈管理。

**Go + SQLite，单程序运行。** Go 直接输出 HTML，浏览器按页面加载原生 JavaScript。模板、静态资源和数据库结构随程序发布，无需 Node.js。

## 快速入口

- **部署**：[获取 GitHub Actions 产物、配置与回滚](部署.md)
- **开发**：[文档导航](docs/README.md) · [程序入口](cmd/review/main.go) · [CI 工作流](.github/workflows/go.yml)
- **验证**：在仓库根目录用 [go.mod](go.mod) 指定的 Go 版本执行 `go test -mod=readonly ./...` 和 `go vet ./...`。

## 修改位置

| 目录 | 用途 |
| --- | --- |
| [internal/site](internal/site) | 页面路由、HTML 模板、CSS、浏览器交互 |
| [internal/core](internal/core) · [internal/schema](internal/schema) | HTTP、SQLite、限流、内嵌建库和升级脚本 |
| [internal](internal) | 账号、目录、投稿、整合包、讨论区、媒体、队列和备份 |
| [deploy](deploy) · [docker](docker) | systemd、Compose 与 Nginx 配置 |

发布包仅由 Actions 生成，不会自动部署。不要提交数据库、用户附件、环境密钥、证书或编译产物。旧版规划仅供历史对照。
