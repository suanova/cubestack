# 在真集群验证文件服务（当前实现的只读链路）

在 operator 的 catalog 条目（cubestack-operator#385）落地之前，用本地 chart 直接装一次即可
验证当前实现的只读链路。在一套已经运行 Rook CephFS、且有 `/volumes/csi` 前缀的集群上做。

**两条执行约定**：文中所有命令都在 `fileservice/`（本模块根目录）下执行；所有命令都在**同一个
shell 里按顺序**跑。后面的步骤靠前面赋值的变量（`$SVC`、`$P`、`$FSAPI_POD`、`$PVC_UID`、`$REL`、`$DIR` 等），
另开一个 shell 会丢掉它们，Portal 的 URL 会拼错，`${REL:?}` / `${DIR:?}` 也会让命令当场失败。

**三个视角**：

- **API 从 Portal 发**：Portal 是真实调用方，和文件服务同在 `cubestack-system`，镜像基于
  `node:22-alpine`，自带 busybox 的 `sh` / `ls` / `wget`（没有 curl）。只做流式到 stdout 的检查
  （授权、路由、状态码），不往文件里写。
- **下载在工作站落盘**：Portal 的根文件系统只读（`readOnlyRootFilesystem: true`，也没有可写的
  `/tmp`），需要文件落盘的步骤改在工作站经 `kubectl port-forward` 转发到本地，由本地 `curl`
  写工作站 `/tmp`。
- **文件系统在 cubestack-api Pod 里看**：给服务 Pod 加一个临时的 ephemeral container，挂上它自己的
  静态卷（chart 的 `cephfs-parent`），看到的就是服务进程的真实挂载。不能直接 `kubectl exec`
  进服务容器——镜像 `distroless/static` 只有二进制，没有 shell。

不要另起一个长期存活的辅助 Pod 再把标签伪装成 Portal：那样挂的是"长得一样"的卷，还留下一个
绕过 NetworkPolicy 的常驻入口，证明不了真实调用方和真实挂载。Portal 还没装时，同一个
ephemeral container 也能做 API 检查（`localhost:8080` 与 Pod 共享网络命名空间）。

哪些步骤本地能做、哪些必须上集群：

| 章节 | 本地 | 集群 |
|-|-|-|
| 0 本地预检 | ✅ | |
| 1 前提 | | ✅ |
| 2 安装 | | ✅ |
| 3 静态卷可读写 | | ✅ |
| 4 内部 API | | ✅ |
| 4.1 写路径 | 提交原语可本地复测 | ✅ |
| 5 数据一致性 | | ✅ |
| 6 拒绝场景 | | ✅ |
| 7 权限接地 | | ✅ |
| 8 网络边界 | | ✅ |
| 9 优雅退出 | | ✅ |
| 10 清理 | | ✅ |
| 11 上线前 | 不实做，只记录 | |

## 0. 本地预检（不需要集群）

先确认 chart 渲染无误，且接下来的修复（`terminationGracePeriodSeconds`）确实进了渲染结果：

```bash
helm lint helm/cubestack-api-chart
make helm-template >/dev/null && echo "render ok"
helm template cubestack-api helm/cubestack-api-chart \
  | grep -B2 -A2 terminationGracePeriodSeconds
```

期望：`helm lint` 无 error；渲染成功；`terminationGracePeriodSeconds` 出现在 Deployment 的
`spec.template.spec` 下，值为 `40`。

## 1. 前提

把 `KUBECONFIG` 指向目标集群（一套已经在跑 Rook CephFS 的集群）。同一个 shell，先设好入口：

```bash
SVC=http://cubestack-api.cubestack-system.svc
# 容器端口（chart 默认 8080，Service 对外 80 再转发到它）；port-forward 到 Pod 时用它
PORT=8080
```

镜像要能被 kubelet 拉到。先 `export` 三个变量成真实值：内置 registry 场景填集群 registry 的
地址、仓库名和 tag；Harbor 场景填 `harbor.isuanova.com`、仓库名和 7 位短 sha（形如
`sha-1a2b3c4`）：

```bash
export IMAGE_REGISTRY=harbor.isuanova.com
export IMAGE_REPOSITORY=suanova/cubestack-api
export IMAGE_TAG=sha-1a2b3c4
```

下面这条 dry-run 渲染会打印 chart 实际解析出的镜像引用：

```bash
helm template cubestack-api helm/cubestack-api-chart \
  --set image.registry="$IMAGE_REGISTRY" \
  --set image.repository="$IMAGE_REPOSITORY" \
  --set image.tag="$IMAGE_TAG" \
  | grep -m1 'image:'
```

静态卷不写 `monitors`：Ceph monitor 由 PV 的 `clusterID` 在集群 CSI 配置里解析（Rook 维护
`rook-ceph/ceph-csi-config`，按 clusterID 映射 mon 列表）。前提是 `staticVolume.clusterID`
与那份配置的 key 同值，本仓库默认 `rook-ceph`。

## 2. 安装

镜像沿用第 1 节 `export` 的三个变量：

