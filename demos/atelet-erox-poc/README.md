# Substrate Actor 接入 EROX View PoC

**这版验证节点没有业务镜像时，Actor 能否在整张镜像下载完成前响应第一个请求。** 首版用一台独占 Linux/amd64 节点、一张预转换镜像和两个 Counter Actor。先验证启动、共享和写隔离，再验证同节点 MEMORY 恢复。加速收益留给大镜像对照实验。

## 补丁与配置

| 组件 | 基线和改动 |
| --- | --- |
| Substrate 本地 fork | 沿用 AX/Cube PoC 的 `v1.0.0`（`b34fbee742906494b5eb4f1f36987176bf8770a4`）。同一套补丁也适用于本地 `main`（`251fe2677cfb11b9e04b310766555443a7c447b1`）。两个版本择一，和目标集群对齐。 |
| [依赖补丁](containerd-api.patch) | 随仓提供 EROX 同版的 containerd API v1.9.0，包括 Go 模块记录、Snapshots gRPC 客户端及相关类型的 vendor 文件和许可证。无需运行 containerd 镜像服务来准备 Actor。 |
| [Substrate 补丁](substrate.patch) | 改动 `cmd/atelet/oci.go` 的业务镜像入口，增加 View 客户端、读取源镜像配置的方法和测试。只重新发布 atelet。Actor API、两个 Worker、镜像卷、快照格式均保持原样。 |
| EROX | 本地 `agc/modules/erox-snapshotter` 的 `4eb540b999e9f8a89403012760e7caed3391a7d1`。用 [erox.toml](erox.toml) 启动独立 `snapshotter-serve`。保留节点原来的 CRI 和默认 Snapshotter。 |
| 实验配置 | [atelet.jq](atelet.jq) 从转换产物生成 DaemonSet 战略合并补丁。[Counter 模板](counter.yaml.tmpl) 仍填写源镜像。操作、验收与回滚见 [RUNBOOK.md](RUNBOOK.md)。 |

## 一次启动的路径

1. `Run` 和 `Restore` 都经过 `prepareOCIDirectory`。只有容器镜像字符串与 `ATE_EROX_SOURCE` 完全一致时才走加速。未配置、其他镜像和 image volume 都沿用 `EnsureImage`。
2. atelet 复用原凭据读取源镜像的 manifest 和 config，保留原 digest、用户、命令、环境和工作目录。固定单平台 manifest。每次激活仍访问源仓库，热路径也要计入这段时间。
3. `ATE_EROX_BLOB` 指向加速仓库的 **EROFS 层 blob**。atelet 按完整 artifact URI 生成稳定 key，先查 `Mounts`，缺失时调用 `View`，指定 `io.anycache/backend=oci` 和 `io.anycache/artifact=oci://…@sha256:…`。并发创建遇到 AlreadyExists 时重查。RPC 预算为 30 秒，受上层期限约束。
4. EROX 在宿主机通过 NBD 只读挂载 EROFS。atelet 检查只读 bind、预期路径和本地可见的文件系统类型，给合并后的目录包装一层 `fs` 链接。Worker 原有逻辑在链接旁写入 `finalized`，继续创建每个 Actor 私有的 OverlayFS upper/work。
5. 同一节点上的同一制品共享一个 View，暂停或删除单个 Actor 时保留。全部退出后由操作者释放。若已命中映射但拉取配置、挂载或校验失败，本次激活失败，避免把原生拉取记为加速命中。

```text
原 OCI manifest + config ───► atelet ── Mounts / View ──► EROX ── Range GET ──► EROFS blob
                               │                           │
                               │                    宿主机只读 EROFS
                               │                           │ 挂载传播
                               └─ rootfs-overlay.json ─► 共享 lower
                                                         ├─ Actor A 私有 upper → gVisor
                                                         └─ Actor B 私有 upper → gVisor
```

## 验证范围

| 项目 | 当前证据 |
| --- | --- |
| 两个本地基线 | 补丁适用性检查、atelet 编译、`cmd/atelet` 与 `internal/imagecache` 包测试通过。[测试摘录](verification.txt) |
| 镜像与 RPC | 本地 OCI 测试仓库验证配置及原生分支。Unix socket 上模拟 Snapshots 服务，验证 View 请求、复用、拒绝错误路径和可写挂载。 |
| Worker 目录契约 | 在 Linux 上调用真实 `SetupBundleRootfs`，两个 OverlayFS 挂载共用链接指向的普通目录，验证写入隔离。尚未用 EROFS 替换测试目录。 |
| 部署 | 两版原始 atelet DaemonSet 均通过 `kubectl patch --local`。已检查 socket 只给 atelet、共享挂载传播保留，错误源 digest 和多层制品被拒绝。 |
| 待实机验证 | EROX 守护进程、NBD 按需读取、跨 Pod 挂载传播、真实 Actor 启动与恢复、首请求耗时和流量。没有集群实测数据。 |

## 边界

只在可信制品和独占测试节点上使用。转换产物与源镜像的绑定由发布方和渲染步骤保证，atelet 信任管理员配置。按需读取时还没有在首次使用前完成全量内容校验。不可将 gRPC socket 或可选 artifact 交给业务容器。禁止在挂载使用中切换制品、卸载设备或将既有 MEMORY 快照跨后端恢复。

本版不做自动转换、调度优化、私有仓库凭据转发、自动 GC、崩溃恢复或跨节点兼容承诺。生产化前要验证转换保真、运行时读失败、共享挂载租约、版本固定及内容完整性。只读层合并还可能减少不同镜像版本间的层复用。
