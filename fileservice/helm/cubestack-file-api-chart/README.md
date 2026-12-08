# cubestack-file-api-chart

数据空间文件服务的 chart。渲染 Deployment（常驻、默认 2 副本）、ClusterIP Service、
ServiceAccount 与只读 ClusterRole（PVC/PV `get`）、入站 NetworkPolicy，以及**静态管理
卷**（指向已批准的 CephFS 父目录）。

`staticVolume.monitors` 必填：静态 CSI 卷不会从 StorageClass 继承 mon 地址，缺了它
`helm template` 与 `helm install` 直接失败，而不是生成一个残缺的 PV。`helm lint` 不会
拦住它——fail 只记在 INFO 日志里，退出码仍是 0，别把 lint 当成这道校验。

```bash
helm install cubestack-file-api fileservice/helm/cubestack-file-api-chart \
  -n cubestack-system --create-namespace \
  --set-json 'staticVolume.monitors="192.0.2.10:6789,192.0.2.11:6789"'
```

用 `--set-json`（而非 `--set`）传 mon 列表：`--set` 按逗号切分，多个 mon 会报
`key "11:6789" has no value`。示例里的 `192.0.2.x` 是 RFC 5737 文档地址，替换成目标集群
自己的 monitor 地址。

mon 地址来自 `kubectl -n rook-ceph get cm rook-ceph-mon-endpoints -o jsonpath='{.data.data}'`。

## 值

| 键 | 说明 | 默认 |
|-|-|-|
| `staticVolume.*` | 静态管理卷（PV+PVC）；`monitors` 必填 | 见 values.yaml |
| `staticVolume.enabled` | `false` 时不渲染任何 PV/PVC，`staticVolume.name` 指向的 PVC 必须已在 `.Values.namespace` 中存在（Deployment 的 `claimName` 引用是无条件的） | `true` |
| `terminationGracePeriodSeconds` | Pod 终止宽限期；须 ≥ 二进制的 shutdown deadline(30s) + ReadHeaderTimeout(10s) | `40` |
| `storage.*` | 挂载路径与前缀、CephFS/CSI 名、缓存与各项上限 | 见 values.yaml |
| `logLevel` | `error` \| `warn` \| `info` \| `debug` | `info` |
| `port` | API 端口（containerPort / Service / 探针 / NetworkPolicy 同源） | `8080` |
| `networkPolicy.portalName` | 唯一允许入站的 Portal 标签 `app.kubernetes.io/name` | `cubestack-portal` |

`image.registry`、`image.repository`、`image.tag`、`image.pullPolicy`、`replicaCount`、
`nodeSelector`、`tolerations`、`affinity` 由 operator catalog 的 `globalInjection` 写入。