```bash
helm install cubestack-api helm/cubestack-api-chart \
  -n cubestack-system --create-namespace \
  --set image.registry="$IMAGE_REGISTRY" \
  --set image.repository="$IMAGE_REPOSITORY" \
  --set image.tag="$IMAGE_TAG"

kubectl -n cubestack-system rollout status deploy/cubestack-api --timeout=180s
kubectl -n cubestack-system get pv,pvc -l app.kubernetes.io/name=cubestack-api
```

期望：

- 两个 Pod（`replicaCount: 2`），每个只有一个容器，`kubectl get pod` 里两行都显示 `1/1 Running`
  且 Ready；
- PV/PVC 都是 **`Bound`**；
- PV 的 `persistentVolumeReclaimPolicy` 为 **`Retain`**、`storageClassName` 为**空字符串**。

如果 Pod 卡在 `ContainerCreating`、事件里是 CSI 的 `could not find monitors` 一类错误，先核对
`staticVolume.clusterID` 与 `kubectl -n rook-ceph get cm ceph-csi-config -o jsonpath='{.data.config\.json}'`
里的 clusterID 是否同值。

## 3. 静态卷可读写

文件系统检查跑在 cubestack-api Pod 的 ephemeral container 里。先把 `--custom` 的片段存到本地：
`kubectl` 接受的是**容器级** partial spec（不是 Pod spec），它会把这段合进生成的 debug 容器。
`--image` 和 `-- sh` 分别给镜像和命令，`-i` 负责把输出带回来、并把远程退出码变成 kubectl 的
退出码。

```bash
cat > /tmp/fsapi-debug.json <<'JSON'
{"securityContext":{"runAsUser":0,"runAsGroup":0},"volumeMounts":[{"name":"cephfs-parent","mountPath":"/cephfs"}]}
JSON
```

再取一个服务 Pod 的名字。`kubectl debug` 每次都会新建一个临时容器（名字自动生成；临时容器
结束后 Pod 不受影响），它**只能挂 Pod 已经定义的卷**——所以挂载名必须是 chart Deployment 里
的 `cephfs-parent`。`busybox:1.36` 要能被 kubelet 拉到；内网集群可换成同功能的镜像并固定
tag 或 digest：

```bash
FSAPI_POD=$(kubectl -n cubestack-system get pod -l app.kubernetes.io/name=cubestack-api \
  -o jsonpath='{.items[0].metadata.name}')
```

列出挂载的父目录，再写一次探针文件并删掉：

```bash
kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c 'ls -la /cephfs | head'
kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c 'touch /cephfs/.probe && ls -l /cephfs/.probe && rm /cephfs/.probe'
```

期望：能看到各子卷目录；`touch` / `ls` / `rm` 全部成功。

**这一步同时说明凭据范围很大**：静态 PV 用的是 `rook-csi-cephfs-node`（整个 CephFS 的节点
凭据），对 `/volumes/csi` 前缀可写——受限 CephX 用户是"上线前"的事，见第 11 节。

## 4. 内部 API

挑一个真实的受管 PVC：必须是带 `ai.cubestack.io/data-space=true` 标签且 `Bound` 的：

```bash
NS=research-a; NAME=data-7c91f2
PVC_UID=$(kubectl -n $NS get pvc $NAME -o jsonpath='{.metadata.uid}')
P="$SVC/internal/v1/namespaces/$NS/pvcs/$NAME"
```

**每次请求都必须带 `X-PVC-UID` header。** 三个端点都在 `$P` 这个前缀下。先列一次目录看清空间
里真实有哪些文件，再从输出里挑一个存在的文本文件设给 `$FILE`（`preview` / `download` 都要用）。
本节只读，不写空间；后面 §6/§7/§9 的探针都会写进 §6 新建的 `$DIR`，不在空间根落任何文件：

```bash
# files：列目录
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- --header="X-PVC-UID: $PVC_UID" "$P/files?path=.&limit=50"; echo
```

```bash
# 从上面 files 的输出里挑一个真实文本文件（例如某个 .txt / .json）设给 FILE
FILE=替换成空间里真实存在的文件名

# preview：文本预览（Content-Type: text/plain; charset=utf-8；直接打印文本）
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$FILE"; echo

# download：流式下载（文件 octet-stream，目录 application/zip）。Portal 的根文件系统只读
# （readOnlyRootFilesystem: true，也没有可写的 /tmp），落盘检查放到工作站：经 Service 转发到
# 本地，由本地 curl 写工作站 /tmp 再量大小。
PF_PORT=18080
kubectl -n cubestack-system port-forward svc/cubestack-api "$PF_PORT:80" \
  >/tmp/verify-pf-svc.out 2>&1 &
PF_PID=$!
LOCAL="http://127.0.0.1:$PF_PORT/internal/v1/namespaces/$NS/pvcs/$NAME"
for _ in $(seq 1 50); do
  curl -fsS -o /dev/null "http://127.0.0.1:$PF_PORT/healthz" 2>/dev/null && break
  sleep 0.2
done

DL=/tmp/cubestack-verify-download-$PVC_UID
curl -fsS --header="X-PVC-UID: $PVC_UID" "$LOCAL/download?path=$FILE" -o "$DL"
wc -c "$DL"

# 收掉本次转发；curl 失败时下面几行照样执行，失败路径也不留后台进程
kill "$PF_PID" 2>/dev/null
wait "$PF_PID" 2>/dev/null || true
```

