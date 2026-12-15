# 写路径的实测探针

设计 §8（revision 261）要求上传的提交方式**必须实测**文件系统支持，并明确禁止"先检查不存在、
再普通覆盖 rename"。这三个探针就是那一步的产物：它们决定了实现用哪种提交原语。

## 怎么跑

在**装了 CephFS 客户端、且能看到文件服务那份挂载**的节点上跑。最省事的目标是文件服务自己的
静态卷 global mount（与服务进程看到的是同一份 CephFS）：

```bash
# 文件服务自己的静态卷挂载：设备名以 :/volumes/csi 结尾的那一条（挂载点不是 /volumes/csi）
awk '$3 == "ceph" && $1 ~ /:\/volumes\/csi$/ {print $2; exit}' /proc/mounts
grep ceph /proc/mounts   # 候选都在这儿；挑错也不会静默跑错文件系统，见下

MOUNT=<上面那条命令的输出>
sudo python3 renameat2-probe.py "$MOUNT"   # 12 项，实测 8 通过
sudo python3 link-probe.py "$MOUNT"        # 12 项，实测全通过
go build -o /tmp/dsprobe root-write-probe.go && sudo /tmp/dsprobe "$MOUNT"   # 25 项，实测全通过
```

三个探针都会**先校验参数是 CephFS 上的目录**（查 `/proc/mounts` 的 fstype 必须是 `ceph`），
不是就直接退出——否则一个空参数会去量当前目录所在的文件系统，还照样打印"全部通过"，
那就成了关于错误对象的证据。

`root-write-probe.go` 带 `//go:build ignore`：它是一段独立程序，按文件名构建/运行即可
（`go build ... root-write-probe.go`），但不进 `go build ./...`、`go vet` 和 lint 的包集合——
这正是 Go 里放"树内程序"的惯用法。它以 root 运行（`sudo`），因为要验证 `Chown(1000,1000)`。

三个脚本都在目标目录下自建一个带时间戳的探针目录，结束前删除它，不碰空间里的其他文件。

## 实测结果（2026-12-14，zj-vm-1 的 cubestack，CephFS 内核客户端 5.15.0-208，Rook CSI v1.21.1）

| 结论 | 证据 |
|-|-|
| **`renameat2(RENAME_NOREPLACE)` 不可用** | 目标已存在 → `EEXIST`（VFS 通用检查，未到文件系统）；**目标不存在（真正要改名的路径，含提交用的空名字）→ `EINVAL`**；`RENAME_EXCHANGE` → `EINVAL`（该客户端只注册了 `.rename`，没有 `rename2`）。12 项里 **4 项失败**：空名字上的 NOREPLACE 改名、以及两次"把临时文件提交到空名字"——都是 EINVAL |
| **`link()` 可用，且正是需要的原语** | 12/12 通过：空闲目标 ok 且目标就是临时文件的 inode、`unlink` 后 nlink 回到 1；已存在目标 → `EEXIST` 且原文件未动、临时文件留下待清理；目录源 → `EPERM`；跨目录（同一 fs）ok |
| **Go 层原语全部成立** | 25/25 通过：`Root.Mkdir`/`OpenFile(O_EXCL)`/`flock(LOCK_EX\|LOCK_NB)`（含第二次 open 拿不到锁 → `EWOULDBLOCK`）/`fd.Sync`/`fd.Chown`/`fd.Chmod`/`Root.Link`/`Root.Remove`/`Root.Rename`/越界 `../` 被拒 |

据此，上传的提交是 **`link(temp, target)` + `unlink(temp)`**：要么拿到名字、要么以 `EEXIST` 失败，
绝不替换已存在的文件。目录改名没有这条原子保证（`link` 拒绝目录、`RENAME_NOREPLACE` 不可用），
所以它先检查、再 `rename`，把那个微秒级窗口写在代码注释里。
