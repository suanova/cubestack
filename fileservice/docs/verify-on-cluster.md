# 在真集群验证文件服务（只读链路）

在 operator 的 catalog 条目（cubestack-operator#385）落地之前，用本地 chart 直接装一次即可
验证整条只读链路。先在 10.66.3.x 那套（KubeVirt + Rook Ceph）上做，它已有 CephFS 与
`/volumes/csi` 前缀。

运行镜像基于 distroless（只有二进制的静态镜像，没有 shell / curl / ls / stat），所以**不能
直接 exec 进服务 Pod 敲命令**。需要动文件和发请求的步骤统一用一个辅助 Pod：它挂同一个静态
PVC、且带 Portal 的标签以便通过 NetworkPolicy。下面的 `$DBG` 即该 Pod。

哪些步骤本地能做、哪些必须上集群：

| 章节 | 本地 | 集群 |
|-|-|-|
| 0 本地预检 | ✅ | |
| 1 前提 | | ✅（`mon` 提取要能连集群） |
| 2 安装 | | ✅ |
| 3 静态卷可读写 | | ✅ |
| 4 内部 API | | ✅ |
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
cd fileservice
helm lint helm/cubestack-file-service-chart
make helm-template >/dev/null && echo "render ok"
helm template cubestack-file-service helm/cubestack-file-service-chart \
  --set-json 'staticVolume.monitors="10.66.3.46:6789,10.66.3.47:6789"' \
  | grep -B2 -A2 terminationGracePeriodSeconds
```

期望：`helm lint` 无 error；渲染成功；`terminationGracePeriodSeconds` 出现在 Deployment 的
`spec.template.spec` 下，值为 `40`。

## 1. 前提

```bash
export KUBECONFIG=~/tmp/vms.config
NS_SVC=cubestack-system
SVC=http://cubestack-file-service.cubestack-system.svc
```

镜像可拉：要么把镜像推进集群内置 registry，要么让 chart 指向 Harbor 的 tag：

```bash
# 二选一
--set image.registry=<集群内置 registry> --set image.repository=<repo> --set image.tag=<tag>
--set image.registry=harbor.isuanova.com --set image.tag=sha-<7>
```

mon 地址：Rook 把 monitor 记成 `g=10.66.3.43:6789,f=…` 这种带字母前缀的形式存在
`rook-ceph-mon-endpoints` ConfigMap 里；CSI driver **不接受**字母前缀，必须去掉。下面这条
命令产出干净的 `host:port,host:port` 列表：

```bash
kubectl -n rook-ceph get cm rook-ceph-mon-endpoints -o jsonpath='{.data.data}' \
  | tr ',' '\n' | cut -d= -f2 | paste -sd, -
```

把它的输出原样传给 `--set-json staticVolume.monitors=…`。

## 2. 安装

用 `--set-json` 传 mon 列表（`--set` 会按逗号切分，多 mon 集群会报 `key "…" has no value`）；
值是一个 JSON 字符串，所以里面的逗号得以保留：

```bash
helm install cubestack-file-service fileservice/helm/cubestack-file-service-chart \
  -n cubestack-system --create-namespace \
  --set-json 'staticVolume.monitors="10.66.3.46:6789,10.66.3.47:6789"' \
  --set image.tag=sha-<7>

kubectl -n cubestack-system rollout status deploy/cubestack-file-service --timeout=180s
kubectl -n cubestack-system get pv,pvc -l app.kubernetes.io/name=cubestack-file-service
```

期望：

- Pod **2/2 Running 且 Ready**（`replicaCount: 2`）；
- PV/PVC 都是 **`Bound`**；
- PV 的 `persistentVolumeReclaimPolicy` 为 **`Retain`**、`storageClassName` 为**空字符串**。

`--set-json` 与上面的 mon 提取命令是 chart README 现在文档化的形式；`helm lint` 不会因为缺
`monitors` 而报错（fail 只记在 INFO 日志、退出码仍是 0），别把 lint 当成这道校验。

## 3. 静态卷可读写

建辅助 Pod（挂同一个静态 PVC，带 Portal 标签以便通过 NetworkPolicy）：

```bash
kubectl -n cubestack-system apply -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata:
  name: fs-verify
  namespace: cubestack-system
  labels:
    # 伪装成 Portal：NetworkPolicy 只放行带该标签的 Pod，内部 API 那几步要靠它通过
    app.kubernetes.io/name: cubestack-portal