期望：列表里**不出现** `.meta`、也不出现裸的 uuid 目录（解析必须落到 `subvolumePath` 指向的数据根）。

### 分页

`files` 的两个参数：

- `path`：相对空间根的路径，`.` 表示根；
- `limit`：本页最多返回多少条，必须是正整数，超过 `maxDirEntries`（默认 5000）会被钳到上限；
- `after`：**不透明游标**（base64url、无填充），语义是"严格大于上一页 `nextCursor` 指向的
  条目名"。从上一页响应的 `nextCursor` 原样取来即可。

```bash
# 第一页（limit=2 以便在小目录上也能翻页）
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- --header="X-PVC-UID: $PVC_UID" "$P/files?path=.&limit=2"; echo
# 从上面的响应里复制 nextCursor，作为下一页的 after
NEXT=替换成上一页响应里的nextCursor
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- --header="X-PVC-UID: $PVC_UID" "$P/files?path=.&limit=2&after=$NEXT"; echo
```

响应里的 `status` 是列表的整套"词汇"：

| `status` | 含义 |
|-|-|
| `complete` | 整个目录读到了末尾，本页即最后一页，无 `nextCursor` |
| `more` | 本页后还有条目，且目录已读到末尾（有 `nextCursor`，可继续翻） |
| `moreWindowLimited` | 仍有条目紧随 `nextCursor`，但扫描窗口被预算截断：目录**没**读完，无法证明看全（有 `nextCursor`，但不保证窗口外条目的可见性） |
| `windowExhausted` | 扫描窗口用尽，且窗口内没有未消费的名字（**终态**） |

要点：

- **列表永远不会因为"目录太大"报错**——太大只体现为 `status`，不体现为 4xx/5xx；
- `windowExhausted` 是**终态**：不给 `nextCursor`，即便响应里还有 entries 也不再有下一页。
  重复请求同一页会重新扫描同样的"前 N 个名字"窗口，无法前进，所以不要把它当成 `more`；
- 响应带 `Cache-Control: no-store`；要看响应头时给 `wget` 加 `-S`（状态行和 headers 打到
  stderr）。

### 4.1 写路径（上传 / 新建目录 / 改名 / 删除）

写操作都要带 `X-PVC-UID`。**创建内容**的操作（上传、新建目录）还要受空间类型约束：新内容的属主按
`ai.cubestack.io/data-space-type` 映射（container → `1000:1000`，vm → `107:107`），类型缺失或非法
就拒绝。改名和删除不创建内容、也不查类型——无类型空间照样能改名和删除，所以拿"写失败"反推类型
存在与否是不对的。下面沿用 §4 设好的 `$NS`、`$NAME`、`$PVC_UID`，命令仍在同一个
shell 里按顺序跑（每一项都经工作站上的 port-forward 打到 Service）。

**所有命令都用一个本次运行独有的目录名**，绝不复用空间里可能已经存在的名字：下面用 `$WORK`，并在
第 6 步整目录递归删除。若拿 `notes` 这类常见名字，遇到一个本来就有 `notes` 的空间就会把租户数据删掉。

拒绝类的命令不再把响应体丢掉：要核对的是体里的 `code`（`{code, message, partial?}`，§10.2），
状态码只是外壳。`partial` 只在递归删除已经删掉一些之后失败时出现。

**先复测提交原语**。这是设计要求的"禁止覆盖的原子提交须实测"那一步，结论与脚本见
`docs/probes/README.md`：`renameat2(RENAME_NOREPLACE)` 在真正需要改名时返回 `EINVAL`，
`link(2)` 才是可用的原语。换一套 CephFS（别的发行版、别的内核）时要重跑。

Portal 的 wget 只能流式到 stdout、根文件系统也不可写，所以上传从**工作站**发、经 port-forward 打
Service；文件在空间里的落点由服务端决定，不需要落到本地或 Portal。

```bash
PF_PORT=18082
kubectl -n cubestack-system port-forward svc/cubestack-file-api "$PF_PORT:80" \
  >/tmp/verify-pf-write.out 2>&1 &
PF_PID=$!
LOCAL="http://127.0.0.1:$PF_PORT/internal/v1/namespaces/$NS/pvcs/$NAME"
for _ in $(seq 1 50); do
  curl -fsS -o /dev/null "http://127.0.0.1:$PF_PORT/healthz" 2>/dev/null && break
  sleep 0.2
done

# 本次运行独有的目录名。第 6 步会把它整个递归删掉，所以绝不能用空间里可能已经存在的名字。
WORK="verify-$(date +%s)-$RANDOM"

# 1) 新建目录：多层逐级调用；同名目录已存在也算成功（目录上传会复用它）
curl -sS -o /dev/null -w "mkdir: %{http_code}\n" -X POST \
  --header="X-PVC-UID: $PVC_UID" --header="Content-Type: application/json" \
  --data-binary "{\"path\":\"$WORK\"}" "$LOCAL/directories"
curl -sS -o /dev/null -w "mkdir again: %{http_code}\n" -X POST \
  --header="X-PVC-UID: $PVC_UID" --header="Content-Type: application/json" \
  --data-binary "{\"path\":\"$WORK\"}" "$LOCAL/directories"
```

