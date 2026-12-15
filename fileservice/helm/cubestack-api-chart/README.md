# cubestack-api-chart

CubeStack 内部 API 服务的 chart（当前承载数据空间文件 API）。渲染 Deployment（常驻、默认 2 副本）、ClusterIP Service、
ServiceAccount 与只读 ClusterRole（PVC/PV `get`）、入站 NetworkPolicy，以及**静态管理
卷**（指向已批准的 CephFS 父目录）。

静态管理 PV 不写 `monitors`：Ceph monitor 由 `volumeAttributes.clusterID` 在集群的 CSI
配置里解析（Rook 下发 `rook-ceph/ceph-csi-config` 的 `config.json`，按 clusterID 映射 mon
列表）。`staticVolume.clusterID` 默认 `rook-ceph`，必须与那份配置的 key 同值。

```bash
helm install cubestack-api fileservice/helm/cubestack-api-chart \
  -n cubestack-system --create-namespace
```

## 值

| 键 | 说明 | 默认 |
|-|-|-|
| `staticVolume.*` | 静态管理卷（PV+PVC） | 见 values.yaml |
| `staticVolume.enabled` | `false` 时不渲染任何 PV/PVC，`staticVolume.name` 指向的 PVC 必须已在 `.Values.namespace` 中存在（Deployment 的 `claimName` 引用是无条件的） | `true` |
| `terminationGracePeriodSeconds` | Pod 终止宽限期；须 ≥ 二进制的 shutdown deadline(30s) + ReadHeaderTimeout(10s) | `40` |
| `storage.*` | 挂载路径与前缀、CephFS/CSI 名、缓存与各项上限 | 见 values.yaml |
| `logLevel` | `error` \| `warn` \| `info` \| `debug` | `info` |
| `port` | API 端口（containerPort / Service / 探针 / NetworkPolicy 同源） | `8080` |
| `networkPolicy.portalName` | 唯一允许入站的 Portal 标签 `app.kubernetes.io/name` | `cubestack-portal` |

`image.registry`、`image.repository`、`image.tag`、`image.pullPolicy`、`replicaCount`、
`nodeSelector`、`tolerations`、`affinity` 由 operator catalog 的 `globalInjection` 写入。