spec:
  restartPolicy: Never
  securityContext:
    runAsUser: 0
  containers:
    - name: shell
      # alpine 版 curl，含 sh / ls / touch / stat / curl；换成集群可达的同功能镜像亦可
      image: curlimages/curl
      command: ["sh", "-c", "sleep 86400"]
      volumeMounts:
        - name: cephfs-parent
          mountPath: /cephfs
  volumes:
    - name: cephfs-parent
      persistentVolumeClaim:
        claimName: cubestack-file-service-cephfs
YAML

DBG=fs-verify
kubectl -n cubestack-system wait --for=condition=Ready pod/$DBG --timeout=120s
```

列出挂载的父目录，再写一次探针文件并删掉：

```bash
kubectl -n cubestack-system exec $DBG -- ls -la /cephfs | head
kubectl -n cubestack-system exec $DBG -- sh -c 'touch /cephfs/.probe && ls -l /cephfs/.probe && rm /cephfs/.probe'
```

期望：能看到各子卷目录；`touch` / `ls` / `rm` 全部成功。

**这一步同时说明凭据范围很大**：静态 PV 用的是 `rook-csi-cephfs-node`（整个 CephFS 的节点
凭据），对 `/volumes/csi` 前缀可写——受限 CephX 用户是"上线前"的事，见第 11 节。

## 4. 内部 API

挑一个真实的受管 PVC：必须是带 `ai.cubestack.io/data-space=true` 标签且 `Bound` 的：

```bash
NS=research-a; NAME=data-7c91f2
UID=$(kubectl -n $NS get pvc $NAME -o jsonpath='{.metadata.uid}')
```

**每次请求都必须带 `X-PVC-UID` header。** 三个端点在同一个前缀下：

```bash
P="$SVC/internal/v1/namespaces/$NS/pvcs/$NAME"

# file-access：解析 + 打开空间根，返回 {"state":"Ready"}
kubectl -n cubestack-system exec $DBG -- curl -sS -H "X-PVC-UID: $UID" "$P/file-access"; echo

# files：列目录
kubectl -n cubestack-system exec $DBG -- curl -sS -H "X-PVC-UID: $UID" "$P/files?path=.&limit=2"; echo

# preview：文本预览（Content-Type: text/plain; charset=utf-8）
kubectl -n cubestack-system exec $DBG -- curl -sS -H "X-PVC-UID: $UID" "$P/preview?path=README.md"; echo

# download：流式下载（文件 octet-stream，目录 application/zip）
kubectl -n cubestack-system exec $DBG -- curl -sS -D - -o /dev/null -H "X-PVC-UID: $UID" "$P/download?path=README.md"
```

期望：`file-access` 返回 `{"state":"Ready"}`；列表里**不出现** `.meta`、也不出现裸的 uuid
目录（解析必须落到 `subvolumePath` 指向的数据根）。

### 分页

`files` 的两个参数：

- `path`：相对空间根的路径，`.` 表示根；
- `limit`：本页最多返回多少条，必须是正整数，超过 `maxDirEntries`（默认 5000）会被钳到上限；
- `after`：**不透明游标**（base64url、无填充），语义是"严格大于上一页 `nextCursor` 指向的
  条目名"。从上一页响应的 `nextCursor` 原样取来即可。

```bash
# 第一页（limit=2 以便在小目录上也能翻页）
kubectl -n cubestack-system exec $DBG -- curl -sS -H "X-PVC-UID: $UID" "$P/files?path=.&limit=2"; echo
# 从上面的响应里复制 nextCursor，作为下一页的 after
NEXT=<粘贴上一页的 nextCursor>
kubectl -n cubestack-system exec $DBG -- curl -sS -H "X-PVC-UID: $UID" "$P/files?path=.&limit=2&after=$NEXT"; echo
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
- 响应带 `Cache-Control: no-store`。

## 5. 数据一致性

比对服务解析出的空间根 inode 与业务 Pod 看到的挂载根 inode，二者必须相同：