期望：两次都是 `204`。对**一个文件**调同一个接口则应 `409` `NOT_A_DIRECTORY`（拿列表里任一文件名试）。

```bash
# 2) 上传：流式、≤1 GiB、同名拒绝
printf 'hello from the write path\n' > /tmp/write-hello.txt
curl -sS -X POST --header="X-PVC-UID: $PVC_UID" --data-binary @/tmp/write-hello.txt \
  "$LOCAL/uploads?path=$WORK/hello.txt"; echo
curl -sS -w "\nsame name: %{http_code}\n" -X POST --header="X-PVC-UID: $PVC_UID" \
  --data-binary @/tmp/write-hello.txt "$LOCAL/uploads?path=$WORK/hello.txt"
curl -sS -w "\nmissing parent: %{http_code}\n" -X POST --header="X-PVC-UID: $PVC_UID" \
  --data-binary @/tmp/write-hello.txt "$LOCAL/uploads?path=$WORK/no-such-dir/hello.txt"
```

期望：第一条 `201`，响应体形如 `{"path":"$WORK/hello.txt","size":26}`；同名第二条 `409`
`FILE_ALREADY_EXISTS`；父目录不存在 `404` `ENTRY_NOT_FOUND` —— 父目录是调用方的责任（目录上传逐级创建）。

```bash
# 3) 属主与权限：新内容属于空间类型，权限 0644
#    先算出空间目录在父挂载下的相对路径；${REL:?} 兜底，空值会让下面指到父挂载根而不是空间
PV=$(kubectl -n "$NS" get pvc "$NAME" -o jsonpath='{.spec.volumeName}')
SUB=$(kubectl get pv "$PV" -o jsonpath='{.spec.csi.volumeAttributes.subvolumePath}')
REL=${SUB#/volumes/csi}
kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" --image=busybox:1.36 \
  --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c "ls -ldn '/cephfs${REL:?}/$WORK' '/cephfs${REL:?}/$WORK/hello.txt'"
```

期望：`hello.txt` 的属主是 `1000 1000`（container 类型）、权限 `-rw-r--r--`；目录 `$WORK` 同样是
`1000 1000`。**这一步同时验证容器拿到了 `CHOWN` 能力**：chart 里 `capabilities.drop: [ALL]` 只加回了
`DAC_OVERRIDE` 和 `CHOWN`，缺后者时 chown 直接 `EPERM`、写入返回 500（实测过）。内网集群拉不到
`busybox:1.36` 时换成节点上已有的镜像（例如 `docker.io/library/busybox:1.38.0`）。

```bash
# 4) 暂存目录对 API 不可见：列表里没有它，显式请求被拒
curl -sS --header="X-PVC-UID: $PVC_UID" "$LOCAL/files?path=." ; echo
curl -sS -w "\nstaging path: %{http_code}\n" --header="X-PVC-UID: $PVC_UID" \
  "$LOCAL/files?path=.cubestack-tmp"
```

期望：第一条的 entries 里**没有** `.cubestack-tmp`；第二条 `400` `INVALID_PATH`。上传进行中时在
ephemeral container 里 `ls -ln '/cephfs${REL:?}/.cubestack-tmp'` 能看到暂存文件，那是它与 API 的区别。

```bash
# 5) 改名：同目录、newName 只允许文件名、不许覆盖
#    newName 是**同目录内的兄弟名**，不是空间根路径：先放一个兄弟文件，才有"目标已存在"可撞
printf 'keep\n' > /tmp/write-keep.txt
curl -sS -o /dev/null -w "upload keep: %{http_code}\n" -X POST --header="X-PVC-UID: $PVC_UID" \
  --data-binary @/tmp/write-keep.txt "$LOCAL/uploads?path=$WORK/keep.txt"
curl -sS -o /dev/null -w "rename: %{http_code}\n" -X POST --header="X-PVC-UID: $PVC_UID" \
  --header="Content-Type: application/json" \
  --data-binary '{"path":"'"$WORK"'/hello.txt","newName":"hello-v2.txt"}' "$LOCAL/rename"
curl -sS -w "\nonto a sibling: %{http_code}\n" -X POST --header="X-PVC-UID: $PVC_UID" \
  --header="Content-Type: application/json" \
  --data-binary '{"path":"'"$WORK"'/hello-v2.txt","newName":"keep.txt"}' "$LOCAL/rename"
curl -sS -w "\npath in newName: %{http_code}\n" -X POST --header="X-PVC-UID: $PVC_UID" \
  --header="Content-Type: application/json" \
  --data-binary '{"path":"'"$WORK"'/hello-v2.txt","newName":"sub/x.txt"}' "$LOCAL/rename"
```

期望：`204`；`409` `FILE_ALREADY_EXISTS`（撞的是 `$WORK/keep.txt`，且它未被替换）；`400` `INVALID_PATH`。
把目标写成 `$WORK`（空间根视角的名字）不会撞到任何东西——那是同目录下一个新名字 `$WORK/$WORK`，
所以这一条**不要**用它当反例。

