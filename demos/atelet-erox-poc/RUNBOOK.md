# 单节点实验手册

实验环境为独占的 Linux/amd64 测试集群，已装 Substrate、匹配版本的 kubectl-ate、可用的快照存储，以及 Counter demo 的 `ate-demo-counter` 和带 `workload: counter` 标签的 gVisor WorkerPool。可在匹配的 Substrate 源码目录运行 `go run ./cmd/ate-setup deploy demo counter` 准备 demo。选用未在该节点运行过的源 digest。节点应支持 Substrate 原有 OverlayFS、EROFS、NBD 和 loop，且没有其他进程管理这些 NBD 槽位。

**范围提醒**　下文的 Kubernetes 补丁会滚动整个 atelet DaemonSet。只对独立测试集群使用。操作前核对当前 context，保存变更前的 DaemonSet 和 revision。不要在共享集群照搬。以下为执行步骤，现场结果待填写。

## 1. 从本地 fork 构建

按目标集群版本选择 `v1.0.0` 或 README 中的 main 提交。临时副本不切换工作区分支。以下命令假设已配置 Go、ko、Git、jq、skopeo、envsubst、镜像仓库及其访问权限。把示例仓库改为实验仓库。构建和转换会推送镜像。

```bash
set -euo pipefail
P=/data/workspace/atelet-erox-poc
SRC=/data/workspace/substrate
REV=v1.0.0
D=$(mktemp -d)
git -C "$SRC" archive "$REV" | tar -x -C "$D"
cd "$D"
git apply --check "$P/containerd-api.patch" "$P/substrate.patch"
git apply "$P/containerd-api.patch" "$P/substrate.patch"
go test -buildvcs=false -mod=vendor -shuffle=on -count=3 -run '^TestErox' ./cmd/atelet
go build -buildvcs=false -mod=vendor -o "$D/atelet" ./cmd/atelet
export KO_DOCKER_REPO=registry.example.com/lab
export GOFLAGS=-buildvcs=false
ATELET=$(ko build --platform=linux/amd64 ./cmd/atelet)
SOURCE=$(ko build --platform=linux/amd64 ./demos/counter)
export SOURCE
printf '%s\n' "$ATELET" "$SOURCE"
```

非 root 执行时 `TestEroxSharedLower` 按仓库惯例跳过。开启此测试需有挂载权限。两个镜像引用均应带 digest。若 SOURCE 是 OCI index，从 `skopeo inspect --raw "docker://$SOURCE"` 的 manifests 取 linux/amd64 子 manifest digest，用同一个仓库名重新拼成 `仓库@子摘要`。检查源 config 的 os/architecture 和 /ko-app/counter 入口。首次实验建议用 gzip 或未压缩 tar 层。

## 2. 预转换与生成部署补丁

从本地 EROX 基线用 `make build-snapshotter` 构建，或使用相同版本的 Linux 二进制。转换机需要仓库要求的 mkfs.erofs、dump.erofs 和保留文件属主、权限与扩展属性的能力。确保实验 Registry 可从转换机、atelet 和节点访问。EROX 读取加速仓库不能自动继承 atelet 的拉取凭据。优先选可受控访问的 HTTPS 域名，注意本版 NBD 对私网 IP 字面量会选择 HTTP。

```bash
EROX=/data/workspace/agc/modules/erox-snapshotter/out/erox-snapshotter
REPO=registry.example.com/lab/counter-erox
TARGET="$REPO:poc-${SOURCE##*:}"
"$EROX" erofs-convert --platform=linux/amd64 --source="$SOURCE" --target="$TARGET" --skip-if-exists=false
skopeo inspect --raw "docker://$TARGET" > "$D/accel.json"
jq -e --arg source "$SOURCE" --arg atelet "$ATELET" --arg repo "$REPO" \
  -f "$P/atelet.jq" "$D/accel.json" > "$D/atelet-patch.json"
envsubst '${SOURCE}' < "$P/counter.yaml.tmpl" > "$D/counter.yaml"
cat "$D/atelet-patch.json"
```

脚本要求转换产物上的源引用、源 manifest digest、平台一致且只有一个 EROFS 层。确认 `ATE_EROX_BLOB` 取自 `layers[0].digest`。不要把加速镜像的 manifest digest 填到此处。检查加速仓库对该 blob 的 HEAD 和 Range GET，预期分段请求得到 206。制品发布到首次请求之间不要删除对应 Tag。

## 3. 准备节点

在创建本次实验的 Worker 和更新 atelet 之前，以 root 在测试节点的宿主机挂载命名空间执行。将 PoC 目录和二进制复制到节点，P 指向该目录，EROX 指向二进制绝对路径。以下路径应为全新专用路径，若已存在挂载，先核对来源，勿重复挂载。确保 `/var/lib/ate` 所在挂载支持 HostToContainer 传播。

```bash
install -d -m 0700 /run/erox-ate /run/erox-ate-nbd /var/lib/erox-ate
install -d -m 0755 /var/lib/erox-ate/mounts /var/lib/ate/erox-poc/mounts
mount --bind /var/lib/erox-ate/mounts /var/lib/erox-ate/mounts
mount --make-shared /var/lib/erox-ate/mounts
mount --bind /var/lib/erox-ate/mounts /var/lib/ate/erox-poc/mounts
findmnt -o TARGET,PROPAGATION -M /var/lib/erox-ate/mounts
findmnt -o TARGET,PROPAGATION -M /var/lib/ate/erox-poc/mounts
"$EROX" snapshotter-serve --config="$P/erox.toml"
```