```bash
PV=$(kubectl -n $NS get pvc $NAME -o jsonpath='{.spec.volumeName}')
# PV 记录的、ceph-csi 实际供应的子卷路径，例如 /volumes/csi/.../...
SUB=$(kubectl get pv $PV -o jsonpath='{.spec.csi.volumeAttributes.subvolumePath}')
REL=${SUB#/volumes/csi}          # 去掉 /volumes/csi 前缀，得到容器内 /cephfs 下的相对路径

# 文件服务侧解析出的空间根（经同一 CephFS 挂载取 inode）
kubectl -n cubestack-system exec $DBG -- stat -c '%i' "/cephfs$REL"

# 业务 Pod 里同一 PVC 的挂载根
kubectl -n $NS exec <业务pod> -- stat -c '%i' <挂载点>
```

期望：两个 inode 相同。inode 是 CephFS 的属性，任何客户端挂载看到的都一致，所以用辅助 Pod
的挂载代表服务解析出的根即可。这条验证的是"解析用的是 `subvolumePath` 指向的数据根，而不是
猜出来的名字"。

## 6. 拒绝场景

错误响应体是 `{"code":…,"message":…}`。每条都要看到预期的状态码与 code：

| 场景 | 请求 | 期望 |
|-|-|-|
| 不带 `X-PVC-UID` | `GET $P/files?path=.`（无 header） | 400 `INVALID_PATH` |
| 路径穿越 | `GET $P/files?path=../../etc/passwd` | 400 `INVALID_PATH` |
| UID 与真实 PVC 不符 | `-H "X-PVC-UID: <别的 UID>"` | 409 `PVC_UID_MISMATCH` |
| PVC 无 `data-space` 标签 | 对一个无标签的 PVC 请求 | 404 `NOT_A_DATA_SPACE` |
| PVC 处于 Terminating | 删受管 PVC 后立刻请求 | 409 `DATA_SPACE_DELETING` |
| 空间内指向外部的符号链接 | `?path=<link>` | 400 `INVALID_PATH` |
| 超过预览上限的文本 | 预览 > `previewMaxBytes`（默认 1 MiB）的文件 | 413 `FILE_TOO_LARGE` |
| 二进制文件预览 | 预览非 UTF-8 文件 | 415 `PREVIEW_UNSUPPORTED_TYPE` |
| 非法游标 | `?after=***`（非 base64url） | 400 `INVALID_CURSOR` |

示例（`-w` 打印状态码便于核对）：

```bash
# 缺 header → 400 INVALID_PATH
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' "$P/files?path=."
# 穿越 → 400 INVALID_PATH
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/files?path=../../etc/passwd"
# UID 不符 → 409 PVC_UID_MISMATCH
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: 00000000-0000-0000-0000-000000000000" "$P/files?path=."
# 非法游标 → 400 INVALID_CURSOR
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/files?path=.&after=***"
```

符号链接、超限文本、二进制文件需要先在空间里造出来（辅助 Pod 内）：

```bash
kubectl -n cubestack-system exec $DBG -- sh -c "
  ln -s /etc/passwd /cephfs$REL/link-out
  yes | head -c $((2*1024*1024)) > /cephfs$REL/big.txt        # > 1 MiB 文本
  printf 'a\0b' > /cephfs$REL/bin.dat                        # 含 NUL，非 UTF-8
"
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/preview?path=link-out"   # 400 INVALID_PATH
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/preview?path=big.txt"    # 413 FILE_TOO_LARGE
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/preview?path=bin.dat"    # 415 PREVIEW_UNSUPPORTED_TYPE
```

"PVC 无标签"和"Terminating"用可丢弃的 PVC 验证；Terminating 一条天生有竞态——要在 PVC 对象
消失前把请求发出去，对象一旦没了就变成 404。

## 7. 权限接地

服务**以 root 运行**，因为空间里的文件可能属 `1000:1000`（容器身份）或 `107:107`（VM
virtiofs 身份）。这是只有真集群才能证明的设计假设：两种属主各读一个文件都成功。

```bash
# 在空间里造两个探针，分别 chown 到两种属主
kubectl -n cubestack-system exec $DBG -- sh -c "
  echo hello-1000 > /cephfs$REL/own-1000.txt && chown 1000:1000 /cephfs$REL/own-1000.txt
  echo hello-107  > /cephfs$REL/own-107.txt  && chown 107:107   /cephfs$REL/own-107.txt
  ls -ln /cephfs$REL/own-1000.txt /cephfs$REL/own-107.txt
"

# 经服务（root 进程）读这两个文件
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/preview?path=own-1000.txt"
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' -H "X-PVC-UID: $UID" "$P/preview?path=own-107.txt"
```

期望：`ls -ln` 显示属主分别为 `1000:1000` 与 `107:107`；两次 `preview` 都返回 200 且 body 为
`hello-1000` / `hello-107`。读完删掉探针。