```bash
# 6) 删除：文件、非空目录（必须显式 recursive）、空间根
curl -sS -o /dev/null -w "file: %{http_code}\n"      -X DELETE --header="X-PVC-UID: $PVC_UID" "$LOCAL/entry?path=$WORK/hello-v2.txt"
curl -sS -w "\nnon-empty: %{http_code}\n" -X DELETE --header="X-PVC-UID: $PVC_UID" "$LOCAL/entry?path=$WORK"
curl -sS -o /dev/null -w "recursive: %{http_code}\n" -X DELETE --header="X-PVC-UID: $PVC_UID" "$LOCAL/entry?path=$WORK&recursive=true"
curl -sS -w "\nroot: %{http_code}\n"      -X DELETE --header="X-PVC-UID: $PVC_UID" "$LOCAL/entry?path=.&recursive=true"
```

期望：`204`；目录非空时 `409` `DIRECTORY_NOT_EMPTY`（上一步留下的 `keep.txt` 还在，才看得到这一条）；
带 `recursive=true` 后 `204`（`keep.txt` 一并删除）；空间根 `400` `INVALID_PATH`。

```bash
# 7) 类型缺失就拒绝写入：拿一个可丢弃的 PVC 去掉 annotation，上传应 422 DATA_SPACE_TYPE_INVALID
kubectl -n "$NS" annotate pvc <throwaway-pvc> ai.cubestack.io/data-space-type- 2>/dev/null || true
# 先确认注解真的没了：还在的话下面这次会上传成功，而那是"检查没生效"，不是"服务端放行"
kubectl -n "$NS" get pvc <throwaway-pvc> \
  -o jsonpath='{.metadata.annotations.ai\.cubestack\.io/data-space-type}{"\n"}'
# 工作站到不了集群内 DNS，所以这条也走 port-forward（$SVC 在这里解析不了）
curl -sS -w "\nuntyped: %{http_code}\n" -X POST --header="X-PVC-UID: <该 PVC 的 UID>" \
  --data-binary @/tmp/write-hello.txt \
  "http://127.0.0.1:$PF_PORT/internal/v1/namespaces/$NS/pvcs/<throwaway-pvc>/uploads?path=x.txt"
```

期望：`jsonpath` 输出一个空行（注解已去掉）；上传 `422` `DATA_SPACE_TYPE_INVALID`——服务端不从名字、
现有文件属主或访问者推断类型。类型是每个请求从 PVC 现读的，去注解后不必等缓存过期。

```bash
# 收掉本次转发
kill "$PF_PID" 2>/dev/null
wait "$PF_PID" 2>/dev/null || true
rm -f /tmp/write-hello.txt /tmp/verify-pf-write.out
```

**两条只能观察、不适合在 runbook 里断言的行为**，一并说明：

- **清理不会打断正在进行的上传**：清理只扫暂存目录，且对每个候选先取 `LOCK_EX|LOCK_NB`，拿不到就
  跳过。上传全程持有同一文件句柄和锁，直到提交结束才关闭。要观察它，把
  `FILE_SERVICE_TEMP_RETENTION` 调到很小、同时做一次慢速大文件上传，再在 ephemeral container 里看
  暂存文件是否还在。
- **低频空间不保证到点回收**：清理由空间访问触发、按 `FILE_SERVICE_SWEEP_INTERVAL` 限频，所以保留时间
  是"可清理阈值"，不是"到期即删"。

## 5. 数据一致性

比对服务解析出的空间根 inode 与业务 Pod 看到的挂载根 inode，二者必须相同：

```bash
PV=$(kubectl -n $NS get pvc $NAME -o jsonpath='{.spec.volumeName}')
# PV 记录的、ceph-csi 实际供应的子卷路径，例如 /volumes/csi/.../...
SUB=$(kubectl get pv $PV -o jsonpath='{.spec.csi.volumeAttributes.subvolumePath}')
REL=${SUB#/volumes/csi}          # 去掉 /volumes/csi 前缀，得到容器内 /cephfs 下的相对路径

# 文件服务侧解析出的空间根（ephemeral container 挂的就是服务 Pod 的同一份静态卷）
kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c "stat -c '%i' '/cephfs$REL'"

# 业务 Pod 里同一 PVC 的挂载根（先把下面两个变量设成实际值）
BIZ_POD=替换成业务Pod名
BIZ_MOUNT=替换成业务Pod里的挂载点
kubectl -n $NS exec $BIZ_POD -- stat -c '%i' "$BIZ_MOUNT"
```

期望：两个 inode 相同。inode 是 CephFS 的属性，任何客户端挂载看到的都一致，所以用服务 Pod
里的 ephemeral container 代表服务解析出的根即可。这一步证明的只是**两个挂载看到同一个目录**
（`$REL` 指向的空间根就是业务 Pod 的挂载根）；至于**服务进程确实按 `subvolumePath` 解析、
而不是按名字猜**，那是由 §7 经 API 读文件的结果证明的另一件事。

## 6. 拒绝场景

错误响应体是 `{"code":…,"message":…}`。每条都要看到预期的状态码（`code` 见下表）：