保持前台进程运行。两个目录在 `/proc/self/mountinfo` 中应具有相同的 `shared:N`。只共享 mounts 子树，缓存、状态和设备管理目录保留在宿主机。另一终端检查 `curl -fsS http://127.0.0.1:17777/health` 和 `test -S /run/erox-ate/snapshotter.sock`。如果 Worker 早已运行，先确认其挂载命名空间内也有共享子树。必要时在空闲测试池重建 Worker。不要手工执行 View 或提前读取待测镜像。

## 4. 部署与首次请求

回到构建终端。以下默认使用标准的 ate-system 命名空间。记录原 revision 编号供回滚使用。做对照时先跳过下面的 patch 和 rollout 命令，用同一模板在原版完成第 5 节的冷启动采样。再更新 DaemonSet，复用已创建的模板，无需重复创建。

```bash
kubectl config current-context
kubectl -n ate-system get ds atelet -o yaml > "$D/atelet-before.yaml"
kubectl -n ate-system rollout history ds/atelet
kubectl -n ate-system patch ds atelet --type strategic --patch-file "$D/atelet-patch.json" --dry-run=server -o yaml > "$D/preview.yaml"
kubectl -n ate-system patch ds atelet --type strategic --patch-file "$D/atelet-patch.json"
kubectl -n ate-system rollout status ds/atelet
A=ate-demo-counter
kubectl ate create actor-template -f "$D/counter.yaml"
kubectl ate get actor-templates -a "$A"
kubectl ate create actor erox-a -a "$A" --template erox-counter
kubectl ate proxy actor erox-a -a "$A" 8000:80
```

模板显式禁用 Golden Snapshot，确认 GOLDEN TAG 为 DISABLED，避免模板创建先触发镜像读取。保留代理，另开终端执行以下命令。

```bash
A=ate-demo-counter
curl -fsS -X POST -w '\nfirst_response_s=%{time_starttransfer}\n' http://127.0.0.1:8000/
kubectl ate get actor erox-a -a "$A"
kubectl -n ate-system logs ds/atelet -c atelet --since=10m | grep 'EROX lower ready'
kubectl ate suspend actor erox-a -a "$A" --mode=sync
curl -fsS -X POST http://127.0.0.1:8000/
```

## 5. 验收与归因

| 检查项 | 应看到的证据 |
| --- | --- |
| 首次启动 | 第一次 POST 的内存、持久卷、rootfs 计数均为 1。记录 `EROX lower ready` 的 ref、key、mount 和 took。业务镜像无原生层下载，源 manifest 和 config 请求属预期。 |
| 传播 | 以日志的 mount 为目标，在主机及 atelet、Worker 的 `/proc/<进程 PID>/mountinfo` 确认同一只读 erofs 挂载。Worker 的 rootfs 为 OverlayFS。仅有日志不能证明 Worker 看到了挂载。 |
| 懒加载 | 从 Registry 或代理日志统计到首响应为止该 blob 实际传输的字节、Range、206 及时间。配置已关闭后台回填。用含大块未访问数据的镜像验证首响应前传输量小于 blob 大小。小 Counter 可能读完全部数据，只用于功能验证。 |
| 共享与隔离 | 保持 A 活跃，用同一模板创建 erox-b，独立代理用 8001:80。B 首次请求应为 1/1/1，A 的计数保持连续。同节点两者 key 相同，一个 View、一套只读设备，upper 不同。 |
| 同节点恢复 | A 在 MEMORY 恢复后的第二次 POST 应为 2/2/2。核对节点和实际恢复 fidelity。若内存计数重置，不能记为 MEMORY 成功。另验 microVM 时换到匹配的 atespace、WorkerPool 标签和资源配置，单独记录结果。 |
| 失败路径 | 未映射镜像走原生缓存。用独立负例制品引用测试不可用 blob，命中映射后应报错。不要断开正在运行的 Actor 使用的 NBD。 |

原生组和 EROX 组使用相同源 digest、沙箱、已就绪 Worker、无 Golden Snapshot 的模板。原生组在更新 DaemonSet 前执行，换用独立 Actor 名。按冷节点首次启动、同节点新 Actor、同节点恢复分别记数。每次冷实验使用等价新节点或新缓存，不对运行节点清缓存。记录每组样本数、首响、首响前传输字节、失败数和第一次真实业务操作耗时。将代理和调度耗时与镜像准备时间分开。加速分支绕过 `ate.imagecache.requests`，不能把该指标当作 View 命中率。

## 6. 释放与回滚

停止代理，删除实验创建的 Actor 和模板，确认没有进行中的恢复、没有 Worker 仍引用此 lower。删除最后一个 Actor 不会自动删除此 View。恢复实验前记录的 revision，防止再创建新持有者。

```bash
kubectl ate delete actor erox-a -a ate-demo-counter
# 如创建了 erox-b 或对照 Actor，逐个删除后再删模板。
kubectl ate delete actor-template erox-counter -a ate-demo-counter
kubectl -n ate-system rollout undo ds/atelet --to-revision="${PREVIOUS_REVISION:?填入实验前的 revision}"
kubectl -n ate-system rollout status ds/atelet
```

在宿主机从日志取本次实验的 KEY，先核对返回的 Source，再移除。若挂载仍忙，停止清理并排查引用。

```bash
SOCKET=/run/erox-ate/snapshotter.sock
"$EROX" snapshotter-mounts --socket="$SOCKET" --key="${KEY:?填入日志中的 key}"
"$EROX" snapshotter-remove --socket="$SOCKET" --key="$KEY"
```

确认两个 mounts 目录下的子挂载均消失后停止专用守护进程，先 `umount /var/lib/ate/erox-poc/mounts`，再 `umount /var/lib/erox-ate/mounts`。只有本次新建的挂载才能按此清理。View 移除后可能保留磁盘缓存与目录链接，复测前核对缓存状态。
