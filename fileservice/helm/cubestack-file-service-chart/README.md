# cubestack-file-service-chart

数据空间文件服务的 chart。渲染 Deployment（常驻、默认 2 副本）、ClusterIP Service、
ServiceAccount 与只读 ClusterRole（PVC/PV `get`）、入站 NetworkPolicy，以及**静态管理
卷**（指向已批准的 CephFS 父目录）。

`staticVolume.monitors` 必填：静态 CSI 卷不会从 StorageClass 继承 mon 地址，缺了它渲染
直接失败（`helm template` / `helm lint` 都会报错，而不是生成一个残缺的 PV）。

```bash
helm install cubestack-file-service fileservice/helm/cubestack-file-service-chart \
  -n cubestack-system --create-namespace \
  --set staticVolume.monitors=10.66.3.46:6789,10.66.3.47:6789
```

mon 地址来自 `kubectl -n rook-ceph get cm rook-ceph-mon-endpoints -o jsonpath='{.data.data}'`。

## 值

| 键 | 说明 | 默认 |
|-|-|-|
| `staticVolume.*` | 静态管理卷（PV+PVC）；`monitors` 必填 | 见 values.yaml |
| `storage.*` | 挂载路径与前缀、CephFS/CSI 名、缓存与各项上限 | 见 values.yaml |
| `logLevel` | `error` \| `warn` \| `info` \| `debug` | `info` |
| `port` | API 端口（containerPort / Service / 探针 / NetworkPolicy 同源） | `8080` |
| `networkPolicy.portalName` | 唯一允许入站的 Portal 标签 `app.kubernetes.io/name` | `cubestack-portal` |

`image.registry`、`image.repository`、`image.tag`、`image.pullPolicy`、`replicaCount`、
`nodeSelector`、`tolerations`、`affinity` 由 operator catalog 的 `globalInjection` 写入。