| 场景 | 请求 | 期望 |
|-|-|-|
| 不带 `X-PVC-UID` | `GET $P/files?path=.`（无 header） | 400 `INVALID_PATH` |
| 路径穿越 | `GET $P/files?path=../../etc/passwd` | 400 `INVALID_PATH` |
| UID 与真实 PVC 不符 | `--header="X-PVC-UID: 与真实 PVC 不符的 UID"` | 409 `PVC_UID_MISMATCH` |
| PVC 无 `data-space` 标签 | 对一个无标签的 PVC 请求，header 带**该 PVC 自己**的 UID | 404 `NOT_A_DATA_SPACE` |
| PVC 处于 Terminating | 删受管 PVC 后立刻请求 | 409 `DATA_SPACE_DELETING` |
| 路径里任意一段是符号链接（指向空间外或空间内都拒） | `?path=符号链接路径` | 400 `INVALID_PATH` |
| 超过预览上限的文本 | 预览 > `previewMaxBytes`（默认 1 MiB）的文件 | 413 `FILE_TOO_LARGE` |
| 二进制文件预览 | 预览非 UTF-8 文件 | 415 `PREVIEW_UNSUPPORTED_TYPE` |
| 非法游标 | `?after=***`（非 base64url） | 400 `INVALID_CURSOR` |

示例（busybox 的 `wget` 没有 curl 的 `-w`；`-S` 把响应状态行打到 stderr。4xx 时 busybox 不
输出 body，所以这里核对状态码，`code` 以上表为准；需要完整 body 时换一个带 curl 的客户端）：

```bash
# 缺 header → 400 INVALID_PATH
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- "$P/files?path=."
# 穿越 → 400 INVALID_PATH
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: $PVC_UID" "$P/files?path=../../etc/passwd"
# UID 不符 → 409 PVC_UID_MISMATCH
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: 11111111-1111-1111-1111-111111111111" "$P/files?path=."
# 非法游标 → 400 INVALID_CURSOR
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: $PVC_UID" "$P/files?path=.&after=***"
```

符号链接、超限文本、二进制文件需要先在空间里造出来（cubestack-api Pod 的 ephemeral container 内）。
任何一段是符号链接都会被拒，所以内指的链接也一样。**所有探针都写进本次运行专用的 `$DIR`，
绝不在空间根写**：根目录里是租户自己的文件，按固定名字覆盖它们就是破坏数据。`$DIR` 用时间戳
命名并由 `mkdir` 独占创建（同名已存在时 `mkdir` 直接失败，不会覆盖任何东西；失败即停止本次
验证）：

```bash
# 本次运行专用的探针目录；其后 §6/§7/§9 的写入和读取路径都以 $DIR 为前缀
# ${REL:?} 兜底：$REL 没设就让命令当场失败，绝不误建到父目录或空间根
DIR=_verify-$(date +%s)
# 不能信 kubectl debug 的退出码：它在该命令非零退出时仍可能返回 0（attach 失败会回退去读
# 已终止容器的日志）。所以让 mkdir 成功后才打印本次运行专属的标记，按标记判定。
out=$(kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c "mkdir '/cephfs${REL:?}/$DIR' && echo CREATED:$DIR")
case "$out" in
  *"CREATED:$DIR"*) DIR_CREATED=1 ;;
  *)
    echo "探针目录 $DIR 已存在或 mkdir 失败，停止：不要写入或清理不属于本次运行的目录"
    exit 1
    ;;
esac

kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c "
    ln -s /etc/passwd '/cephfs$REL/$DIR/link-out'                # 指向空间外
    ln -s bin.dat     '/cephfs$REL/$DIR/link-in'                 # 指向空间内，同样被拒
    yes | head -c $((2*1024*1024)) > '/cephfs$REL/$DIR/big.txt'  # > 1 MiB 文本
    printf 'a\0b' > '/cephfs$REL/$DIR/bin.dat'                   # 含 NUL，非 UTF-8
  "
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$DIR/link-out"   # 400 INVALID_PATH
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$DIR/link-in"    # 400 INVALID_PATH
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$DIR/big.txt"    # 413 FILE_TOO_LARGE
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -S -O- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$DIR/bin.dat"    # 415 PREVIEW_UNSUPPORTED_TYPE
```

"PVC 无标签"和"Terminating"用可丢弃的 PVC 验证。无标签那条要带**这个 PVC 自己的 UID**：
`internal/resolve/resolve.go` 先按请求里的 `X-PVC-UID` 比对 PVC，再去查 `data-space` 标签，所以沿用
上面那条受管 PVC 的 `$PVC_UID` 会先撞成 409 `PVC_UID_MISMATCH`，看不到 404——用该 PVC 的 UID 才会走到
标签检查。Terminating 一条天生有竞态——要在 PVC 对象消失前把请求发出去，对象一旦没了就变成 404。

## 7. 权限接地

服务**以 root 运行**，因为空间里的文件可能属 `1000:1000`（容器身份）或 `107:107`（VM
virtiofs 身份）。这是只有真集群才能证明的设计假设：两种属主各读一个文件都成功。

文件建成 `600`（只有属主可读）是这一步的关键。两个 200 真正区分的是"有效 uid + DAC 能力"这一
组合：镜像把 `USER` 固定成 `0:0`，uid 已无变量，探针实际测出的是那份 `DAC_OVERRIDE` 还在不在
——root 少了它，读别人的 `0600` 文件同样是 `EACCES`。若用默认的 `644`，任何 uid 都能读，
换个身份两个 200 也照样出现，等于什么都没证明。

