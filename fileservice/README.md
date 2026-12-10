# cubestack-file-api

数据空间（DataSpace）的文件服务：常驻多副本，挂载批准的 CephFS 父目录，按
`PVC → PV → subvolumePath` 解析各空间目录，向 Portal 的 BFF 提供内部文件 API。

当前实现的是只读能力：目录列表、文本预览、文件下载与目录 ZIP 打包。
上传与写操作在设计范围内，交付顺序另行确定；内部认证、受限 CephX 凭据见 issue #597 的
Tasks（标"上线前"）。

## 环境变量

| 变量 | 默认 | 说明 |
|-|-|-|
| `FILE_SERVICE_LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `FILE_SERVICE_MOUNT_ROOT` | `/cephfs` | 静态管理 PVC 在容器内的挂载点 |
| `FILE_SERVICE_ROOT_PATH_PREFIX` | `/volumes/csi` | 批准的 CephFS 父目录前缀 |
| `FILE_SERVICE_FS_NAME` | `cephfs` | 必须匹配 PV 的 `volumeAttributes.fsName` |
| `FILE_SERVICE_CSI_DRIVER` | `rook-ceph.cephfs.csi.ceph.com` | 必须匹配 PV 的 CSI driver |
| `FILE_SERVICE_CACHE_TTL` | `30s` | 目录缓存有效期 |
| `FILE_SERVICE_CACHE_SIZE` | `1024` | 缓存条目上限（LRU） |
| `FILE_SERVICE_PREVIEW_MAX_BYTES` | `1048576` | 文本预览上限 |
| `FILE_SERVICE_MAX_DIR_ENTRIES` | `5000` | 单目录一页返回的条目上限 |
| `FILE_SERVICE_MAX_DIR_SCAN` | `50000` | **单个目录**一次列表时最多扫描的条目数（内存与工作的界）。它是**按目录**计的：目录打包要跨多个目录，整趟扫描总量会超过这个值，整包的条目上限另由 `FILE_SERVICE_MAX_ZIP_ENTRIES` 界定 |
| `FILE_SERVICE_MAX_DIR_DEPTH` | `8` | 目录打包深度上限 |
| `FILE_SERVICE_MAX_ZIP_ENTRIES` | `50000` | 单次目录 ZIP 打包的**整包**条目上限，超限即中断 |
| `FILE_SERVICE_MAX_CONCURRENT` | `8` | 每副本同时处理的请求数上限 |
| `FILE_SERVICE_OP_TIMEOUT` | `30s` | 单次**操作**（解析、列表）的处理上限。列表的 deadline 在批次之间检查（协作式），不是每次文件系统调用都检查。它**不**覆盖整个请求：流式下载与目录打包跑在连接上下文中、不受它约束；预览也不读这个 deadline（`store.Preview` 不接 context），一次读数由 `FILE_SERVICE_PREVIEW_MAX_BYTES` 兜底；等待并发槽的时间由服务端独立的 admission 超时（默认 5s）界定，也不计入这里 |
| `FILE_SERVICE_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |

## 本地跑

```bash
make build
make test

# 手动跑二进制时才需要挂载点
FILE_SERVICE_MOUNT_ROOT=/tmp/cephfs ./bin/file-api
```

单元测试用临时目录假装挂载点，不读 `FILE_SERVICE_MOUNT_ROOT`；真机验证见
`docs/verify-on-cluster.md`。