（读的是**服务进程**的身份，所以走 API 而不是在辅助 Pod 里 `cat`——后者只证明凭据，证明不了
进程身份。）

## 8. 网络边界

一期没有内部认证，**入站 NetworkPolicy 是唯一的边界**。从命名空间外的 Pod 调同一个 Service
必须超时或被拒：

```bash
kubectl -n default run probe --rm -it --image=curlimages/curl --restart=Never -- \
  curl -sS -m 5 "$SVC/healthz"; echo "exit=$?"
```

期望：超时（`exit=28`）或连接被拒（`exit=7`）。**若能通，立即停下先修 NetworkPolicy，别继续**
——一期的隔离全靠它。

正向对照：在 `cubestack-system` 里、带 Portal 标签的辅助 Pod（`$DBG`）应能拿到 200：

```bash
kubectl -n cubestack-system exec $DBG -- curl -sS -w '\n%{http_code}\n' "$SVC/healthz"
kubectl -n cubestack-system get networkpolicy cubestack-file-service -o yaml
```

## 9. 优雅退出

在大文件下载流式进行时给服务进程发 SIGTERM：进程必须在**有界的**等待后退出，下载被切断。
由于镜像没有 shell，用删除 Pod 来触发 kubelet 发 SIGTERM：

```bash
# 造一个大文件（256 MiB）
kubectl -n cubestack-system exec $DBG -- sh -c 'dd if=/dev/zero of=/cephfs'"$REL"'/big.bin bs=1M count=256'

# 终端 A：限速下载，观察是否被切断（--limit-rate 让传输持续足够久）
kubectl -n cubestack-system exec $DBG -- curl -sS --limit-rate 1m -o /dev/null \
  -w '%{http_code} %{size_download}\n' -H "X-PVC-UID: $UID" "$P/download?path=big.bin"

# 终端 B：先跟随日志，再删 Pod 触发 SIGTERM
kubectl -n cubestack-system logs -f -l app.kubernetes.io/name=cubestack-file-service
POD=$(kubectl -n cubestack-system get pod -l app.kubernetes.io/name=cubestack-file-service \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n cubestack-system delete pod "$POD"
```

期望：日志出现 `"shutting down"`；终端 A 的下载在 ≤ 30s（shutdown deadline）内被切断
（`size_download` 明显小于整文件，curl 非 0 退出）。记录从 `delete` 到 Pod 消失的时长：应为
正数且小于终止宽限期。

**时序约束**：Pod 的 `terminationGracePeriodSeconds` 必须 **≥ shutdown deadline(30s，见
`cmd/file-service/main.go`) + ReadHeaderTimeout(10s) = 40s**。默认不设时 Kubernetes 取 30s，
SIGKILL 恰好在 drain 截止的同一刻到达，drain 永远完不成——这正是 chart 现在显式设为 `40s` 的
原因。若日后调大二进制里的 deadline，本值要同步调大。

## 10. 清理

```bash
kubectl -n cubestack-system delete pod fs-verify --ignore-not-found
helm uninstall cubestack-file-service -n cubestack-system
kubectl -n cubestack-system delete pvc cubestack-file-service-cephfs
kubectl delete pv cubestack-file-service-cephfs
```

PV 是 `Retain`，`helm uninstall` **不会**删它，必须手动删。探针文件（`.probe`、`big.bin`、
`own-*.txt`、`big.txt`、`bin.dat`、`link-out`）请在删辅助 Pod 前顺手清掉。

注意：这批对象在 operator 接管后由 `keepKinds` 保护（cubestack-operator#385）；本地
`helm uninstall` 不受该保护，所以清理要手动做完。

## 11. 上线前

本次实现**不包含**以下两项，它们只记录在 suanova/cubestack#597，不要在这里实现：

1. **内部认证**：BFF ↔ 文件服务的共享密钥 Bearer。没有它，任何能连上 Service 的 Pod 报出
   namespace/PVC 名就能读任意租户数据——这也是第 8 节的 NetworkPolicy 是当前唯一边界的原因。
2. **受限 CephX 用户**：`mds allow rw path=/volumes/csi`，写进静态 PV 的 `nodeStageSecretRef`，
   并验证跨子卷不可达。现在用的是 `rook-csi-cephfs-node`，对整个 CephFS 有效（第 3 节已证）。