```bash
# 在空间里造两个探针，chown 到两种属主，并 chmod 600 收紧到只属主可读（同样放进 $DIR）
kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c "
    echo hello-1000 > '/cephfs$REL/$DIR/own-1000.txt' && chown 1000:1000 '/cephfs$REL/$DIR/own-1000.txt' && chmod 600 '/cephfs$REL/$DIR/own-1000.txt'
    echo hello-107  > '/cephfs$REL/$DIR/own-107.txt'  && chown 107:107   '/cephfs$REL/$DIR/own-107.txt'  && chmod 600 '/cephfs$REL/$DIR/own-107.txt'
    ls -ln '/cephfs$REL/$DIR/own-1000.txt' '/cephfs$REL/$DIR/own-107.txt'
  "

# 经服务进程（root 身份 + DAC_OVERRIDE 能力）读这两个文件
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$DIR/own-1000.txt"; echo
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- --header="X-PVC-UID: $PVC_UID" "$P/preview?path=$DIR/own-107.txt"; echo
```

期望：`ls -ln` 显示属主分别为 `1000:1000` 与 `107:107`、权限都是 `-rw-------`；两次 `preview`
都成功（wget 以 0 退出）且 body 为 `hello-1000` / `hello-107`。探针统一由 §10 删掉 `$DIR`。

（读的是**服务进程**的身份与能力，所以走 API 而不是在 ephemeral container 里 `cat`——后者只
证明凭据，证明不了进程的身份与所持有的 capability。）

## 8. 网络边界

一期没有内部认证，**入站 NetworkPolicy 是唯一的边界**。从命名空间外的 Pod 调同一个 Service
必须超时或被拒：

```bash
kubectl -n default run probe --rm -it --image=busybox:1.36 --restart=Never -- \
  timeout 10 wget -qO- "$SVC/healthz"; echo "exit=$?"
```

期望：非 0 退出（被 drop 时 `timeout` 以 124 结束，被 reject 时 `wget` 以 1 结束）。
**若能打印出 healthz 的内容，立即停下先修 NetworkPolicy，别继续**——一期的隔离全靠它。

正向对照：Portal（带 Portal 标签、与文件服务同命名空间）应能拿到 200：

```bash
kubectl -n cubestack-system exec deploy/cubestack-portal -- \
  wget -qO- "$SVC/healthz"; echo
kubectl -n cubestack-system get networkpolicy cubestack-api -o yaml
```

## 9. 优雅退出

在大文件下载流式进行时给服务进程发 SIGTERM：进程必须在**有界的**等待后退出，下载被切断。
由于镜像没有 shell，用删除 Pod 来触发 kubelet 发 SIGTERM：

```bash
# 造一个大文件（256 MiB），放在本次运行的 $DIR 里
kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
  --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
  -- sh -c "dd if=/dev/zero of='/cephfs$REL/$DIR/big.bin' bs=1M count=256"

# 明确选一个 Pod 并 port-forward 到它。chart 跑两个副本，Service 会把下载负载分到任意副本——
# 若下载落在 A 而删的是 B，SIGTERM 就碰不到正在服务的进程。所以转发直接指向这个 Pod，删的也是它。
POD=$(kubectl -n cubestack-system get pod -l app.kubernetes.io/name=cubestack-api \
  -o jsonpath='{.items[0].metadata.name}')
PF_PORT=18081
kubectl -n cubestack-system port-forward "pod/$POD" "$PF_PORT:$PORT" \
  >/tmp/verify-pf-pod.out 2>&1 &
PF_PID=$!
LOCAL="http://127.0.0.1:$PF_PORT/internal/v1/namespaces/$NS/pvcs/$NAME"

# 等转发就绪（healthz 有响应）再开始下载
for _ in $(seq 1 50); do
  curl -fsS -o /dev/null "http://127.0.0.1:$PF_PORT/healthz" 2>/dev/null && break
  sleep 0.2
done

# 工作站本地 curl 限速下载，让传输持续到 SIGTERM 之后；落盘到工作站 /tmp。
# Portal 的根文件系统只读，不能在里面落盘，所以这一条不再走 Portal。
OUT=/tmp/verify-download-$DIR.bin
curl -sS --limit-rate 1M --header="X-PVC-UID: $PVC_UID" \
  "$LOCAL/download?path=$DIR/big.bin" -o "$OUT" &
DL_PID=$!

# 后台跟随这个 Pod 的日志（`logs -f` 放前台会挡住下一行的 delete）
kubectl -n cubestack-system logs -f "$POD" > /tmp/verify-logs.out 2>&1 &
LOGS_PID=$!

# 删 Pod 前必须确认下载真的在收数据：转发建连耗时不定，只 sleep 几秒的话删 Pod 可能落在
# 传输开始之前，这一步就什么也证明不了。轮询工作站上已落盘的字节数。
GOT=0
for _ in $(seq 1 30); do
  GOT=$(wc -c "$OUT" 2>/dev/null | awk '{print $1}')
  [ "${GOT:-0}" -gt 262144 ] && break
  sleep 1
done

if [ "${GOT:-0}" -le 262144 ]; then
  echo "30s 内下载没有收到 256 KiB，停止：此时删 Pod 证明不了中断了进行中的传输"
  kill "$DL_PID" "$LOGS_PID" "$PF_PID" 2>/dev/null || true
  exit 1
fi

# 删同一个 Pod 触发 SIGTERM（delete 默认等对象消失，顺便量出所需时长）
START=$(date +%s)
kubectl -n cubestack-system delete pod "$POD"
END=$(date +%s)

# 收起后台任务：下载已被切断，日志跟随与转发也一并停掉
wait "$DL_PID" || true
kill "$LOGS_PID" "$PF_PID" 2>/dev/null
wait "$LOGS_PID" 2>/dev/null || true
wait "$PF_PID" 2>/dev/null || true
echo "delete to pod gone: $((END - START))s"
grep -F '"shutting down"' /tmp/verify-logs.out
wc -c "$OUT"
```

期望：日志出现 `"shutting down"`；后台下载在 ≤ 30s（shutdown deadline）内被切断（最终字节数
远小于整文件 256 MiB）；`delete to pod gone` 的秒数应为正数且小于终止宽限期。

**时序约束**：二进制自己的 drain 已经由 `Shutdown` 的 30s context 封顶（`cmd/cubestack-api/main.go`），
这就是 wait 的上界，不需要再加别的时间项。`ReadHeaderTimeout(10s)` 不算进这个上界，它只是给
drain 留的余量。Kubernetes 默认的终止宽限期恰好也是 30s，SIGKILL 会在 drain 截止的同一刻到达，
drain 来不及收尾——所以 chart 显式设成 `40s`（30s 上界 + 10s 余量）。若日后调大二进制里的
deadline，本值要同步调大。

## 10. 清理

```bash
# §9 删掉了一个 Pod，先等 Deployment 把副本补回来，再重新取一个可调试的 Pod 名
kubectl -n cubestack-system rollout status deploy/cubestack-api --timeout=180s
FSAPI_POD=$(kubectl -n cubestack-system get pod -l app.kubernetes.io/name=cubestack-api \
  -o jsonpath='{.items[0].metadata.name}')

# 先清掉本次运行在租户空间里留下的探针目录（整个 $DIR 一起删，绝不动空间根的其他文件）。
# 只有 §6 里 mkdir 成功过（DIR_CREATED=1）才删：同名目录可能是别人早已建好的，不能替它清掉。
# ${REL:?} 与 ${DIR:?} 兜底：任一为空则命令不执行，避免退化成 rm -rf /cephfs
if [ "${DIR_CREATED:-}" = 1 ]; then
  kubectl -n cubestack-system debug -i "pod/$FSAPI_POD" \
    --image=busybox:1.36 --profile=general --custom=/tmp/fsapi-debug.json \
    -- sh -c "rm -rf '/cephfs${REL:?}/${DIR:?}'"
else
  echo "跳过清理：$DIR 不是本次运行创建的"
fi
helm uninstall cubestack-api -n cubestack-system
```

chart 没有给这两个对象加 `helm.sh/resource-policy: keep`，所以 `helm uninstall` 会连同它渲染出的
PV 和 PVC 一起删掉。`Retain` 保护的不是这两个对象，而是 CephFS 子卷：PV 消失时 CSI 不会回收数据。
这正是静态卷"访问通道而非数据容器"的语义——数据留在 CephFS，重新安装会按同一份静态卷定义重建
PV/PVC，空间照常可见，无需任何手工步骤。

只有在上一次运行留下了对象、本次 `uninstall` 没带走时才需要手动清一次：

```bash
kubectl -n cubestack-system delete pvc cubestack-api-cephfs --ignore-not-found
kubectl delete pv cubestack-api-cephfs --ignore-not-found
```

探针文件（`big.bin`、`own-*.txt`、`big.txt`、`bin.dat`、`link-out`、`link-in`）都在 `$DIR` 下，
上面那条 `rm -rf` 一次清掉；§3 在父目录写的 `.probe` 当场就删了。§4/§9 下载时写在工作站本地的
`/tmp/cubestack-verify-download-*` 与 `/tmp/verify-download-*.bin` 在集群之外，按需自行删除即可。

注意：这批对象在 operator 接管后由 keepKinds 保护（cubestack-operator#385），手工删会被它重建；
本地 `helm uninstall`（operator 未接管时）不受该保护，才需要上面的手动清理。

## 11. 上线前

本次实现**不包含**以下两项，它们只记录在 suanova/cubestack#597，不要在这里实现：

1. **内部认证**：BFF ↔ 文件服务的共享密钥 Bearer。没有它，任何能连上 Service 的 Pod 报出
   namespace/PVC 名就能读任意租户数据——这也是第 8 节的 NetworkPolicy 是当前唯一边界的原因。
2. **受限 CephX 用户**：`mds allow rw path=/volumes/csi`，写进静态 PV 的 `nodeStageSecretRef`，
   并验证跨子卷不可达。现在用的是 `rook-csi-cephfs-node`，对整个 CephFS 有效（第 3 节已证）。
