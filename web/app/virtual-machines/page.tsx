"use client";

// Virtualization module, rebuilt on the CubeStack interactive-design prototype's
// .vm-* layout: the node/instance map with resource meters and attention list,
// the ranked usage view, migration ledger, settings, image catalog, instance
// browser and the resource ledgers (templates, instance types, preferences,
// bootable volumes, migration policies, checkups). Everything is a local
// preview (no cluster VirtualMachine CRs are read or written), as in the design.

import { useEffect, useMemo, useState, type ReactNode } from "react";

import { Icon, type UiIconName } from "@/components/ui/Icon";
import { useI18n } from "@/lib/i18n";
import { initialVMs, type VmStatus } from "@/lib/vmSeed";

type Section =
  | "overview"
  | "catalog"
  | "vms"
  | "templates"
  | "instanceTypes"
  | "preferences"
  | "volumes"
  | "policies"
  | "checkups";
type OverviewTab = "overview" | "usage" | "migrations" | "settings";
type ResourceKey = "templates" | "instanceTypes" | "preferences" | "volumes" | "policies" | "checkups";

type VM = {
  name: string;
  namespace: string;
  os: string;
  status: VmStatus;
  cpu: number;
  memory: number;
  disk: number;
  node: string;
  ip: string;
  age: string;
  created?: number;
  source?: string;
  preset?: string;
  storage?: string;
};

type ResRow = {
  name: string;
  ns: string;
  status: string;
  note?: string;
  os?: string;
  cpu?: number;
  memory?: number;
  disk?: number;
  firmware?: string;
  mode?: string;
  subject?: string;
  stamp?: string;
  source?: string;
  preset?: string;
};

type Migration = { name: string; from: string; to: string; status: "Migrating" | "Scheduled" | "Completed" | "Cancelled" };

const UBU = "Ubuntu 24.04";
const WIN = "Windows 11";
const RHEL = "Red Hat Enterprise Linux 9";
const FED = "Fedora 41";

const CATALOG: { vendor: string; os: string; desc: string; descEn: string; tone: string }[] = [
  { vendor: "Ubuntu", os: UBU, desc: "通用服务器、云原生应用及开发环境", descEn: "General-purpose servers, cloud-native apps and dev", tone: "#e95220" },
  { vendor: "Windows", os: WIN, desc: "桌面开发、办公与 Windows 应用", descEn: "Desktop development, office and Windows apps", tone: "#1684eb" },
  { vendor: "Red Hat", os: RHEL, desc: "适用于企业级生产服务", descEn: "For enterprise production services", tone: "#d22f3e" },
  { vendor: "Fedora", os: FED, desc: "新版本软件测试及桌面开发", descEn: "Early-access software testing and desktop", tone: "#345598" },
  { vendor: "CentOS", os: "CentOS Stream 9", desc: "适配 RHEL 生态的滚动发行版", descEn: "Rolling release compatible with RHEL", tone: "#8a47ba" },
  { vendor: "Rocky Linux", os: "Rocky Linux 9", desc: "长期支持的企业级 Linux 发行版", descEn: "Long-term enterprise Linux distribution", tone: "#2b60c1" },
];

const NODES = ["worker-gpu-01", "worker-02", "worker-03", "worker-01", "worker-04"];
const NAMESPACES = ["engineering", "data-platform", "sandbox"];
const CPU_CAP = 96;
const MEM_CAP = 256;

const STATE: Record<string, [string, string, string]> = {
  Running: ["运行中", "Running", "green"],
  Stopped: ["已停止", "Stopped", "gray"],
  Starting: ["启动中", "Starting", "orange"],
  Error: ["异常", "Error", "red"],
  Ready: ["已就绪", "Ready", "green"],
  Draft: ["草稿", "Draft", "gray"],
  Cluster: ["集群级", "Cluster", "blue"],
  Importing: ["导入中 68%", "Importing 68%", "orange"],
  Enabled: ["已启用", "Enabled", "green"],
  Paused: ["已暂停", "Paused", "gray"],
  Passed: ["通过", "Passed", "green"],
  Review: ["需检查", "Needs review", "orange"],
  Scheduled: ["待调度", "Scheduled", "orange"],
  Completed: ["已完成", "Completed", "green"],
  Migrating: ["迁移中 72%", "Migrating 72%", "blue"],
  Cancelled: ["已取消", "Cancelled", "gray"],
};

const META: Record<Section, { zh: string; en: string; subZh: string; subEn: string; actionZh?: string; actionEn?: string; glyph?: UiIconName; fieldZh?: string; fieldEn?: string; ledgerGlyph?: UiIconName }> = {
  overview: { zh: "虚拟化总览", en: "Virtualization overview", subZh: "查看虚拟机运行状态、资源分配与迁移进度。", subEn: "View VM status, resource allocation and migration progress." },
  catalog: { zh: "镜像目录", en: "Image catalog", subZh: "选择操作系统，也可以通过镜像地址、已有卷或本地文件创建虚拟机。", subEn: "Choose an operating system, or create a VM from an image URL, existing volume or local file." },
  vms: { zh: "虚拟机", en: "Virtual machines", subZh: "管理各命名空间的虚拟机实例及运行状态。", subEn: "Manage VM instances and their state across namespaces." },
  templates: { zh: "虚拟机模板", en: "Virtual machine templates", subZh: "为常用镜像预设计算和存储规格。", subEn: "Preset compute and storage for common images.", actionZh: "创建模板", actionEn: "Create template", glyph: "plus", fieldZh: "操作系统", fieldEn: "Operating system", ledgerGlyph: "layers" },
  instanceTypes: { zh: "实例类型", en: "Instance types", subZh: "定义可复用的 vCPU 与内存组合。", subEn: "Define reusable vCPU and memory combinations.", actionZh: "创建实例类型", actionEn: "Create instance type", glyph: "plus", fieldZh: "计算规格", fieldEn: "Compute size", ledgerGlyph: "cpu" },
  preferences: { zh: "偏好设置", en: "Preferences", subZh: "为不同操作系统预设固件与设备选项。", subEn: "Preset firmware and device options per OS.", actionZh: "创建偏好设置", actionEn: "Create preference", glyph: "plus", fieldZh: "操作系统", fieldEn: "Operating system", ledgerGlyph: "settings" },
  volumes: { zh: "可引导卷", en: "Bootable volumes", subZh: "管理可用于启动虚拟机的系统卷。", subEn: "Manage boot volumes available to virtual machines.", actionZh: "导入卷", actionEn: "Import volume", glyph: "plus", fieldZh: "镜像与容量", fieldEn: "Image and size", ledgerGlyph: "hard-drive" },
  policies: { zh: "迁移策略", en: "Migration policies", subZh: "根据工作负载调整在线迁移的带宽与执行方式。", subEn: "Tune live-migration bandwidth and behaviour per workload.", actionZh: "创建策略", actionEn: "Create policy", glyph: "plus", fieldZh: "迁移方式", fieldEn: "Migration mode", ledgerGlyph: "arrow-right-left" },
  checkups: { zh: "虚拟化检查", en: "Virtualization checkups", subZh: "检查网络、共享存储和虚拟机调度条件。", subEn: "Check network, shared storage and VM scheduling readiness.", actionZh: "运行检查", actionEn: "Run checkup", glyph: "refresh-cw", fieldZh: "检查项目", fieldEn: "Check item", ledgerGlyph: "clipboard-list" },
};

const INITIAL_RESOURCES: Record<ResourceKey, ResRow[]> = {
  templates: [
    { name: "rhel9-server-small", os: RHEL, status: "Ready", ns: "openshift", cpu: 2, memory: 4, disk: 30, note: "已启用 cloud-init" },
    { name: "fedora-desktop", os: FED, status: "Ready", ns: "openshift", cpu: 4, memory: 8, disk: 40, note: "桌面环境" },
    { name: "windows11-dev", os: WIN, status: "Draft", ns: "engineering", cpu: 8, memory: 16, disk: 120, note: "已启用 TPM" },
  ],
  instanceTypes: ["small", "medium", "large"].map((size, i) => ({
    name: `u1.${size}`,
    cpu: 2 ** i,
    memory: 2 ** (i + 1),
    ns: "cluster",
    status: "Cluster",
    note: "通用型 · 1 个插槽",
  })),
  preferences: [
    { name: "rhel.9", os: RHEL, firmware: "UEFI", note: "支持安全启动，已启用 SMM" },
    { name: "fedora", os: FED, firmware: "UEFI", note: "VirtIO 设备，支持触控输入" },
    { name: "windows.11", os: WIN, firmware: "UEFI", note: "安全启动 · TPM 2.0" },
  ].map((r) => ({ ...r, ns: "cluster", status: "Cluster" })),
  volumes: [
    { name: "rhel9-golden-image", os: "RHEL 9.4", disk: 30, status: "Ready", ns: "openshift-virtualization-os-images", note: "DataVolume · 默认存储类" },
    { name: "fedora41-base", os: FED, disk: 30, status: "Ready", ns: "openshift-virtualization-os-images", note: "从镜像仓库导入" },
    { name: "win11-golden-image", os: WIN, disk: 80, status: "Importing", ns: "engineering", note: "CDI 导入中，进度 68%" },
  ],
  policies: [
    { name: "default-live-migration", mode: "自动收敛", ns: "cluster", status: "Enabled", note: "带宽上限 64 MiB/s" },
    { name: "latency-sensitive", mode: "允许后拷贝", ns: "data-platform", status: "Enabled", note: "超时时间 800 秒" },
    { name: "gpu-pinned-workloads", mode: "专用迁移网络", ns: "engineering", status: "Paused", note: "最多同时迁移 2 台虚拟机" },
  ],
  checkups: [
    { name: "network-checkup", subject: "网络连通性", status: "Passed", ns: "cluster", note: "Pod 网络、地址转换与服务访问均正常。" },
    { name: "storage-checkup", subject: "存储性能", status: "Review", ns: "cluster", note: "迁移所用的存储类不支持共享。请在迁移前选择支持 ReadWriteMany 的存储类。" },
    { name: "vm-readiness", subject: "虚拟机就绪条件", status: "Ready", ns: "cluster", note: "调度容量充足，KubeVirt 服务可用。" },
  ],
};

const INITIAL_MIGRATIONS: Migration[] = [
  { name: "ubuntu-build-01", from: "worker-02", to: "worker-04", status: "Migrating" },
  { name: "win11-workstation", from: "worker-gpu-01", to: "worker-02", status: "Scheduled" },
  { name: "rocky-db-lab", from: "worker-01", to: "worker-03", status: "Completed" },
];

const OS_SHAPES: ReactNode[] = [
  <g key="ubuntu">
    <circle cx="20" cy="20" r="18.5" fill="currentColor" />
    <g stroke="white" strokeWidth="3.9" fill="none">
      {[0, 120, 240].map((a) => (
        <path key={a} d="M15 12 A9.45 9.45 0 0 1 29.4 19" transform={`rotate(${a} 20 20)`} />
      ))}
    </g>
    {[0, 120, 240].map((a) => (
      <circle key={a} cx="6.3" cy="20" r="3.4" transform={`rotate(${a} 20 20)`} fill="white" stroke="currentColor" strokeWidth="1.4" />
    ))}
  </g>,
  <path key="windows" fill="currentColor" d="M3 3h16v16H3zM21 3h16v16H21zM3 21h16v16H3zM21 21h16v16H21z" />,
  <g key="rhel" fill="currentColor">
    <path d="M9 8q1-3 5-2l6 1q9-4 11 3l3 11q-7 4-26-4z" />
    <path fill="#222637" d="M8 17q10 7 25 5l1 4q-9 6-28-4z" />
    <path d="M6 20q-10 3-1 8 15 9 31 4 7-3-1-8l-1 3q-18 4-28-7" />
  </g>,
  <g key="fedora">
    <path fill="currentColor" d="M20 2a18 18 0 1 1 0 36H2V20A18 18 0 0 1 20 2Z" />
    <path fill="none" stroke="white" strokeWidth="3.7" strokeLinecap="round" d="M23 21H14a5 5 0 1 0 5 5V15a5.1 5.1 0 0 1 8.5-3.8" />
  </g>,
  <g key="centos">
    {[0, 90, 180, 270].map((a, i) => (
      <g key={a} transform={`rotate(${a} 20 20)`}>
        <path d="M12 11h5V3H3v14h8V12" stroke={["#955596", "#75a8f7", "#ce9825", "#476cab"][i]} fill="none" strokeWidth="2.6" />
        <path d="M8 8h7l-2 2 6 6-3 3-6-6-2 2z" fill={["#955596", "#75a8f7", "#ce9825", "#476cab"][i]} />
      </g>
    ))}
  </g>,
  <path key="rocky" fill="currentColor" d="M4 28a18 18 0 1 1 7.5 7.8l11.6-11.6-3.9-3.9L7.3 32.5 5.5 30l13.7-14 7.2 7.2 4.3-4.3 4 4-4-8.8-4.2 4.2-7.3-7.2Z" />,
];

function osIndex(os: string): number {
  if (os.startsWith("RHEL")) return 2;
  return CATALOG.findIndex((c) => c.os === os);
}

function OsIcon({ os }: { os: string }) {
  const i = osIndex(os);
  if (i < 0) {
    return (
      <span className="vm-mark" style={{ display: "grid", placeItems: "center" }}>
        <Icon name="box" size={25} />
      </span>
    );
  }
  return (
    <svg className="vm-mark" aria-hidden="true" viewBox="0 0 40 40" style={{ color: CATALOG[i].tone }}>
      {OS_SHAPES[i]}
    </svg>
  );
}

function Status({ value, en }: { value: string; en: boolean }) {
  const st = STATE[value] ?? [value, value, "gray"];
  return <span className={`status status-${st[2]}`}>{en ? st[1] : st[0]}</span>;
}

export default function VirtualMachinesPage() {
  const { locale } = useI18n();
  const en = locale === "en";
  const L = (zh: string, english: string) => (en ? english : zh);

  const [section, setSection] = useState<Section>("overview");
  const [tab, setTab] = useState<OverviewTab>("overview");
  const [rank, setRank] = useState<"cpu" | "memory" | "disk">("cpu");
  const [vms, setVms] = useState<VM[]>(() => initialVMs.map((v) => ({ ...v })));
  const [resources, setResources] = useState<Record<ResourceKey, ResRow[]>>(() => JSON.parse(JSON.stringify(INITIAL_RESOURCES)));
  const [migrations, setMigrations] = useState<Migration[]>(() => INITIAL_MIGRATIONS.map((m) => ({ ...m })));
  const [settings, setSettings] = useState([true, false, true]);
  const [notice, setNotice] = useState("");
  const [search, setSearch] = useState("");
  const [resourceQuery, setResourceQuery] = useState<Record<string, string>>({});
  const [filter, setFilter] = useState("");
  const [nsFilter, setNsFilter] = useState("");
  const [selectedName, setSelectedName] = useState(initialVMs[0].name);
  const [imageIx, setImageIx] = useState(0);
  const [now] = useState(() => Date.now());

  // Dialogs / modals.
  const [detailName, setDetailName] = useState<string | null>(null);
  const [createState, setCreateState] = useState<{ name: string; ns: string; os: string; cpu: number; memory: number; disk: number; start: boolean; custom: boolean; source: string } | null>(null);
  const [createError, setCreateError] = useState("");
  const [resDetail, setResDetail] = useState<{ key: ResourceKey; index: number } | null>(null);
  const [editState, setEditState] = useState<{ key: ResourceKey; index: number; name: string; ns: string; os: string; cpu: number; memory: number; disk: number; status: string; firmware: string; mode: string; note: string; error: string } | null>(null);
  const [schedule, setSchedule] = useState<{ machine: string; target: string } | null>(null);
  const [terminal, setTerminal] = useState<{ name: string; log: string[] } | null>(null);
  const [terminalInput, setTerminalInput] = useState("");
  const [checkResult, setCheckResult] = useState<string | null>(null);

  useEffect(() => {
    const syncSection = () => {
      const hash = window.location.hash.slice(1) as Section;
      if (Object.prototype.hasOwnProperty.call(META, hash)) setSection(hash);
    };
    syncSection();
    window.addEventListener("hashchange", syncSection);
    return () => window.removeEventListener("hashchange", syncSection);
  }, []);

  const notify = (message: string) => {
    setNotice(message);
    window.setTimeout(() => setNotice((cur) => (cur === message ? "" : cur)), 2600);
  };

  const navigateSection = (next: Section) => {
    setSection(next);
    window.history.replaceState(null, "", `${window.location.pathname}#${next}`);
  };

  const sum = (key: "cpu" | "memory" | "disk") => vms.reduce((acc, v) => acc + v[key], 0);
  const countState = (s: VmStatus) => vms.filter((v) => v.status === s).length;
  const pending = migrations.filter((m) => m.status === "Migrating" || m.status === "Scheduled");
  const findTask = (name: string) => migrations.find((m) => m.name === name && m.status !== "Completed" && m.status !== "Cancelled");
  const lookup = (name: string) => vms.find((v) => v.name === name);

  const age = (v: VM) => {
    if (v.created) {
      const minutes = Math.floor((now - v.created) / 60000);
      return minutes < 1 ? L("刚刚", "just now") : minutes < 60 ? L(`${minutes} 分钟`, `${minutes} min`) : minutes < 1440 ? L(`${Math.floor(minutes / 60)} 小时`, `${Math.floor(minutes / 60)} h`) : L(`${Math.floor(minutes / 1440)} 天`, `${Math.floor(minutes / 1440)} d`);
    }
    return v.age.replace("d", L(" 天", " d")).replace("m", L(" 分钟", " min"));
  };

  const openDetail = (name: string) => setDetailName(name);
  const showList = (status = "", term = "") => {
    setFilter(status);
    setSearch(term);
    setNsFilter("");
    setDetailName(null);
    navigateSection("vms");
  };

  const openCreate = (os = UBU, preset?: ResRow) => {
    setCreateError("");
    setCreateState({
      name: "",
      ns: NAMESPACES[0],
      os,
      cpu: preset?.cpu ?? (os === WIN ? 8 : 2),
      memory: preset?.memory ?? (os === WIN ? 16 : 4),
      disk: preset?.disk ?? (os === WIN ? 120 : 40),
      start: true,
      custom: os === "custom",
      source: "",
    });
  };

  const submitCreate = () => {
    if (!createState) return;
    const name = createState.name.trim();
    if (!/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(name)) {
      setCreateError(L("名称可用小写字母、数字和短横线，首尾需为字母或数字。", "Use lowercase letters, digits and hyphens; start and end with a letter or digit."));
      return;
    }
    if (lookup(name)) {
      setCreateError(L("此名称已存在，请更换虚拟机名称。", "This name already exists. Choose another VM name."));
      return;
    }
    if (sum("cpu") + createState.cpu > CPU_CAP || sum("memory") + createState.memory > MEM_CAP) {
      setCreateError(L(`当前可分配 ${CPU_CAP - sum("cpu")} vCPU 和 ${MEM_CAP - sum("memory")} GiB 内存，请调整配置。`, `Only ${CPU_CAP - sum("cpu")} vCPU and ${MEM_CAP - sum("memory")} GiB memory are available. Adjust the size.`));
      return;
    }
    if (createState.os === "custom" && !createState.source.trim()) {
      setCreateError(L("请填写有效的镜像来源。", "Provide a valid image source."));
      return;
    }
    const newVm: VM = {
      name,
      namespace: createState.ns,
      os: createState.os === "custom" ? L("自定义镜像", "Custom image") : createState.os,
      status: createState.start ? "Running" : "Stopped",
      cpu: createState.cpu,
      memory: createState.memory,
      disk: createState.disk,
      node: createState.start ? "worker-02" : "—",
      ip: createState.start ? "10.42.4.12" : "—",
      age: "—",
      created: Date.now(),
      source: createState.source || undefined,
      storage: settings[2] ? L("共享存储", "Shared storage") : L("默认存储", "Default storage"),
    };
    setVms((cur) => [newVm, ...cur]);
    setCreateState(null);
    setSelectedName(name);
    showList();
    notify(L(`${name} 已创建`, `${name} created`));
  };

  const togglePower = (vm: VM, reopenDetail = false) => {
    if (vm.status !== "Running" && vm.status !== "Stopped") return;
    const stopping = vm.status === "Running";
    const nextStatus: VmStatus = stopping ? "Stopped" : "Running";
    setVms((cur) => cur.map((item) => (item.name === vm.name ? { ...item, status: nextStatus, node: stopping ? "—" : item.node === "—" ? "worker-02" : item.node, ip: stopping ? "—" : item.ip === "—" ? "10.42.4.12" : item.ip } : item)));
    if (findTask(vm.name)) {
      setMigrations((cur) => cur.map((m) => (m.name === vm.name ? { ...m, status: "Cancelled" } : m)));
    }
    if (reopenDetail) setDetailName(vm.name);
    notify(stopping ? L(`${vm.name} 已停止`, `${vm.name} stopped`) : L(`${vm.name} 已启动`, `${vm.name} started`));
  };

  const openTerminal = (vm: VM) => {
    setTerminalInput("");
    setTerminal({ name: vm.name, log: [`${vm.name} · ${vm.os}`, L("本地模拟会话，可用命令为 help、hostname、ip、clear。", "Local simulated session. Available commands: help, hostname, ip, clear.")] });
  };

  const runCommand = () => {
    if (!terminal) return;
    const cmd = terminalInput.trim();
    setTerminalInput("");
    if (!cmd) return;
    const vm = lookup(terminal.name);
    if (cmd === "clear") {
      setTerminal({ ...terminal, log: [] });
      return;
    }
    const answers: Record<string, string> = {
      hostname: terminal.name,
      ip: vm?.ip ?? "—",
      help: L("hostname  主机名\nip        IP 地址\nclear     清屏", "hostname  host name\nip        IP address\nclear     clear screen"),
    };
    const output = answers[cmd] ?? L("未识别的模拟命令。输入 help 查看帮助。", "Unknown simulated command. Type help for usage.");
    setTerminal({ ...terminal, log: [...terminal.log, `$ ${cmd}`, ...output.split("\n")] });
  };

  // ── Overview sections ────────────────────────────────────────────────────
  const summary = () => {
    const alerts: { label: string; glyph: UiIconName; run: () => void }[] = [];
    resources.checkups.forEach((r, i) => {
      if (r.status === "Review" || r.status === "Pending") {
        alerts.push({ label: L("存储类不支持共享迁移", "Storage class does not support shared migration"), glyph: "triangle-alert", run: () => setResDetail({ key: "checkups", index: i }) });
      }
    });
    resources.volumes.forEach((r, i) => {
      if (r.status === "Importing") alerts.push({ label: L(`${r.os} 镜像已导入 68%`, `${r.os} image imported 68%`), glyph: "hard-drive", run: () => setResDetail({ key: "volumes", index: i }) });
    });
    vms.forEach((v) => {
      if (v.status === "Starting") alerts.push({ label: L(`${v.name} 启动中`, `${v.name} is starting`), glyph: "loader", run: () => openDetail(v.name) });
    });

    const hosts = NODES.filter((n) => vms.some((v) => v.node === n));
    if (vms.some((v) => v.node === "—")) hosts.push("—");

    return (
      <>
        <div className="vm-map panel" data-od-id="vm-overview">
          <div className="vm-workspace">
            <div className="vm-title">
              <h2>{L("节点与实例", "Nodes and instances")}</h2>
              <button type="button" className="link" onClick={() => showList()}>
                {L("管理全部实例", "Manage all instances")} <Icon name="arrow-up-right" size={16} />
              </button>
            </div>
            <div className="vm-pop">
              {(["Running", "Stopped", "Starting", "Error"] as VmStatus[]).map((s) => (
                <button key={s} type="button" onClick={() => showList(s)}>
                  <i style={{ background: s === "Stopped" ? "var(--subtle)" : `var(--${STATE[s][2] === "red" ? "danger" : STATE[s][2] === "orange" ? "warn" : STATE[s][2]})` }} />
                  {en ? STATE[s][1] : STATE[s][0]} <b>{countState(s)}</b>
                </button>
              ))}
            </div>
            <div>
              {hosts.map((host) => {
                const list = vms.filter((v) => v.node === host);
                const cpu = list.reduce((a, v) => a + v.cpu, 0);
                return (
                  <div className="vm-host" key={host}>
                    <button type="button" className="vm-host-label" onClick={() => showList("", host === "—" ? "—" : "")}>
                      <Icon name={host === "—" ? "power" : "server"} size={22} />
                      <span>
                        <b>{host === "—" ? L("未分配节点", "Unassigned node") : host}</b>
                        <small>{L(`${list.length} 台 · ${cpu} vCPU`, `${list.length} VMs · ${cpu} vCPU`)}</small>
                      </span>
                    </button>
                    <div className="vm-vms">
                      {list.map((v) => (
                        <button type="button" className="vm-vm" key={v.name} onClick={() => openDetail(v.name)}>
                          <VmSign vm={v} />
                          <Status value={v.status} en={en} />
                          <Icon name="chevron-right" size={15} />
                        </button>
                      ))}
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
          <aside className="vm-aside">
            <div className="vm-title">
              <h2>{L("资源分配", "Resource allocation")}</h2>
              <button type="button" className="link" onClick={() => setTab("usage")}>
                {L("查看排行", "View ranking")} <Icon name="arrow-up-right" size={16} />
              </button>
            </div>
            {([
              [L("处理器", "CPU"), "cpu", CPU_CAP, L("核", "cores")],
              [L("内存", "Memory"), "memory", MEM_CAP, "GiB"],
            ] as const).map(([label, key, cap, unit]) => (
              <div className="vm-meter" key={key}>
                <div>
                  {label}
                  <span>
                    <b>{sum(key)}</b> / {cap} {unit}
                  </span>
                </div>
                <div className="vm-bar" aria-hidden="true">
                  <i style={{ width: `${Math.min(100, (sum(key) * 100) / cap)}%`, background: "var(--accent)" }} />
                </div>
              </div>
            ))}
            <div className="vm-line">
              {L("虚拟磁盘", "Virtual disks")}
              <span>
                <b>{sum("disk")}</b> GiB
              </span>
            </div>
            <div className="vm-line">
              {L("命名空间", "Namespaces")}
              <span>
                <b>{new Set(vms.map((v) => v.namespace)).size}</b> {L("个", "")}
              </span>
            </div>
            <div className="vm-title vm-alert-title">
              <h2>{L("待关注", "Needs attention")}</h2>
              <button type="button" className="link" onClick={() => navigateSection("checkups")}>
                {L("查看检查结果", "View check results")} <Icon name="arrow-up-right" size={16} />
              </button>
            </div>
            {alerts.map((a) => (
              <button type="button" className="vm-alert" key={a.label} onClick={a.run}>
                <Icon name={a.glyph} size={16} />
                <span>{a.label}</span>
                <Icon name="chevron-right" size={15} />
              </button>
            ))}
            {!alerts.length ? <p className="muted">{L("暂无待处理事项", "Nothing needs attention")}</p> : null}
            {pending.length ? (
              <button type="button" className="vm-alert" onClick={() => setTab("migrations")}>
                <Icon name="arrow-right-left" size={16} />
                <span>{L(`${pending.length} 项迁移尚未完成`, `${pending.length} migrations incomplete`)}</span>
                <Icon name="chevron-right" size={15} />
              </button>
            ) : null}
          </aside>
        </div>
        <div className="vm-footlinks">
          <span>{L("常用资源", "Common resources")}</span>
          {(["templates", "instanceTypes", "volumes", "policies"] as ResourceKey[]).map((key) => (
            <button type="button" className="link" key={key} onClick={() => navigateSection(key)}>
              {en ? META[key].en : META[key].zh} <Icon name="chevron-right" size={15} />
            </button>
          ))}
        </div>
      </>
    );
  };

  const usageRank = () => {
    const dims: [typeof rank, string, string, string][] = [
      ["cpu", "vCPU", "vCPU", L("核", "cores")],
      ["memory", L("内存", "Memory"), "Memory", "GiB"],
      ["disk", L("磁盘", "Disk"), "Disk", "GiB"],
    ];
    const current = dims.find(([k]) => k === rank)!;
    const sorted = [...vms].sort((a, b) => b[rank] - a[rank]);
    const top = sorted[0]?.[rank] || 1;
    return (
      <section className="panel vm-workspace">
        <div className="vm-title">
          <h2>{L("资源排行", "Resource ranking")}</h2>
          <div className="segmented">
            {dims.map(([key, zh, eng]) => (
              <button type="button" key={key} className={rank === key ? "active" : undefined} onClick={() => setRank(key)}>
                {en ? eng : zh}
              </button>
            ))}
          </div>
        </div>
        <div className="vm-ranking">
          {sorted.map((v, i) => (
            <button type="button" key={v.name} onClick={() => openDetail(v.name)}>
              <small>{String(i + 1).padStart(2, "0")}</small>
              <VmSign vm={v} />
              <span>
                <div className="vm-bar" aria-hidden="true">
                  <i style={{ width: `${Math.min(100, (v[rank] / top) * 100)}%`, background: "var(--accent)" }} />
                </div>
              </span>
              <span>
                <b>{v[rank]}</b> {current[3]}
              </span>
              <Status value={v.status} en={en} />
            </button>
          ))}
        </div>
      </section>
    );
  };

  const vmSettings = () => {
    const rows: [string, string, string][] = [
      [L("允许在线迁移", "Allow live migration"), L("运行中的虚拟机可以迁移到其他节点。", "Running virtual machines can migrate to other nodes."), ""],
      [L("自动收敛", "Auto-converge"), L("迁移速度较慢时，适当降低虚拟机的 CPU 使用率。", "Slow down vCPU when migration is lagging."), ""],
      [L("优先共享存储", "Prefer shared storage"), L("优先为新虚拟机分配可跨节点访问的存储。", "Prefer storage accessible across nodes for new VMs."), ""],
    ];
    return (
      <section className="panel vm-workspace vm-settings">
        <div className="vm-title">
          <h2>{L("集群默认配置", "Cluster defaults")}</h2>
          <span className="small muted">{L("自动保存在本机", "Stored locally")}</span>
        </div>
        {rows.map(([title, desc], i) => (
          <label className="vm-entry" key={title}>
            <span>
              {title}
              <small>{desc}</small>
            </span>
            <input
              type="checkbox"
              role="switch"
              className="vm-switch"
              checked={settings[i]}
              onChange={(event) => {
                const next = [...settings];
                next[i] = event.target.checked;
                setSettings(next);
                notify(L("虚拟化设置已保存", "Virtualization settings saved"));
              }}
            />
          </label>
        ))}
      </section>
    );
  };

  const routePath = (m: Migration) => (
    <div className="vm-route">
      <span>{m.from}</span>
      <div>
        <i style={{ width: `${m.status === "Completed" ? 100 : m.status === "Migrating" ? 72 : 0}%` }} />
        <Icon name="chevron-right" size={14} />
      </div>
      <span>{m.to}</span>
    </div>
  );

  const migrationList = () => (
    <section className="panel vm-workspace">
      <div className="vm-title">
        <h2>{L("迁移记录", "Migrations")}</h2>
        <button type="button" className="btn" onClick={startSchedule}>
          <Icon name="plus" size={16} />
          {L("计划迁移", "Schedule migration")}
        </button>
      </div>
      {migrations.map((m, i) => (
        <div className="vm-migration" key={`${m.name}-${m.from}-${m.to}-${m.status}`}>
          <button type="button" onClick={() => openDetail(m.name)}>
            <VmSign vm={lookup(m.name) ?? { name: m.name, namespace: "", os: UBU } as VM} />
          </button>
          {routePath(m)}
          <Status value={m.status} en={en} />
          <div className="row">
            {m.status === "Migrating" || m.status === "Scheduled" ? (
              <>
                <button
                  type="button"
                  className="link"
                  onClick={() => {
                    setMigrations((cur) => cur.map((x, xi) => (xi === i ? { ...x, status: "Completed" } : x)));
                    setVms((cur) => cur.map((v) => (v.name === m.name ? { ...v, node: m.to } : v)));
                    notify(L("迁移已完成", "Migration completed"));
                  }}
                >
                  {L("完成迁移", "Complete")}
                </button>
                <button type="button" className="link" onClick={() => { setMigrations((cur) => cur.map((x, xi) => (xi === i ? { ...x, status: "Cancelled" } : x))); notify(L("迁移已取消", "Migration cancelled")); }}>
                  {L("取消", "Cancel")}
                </button>
              </>
            ) : null}
          </div>
        </div>
      ))}
    </section>
  );

  const startSchedule = () => {
    if (!settings[0]) {
      notify(L("请先在虚拟化设置中允许在线迁移。", "Allow live migration in virtualization settings first."));
      return;
    }
    const available = vms.filter((v) => v.status === "Running" && !findTask(v.name));
    if (!available.length) {
      notify(L("仅运行中且没有未完成迁移任务的虚拟机可以添加计划。", "Only running VMs without an in-flight migration can be scheduled."));
      return;
    }
    setSchedule({ machine: available[0].name, target: NODES.filter((n) => n !== available[0].node)[0] });
  };

  const overview = () => {
    const tabs: [OverviewTab, string, string][] = [
      ["overview", L("节点分布", "Nodes"), "overview"],
      ["usage", L("资源排行", "Usage"), "usage"],
      ["migrations", L("迁移任务", "Migrations"), "migrations"],
      ["settings", L("设置", "Settings"), "settings"],
    ];
    return (
      <>
        <PageHead
          title={L("虚拟化总览", "Virtualization overview")}
          actions={
            <>
              <button type="button" className="btn" onClick={() => navigateSection("catalog")} data-od-id="vm-catalog-link">
                <Icon name="layers" size={16} />
                {L("镜像目录", "Image catalog")}
              </button>
              <button type="button" className="btn primary" onClick={() => openCreate()} data-od-id="vm-create-btn">
                <Icon name="plus" size={16} />
                {L("创建虚拟机", "Create VM")}
              </button>
            </>
          }
        />
        <div className="vm-tabs" role="tablist">
          {tabs.map(([key, title]) => (
            <button key={key} type="button" role="tab" aria-selected={tab === key} onClick={() => setTab(key)}>
              {title}
              {key === "migrations" && pending.length ? <span>{pending.length}</span> : null}
            </button>
          ))}
        </div>
        {tab === "overview" ? summary() : tab === "usage" ? usageRank() : tab === "migrations" ? migrationList() : vmSettings()}
      </>
    );
  };

  // ── Catalog ──────────────────────────────────────────────────────────────
  const catalogView = () => {
    const chosen = CATALOG[imageIx];
    return (
      <>
        <PageHead
          title={L("镜像目录", "Image catalog")}
          subtitle={en ? META.catalog.subEn : META.catalog.subZh}
          actions={
            <button type="button" className="btn" onClick={() => openCreate("custom")}>
              <Icon name="plus" size={16} />
              {L("自定义镜像", "Custom image")}
            </button>
          }
        />
        <section className="panel vm-library">
          <div className="vm-options">
            <div className="vm-title">
              <h2>{L("系统镜像", "System images")}</h2>
              <span className="muted small">{L(`共 ${CATALOG.length} 种`, `${CATALOG.length} available`)}</span>
            </div>
            {CATALOG.map((item, i) => (
              <button type="button" className="vm-option" key={item.os} aria-pressed={i === imageIx} onClick={() => setImageIx(i)} data-od-id={`catalog-${item.os}`}>
                <OsIcon os={item.os} />
                <span>{item.os}</span>
                <Icon name="check" size={18} />
              </button>
            ))}
          </div>
          <div id="vm-feature" aria-live="polite">
            <div className="vm-feature" style={{ ["--vm-color" as string]: chosen.tone }}>
              <div className="vm-art" aria-hidden="true">
                <svg className="vm-image-art" viewBox="0 0 360 235">
                  <g fill="none" stroke="currentColor" opacity=".26">
                    {Array.from({ length: 15 }, (_, i) => (
                      <path key={`a${i}`} d={`M${-325 + i * 50} 0l414 239`} />
                    ))}
                    {Array.from({ length: 15 }, (_, i) => (
                      <path key={`b${i}`} d={`M${100 + i * 50} 0l-414 239`} />
                    ))}
                  </g>
                  {[
                    [48, "currentColor", ".58"],
                    [24, "var(--tint)", ".82"],
                    [0, "var(--surface)", "1"],
                  ].map(([dy, fill, opacity]) => (
                    <g key={String(dy)} transform={`translate(0 ${dy})`} opacity={String(opacity)}>
                      <path d="M85 92 181 38 275 92V105Q275 108 270 111L186 159Q180 162 174 159L90 111Q85 108 85 105Z" fill={String(fill)} stroke="currentColor" strokeWidth="1.15" />
                      <path d="M90 87 173 40Q180 36 187 40L270 87Q280 92 270 98L187 145Q180 149 173 145L90 98Q80 92 90 87Z" fill="var(--surface)" stroke="currentColor" strokeWidth="1.25" />
                      <path d="M180 147V160M96 104l24 14" stroke="currentColor" strokeWidth="1.5" />
                    </g>
                  ))}
                  <g transform="matrix(1.74 1 -1.74 1 180 52)" fill="none">
                    {OS_SHAPES[osIndex(chosen.os)]}
                  </g>
                  <g fill="currentColor">
                    <circle cx="48" cy="71" r="3.5" />
                    <circle cx="312" cy="70" r="3.5" />
                    <circle cx="287" cy="171" r="3.5" />
                    <circle cx="73" cy="171" r="3.5" />
                  </g>
                </svg>
              </div>
              <div className="vm-feature-text">
                <small>{chosen.vendor}　/　x86_64</small>
                <h2>{chosen.os}</h2>
                <p>{en ? chosen.descEn : chosen.desc}</p>
                <div className="vm-recommend">
                  {L("推荐配置", "Recommended")}　
                  <b>{chosen.os === WIN
                    ? L("8 vCPU · 16 GiB 内存 · 120 GiB 磁盘", "8 vCPU · 16 GiB memory · 120 GiB disk")
                    : L("2 vCPU · 4 GiB 内存 · 40 GiB 磁盘", "2 vCPU · 4 GiB memory · 40 GiB disk")}</b>
                </div>
                <button type="button" className="btn primary" onClick={() => openCreate(chosen.os)}>
                  {L("从此镜像创建", "Create from image")}
                  <Icon name="arrow-right" size={16} />
                </button>
              </div>
            </div>
          </div>
        </section>
        <div className="vm-footlinks">
          <span>{L("其他创建方式", "Other sources")}</span>
          <button type="button" className="link" onClick={() => navigateSection("templates")}>
            {L("从模板创建", "From template")} <Icon name="chevron-right" size={15} />
          </button>
          <button type="button" className="link" onClick={() => navigateSection("volumes")}>
            {L("从可引导卷创建", "From bootable volume")} <Icon name="chevron-right" size={15} />
          </button>
        </div>
      </>
    );
  };

  // ── Instance browser ─────────────────────────────────────────────────────
  const visibleVms = useMemo(() => {
    const q = search.trim().toLowerCase();
    return vms.filter(
      (v) =>
        (filter === "—" ? v.node === "—" : !filter || v.status === filter) &&
        (!nsFilter || v.namespace === nsFilter) &&
        (!q || [v.name, v.os, v.ip, v.namespace, v.node].join(" ").toLowerCase().includes(q)),
    );
  }, [vms, filter, nsFilter, search]);

  const activeVm = visibleVms.find((v) => v.name === selectedName) ?? visibleVms[0];

  const inspector = (vm: VM) => {
    const running = vm.status === "Running";
    const task = findTask(vm.name);
    return (
      <>
        <div className="vm-selected">
          <div className="vm-big-os">
            <OsIcon os={vm.os} />
          </div>
          <div className="vm-ident">
            <h2>{vm.name}</h2>
            <span>{vm.os}</span>
          </div>
          <div className="row">
            <button type="button" className="btn" onClick={() => togglePower(vm)} disabled={vm.status === "Starting" || vm.status === "Error"}>
              <Icon name={running ? "square" : "play"} size={16} />
              {vm.status === "Running" ? L("停止", "Stop") : vm.status === "Starting" ? L("完成启动", "Finish start") : L("启动", "Start")}
            </button>
            {running ? (
              <button type="button" className="btn primary" onClick={() => openTerminal(vm)}>
                <Icon name="terminal" size={16} />
                {L("模拟控制台", "Simulated console")}
              </button>
            ) : null}
          </div>
        </div>
        <div className="vm-provision">
          {([
            ["cpu", L("处理器", "CPU"), vm.cpu, "vCPU"],
            ["memory-stick", L("内存", "Memory"), vm.memory, "GiB"],
            ["hard-drive", L("虚拟磁盘", "Virtual disk"), vm.disk, "GiB"],
          ] as [UiIconName, string, number, string][]).map(([glyph, label, value, unit]) => (
            <div key={label}>
              <span>
                <Icon name={glyph} size={16} />
                {label}
              </span>
              <b>{value}</b> {unit}
            </div>
          ))}
        </div>
        <div className="vm-title">
          <h3>{L("实例信息", "Instance details")}</h3>
          <button type="button" className="link" onClick={() => openDetail(vm.name)}>
            {L("完整详情", "Full details")} <Icon name="arrow-up-right" size={15} />
          </button>
        </div>
        <dl className="vm-facts">
          <div>
            <dt>{L("命名空间", "Namespace")}</dt>
            <dd>{vm.namespace}</dd>
          </div>
          <div>
            <dt>{L("创建时长", "Age")}</dt>
            <dd>{age(vm)}</dd>
          </div>
          <div>
            <dt>{L("所在节点", "Node")}</dt>
            <dd>{vm.node}</dd>
          </div>
          <div>
            <dt>IP</dt>
            <dd>
              {vm.ip}
              {vm.ip !== "—" ? (
                <button type="button" className="icon-btn" title={L("复制 IP 地址", "Copy IP address")} onClick={() => navigator.clipboard?.writeText(vm.ip).catch(() => undefined)}>
                  <Icon name="copy" size={14} />
                </button>
              ) : null}
            </dd>
          </div>
        </dl>
        {running ? (
          <>
            <div className="vm-title vm-task-title">
              <h3>{task ? L("当前迁移", "Current migration") : L("在线迁移", "Live migration")}</h3>
              {task ? (
                <button type="button" className="link" onClick={() => setTab("migrations")}>
                  {L("管理迁移", "Manage migrations")} <Icon name="arrow-up-right" size={15} />
                </button>
              ) : (
                <button type="button" className="link" onClick={startSchedule}>
                  {L("计划迁移", "Schedule migration")} <Icon name="plus" size={15} />
                </button>
              )}
            </div>
            {task ? (
              <div className="vm-task-row">
                {routePath(task)}
                <Status value={task.status} en={en} />
              </div>
            ) : (
              <p className="muted small">{L("当前未安排迁移任务", "No migration scheduled")}</p>
            )}
          </>
        ) : null}
      </>
    );
  };

  const vmsView = () => (
    <div data-od-id="vm-list-view">
      <PageHead
        title={L("虚拟机实例", "Virtual machines")}
        subtitle={L(`${vms.length} 台虚拟机，${countState("Running")} 台运行中`, `${vms.length} VMs, ${countState("Running")} running`)}
        actions={
          <>
            <button type="button" className="btn" onClick={() => { setSection("overview"); setTab("migrations"); window.history.replaceState(null, "", `${window.location.pathname}#overview`); }}>
              <Icon name="arrow-right-left" size={16} />
              {L("迁移任务", "Migrations")}
            </button>
            <button type="button" className="btn primary" onClick={() => openCreate()}>
              <Icon name="plus" size={16} />
              {L("创建虚拟机", "Create VM")}
            </button>
          </>
        }
      />
      <section className="panel vm-inventory">
        <div className="vm-filter">
          <label className="vm-search">
            <Icon name="search" size={17} />
            <input
              className="input"
              type="search"
              aria-label={L("搜索虚拟机", "Search VMs")}
              placeholder={L("名称、系统、节点或 IP", "Name, OS, node or IP")}
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
          </label>
          <div className="row">
            <select className="select" aria-label={L("状态", "Status")} value={filter} onChange={(event) => setFilter(event.target.value)}>
              <option value="">{L("所有状态", "All states")}</option>
              {(["Running", "Stopped", "Starting", "Error"] as VmStatus[]).map((s) => (
                <option key={s} value={s}>
                  {en ? STATE[s][1] : STATE[s][0]} · {countState(s)}
                </option>
              ))}
            </select>
            <select className="select" aria-label={L("命名空间", "Namespace")} value={nsFilter} onChange={(event) => setNsFilter(event.target.value)}>
              <option value="">{L("所有命名空间", "All namespaces")}</option>
              {NAMESPACES.map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </select>
          </div>
        </div>
        {visibleVms.length ? (
          <div className="vm-split">
            <div className="vm-master">
              {visibleVms.map((vm) => (
                <button
                  key={vm.name}
                  type="button"
                  className="vm-vm"
                  aria-pressed={activeVm?.name === vm.name}
                  onClick={() => setSelectedName(vm.name)}
                  data-od-id={`vm-row-${vm.name}`}
                >
                  <VmSign vm={vm} />
                  <Status value={vm.status} en={en} />
                  <Icon name="chevron-right" size={15} />
                </button>
              ))}
              <p className="muted small">{L(`显示 ${visibleVms.length} / ${vms.length} 台`, `Showing ${visibleVms.length} / ${vms.length}`)}</p>
            </div>
            <section className="vm-summary" aria-live="polite">
              {activeVm ? inspector(activeVm) : null}
            </section>
          </div>
        ) : (
          <div className="empty">
            {L("没有匹配的结果", "No matching results")}{" "}
            <button type="button" className="link" onClick={() => { setSearch(""); setFilter(""); setNsFilter(""); }}>
              {L("清除筛选", "Clear filters")}
            </button>
          </div>
        )}
      </section>
    </div>
  );

  // ── Resource ledgers ─────────────────────────────────────────────────────
  const descOf = (key: ResourceKey, r: ResRow): string => {
    switch (key) {
      case "templates":
      case "preferences":
        return r.os ?? "";
      case "instanceTypes":
        return `${r.cpu} vCPU · ${r.memory} GiB`;
      case "volumes":
        return `${r.os} · ${r.disk} GiB`;
      case "policies":
        return r.mode ?? "";
      case "checkups":
        return r.subject ?? "";
    }
  };

  const resourceRows = (key: ResourceKey) => {
    const q = (resourceQuery[key] ?? "").trim().toLowerCase();
    const rows = resources[key].filter((r) => !q || [r.name, descOf(key, r), r.ns, r.note ?? ""].join(" ").toLowerCase().includes(q));
    if (!rows.length) {
      return (
        <div className="empty">
          {L("没有匹配的结果", "No matching results")}{" "}
          <button type="button" className="link" onClick={() => setResourceQuery((cur) => ({ ...cur, [key]: "" }))}>
            {L("清除筛选", "Clear filter")}
          </button>
        </div>
      );
    }
    const isCheck = key === "checkups";
    return rows.map((r) => {
      const index = resources[key].indexOf(r);
      return (
        <div className="vm-resource" key={r.name}>
          <button type="button" className="vm-resource-name" onClick={() => setResDetail({ key, index })}>
            {r.os ? <OsIcon os={r.os} /> : <Icon name={META[key].ledgerGlyph ?? "box"} size={23} />}
            <span>
              <b>{r.name}</b>
              <small>{r.ns}</small>
            </span>
          </button>
          <div className="vm-r-summary">
            <b>{descOf(key, r)}</b>
            <small>{key === "templates" ? `${descOf(key, r)} · ${r.cpu} vCPU · ${r.memory} GiB · ${r.disk} GiB` : r.note || r.firmware || L("暂无说明", "No description")}</small>
            {r.stamp ? <small>{r.stamp}</small> : null}
          </div>
          <Status value={r.status} en={en} />
          <div className="row">
            <button type="button" className="btn sm" onClick={() => (isCheck ? runCheckup(index) : openEdit(key, index))}>
              {isCheck ? L("重新检查", "Recheck") : L("编辑", "Edit")}
            </button>
            <button type="button" className="link" onClick={() => setResDetail({ key, index })}>
              {L("详情", "Details")} <Icon name="chevron-right" size={15} />
            </button>
          </div>
        </div>
      );
    });
  };

  const resourcesView = (key: ResourceKey) => (
    <>
      <PageHead
        title={en ? META[key].en : META[key].zh}
        subtitle={en ? META[key].subEn : META[key].subZh}
        actions={
          <button type="button" className="btn primary" onClick={() => (key === "checkups" ? runCheckup() : openEdit(key, -1))}>
            <Icon name={META[key].glyph ?? "plus"} size={16} />
            {en ? META[key].actionEn : META[key].actionZh}
          </button>
        }
      />
      <section className="panel vm-ledger">
        <div className="vm-filter">
          <label className="vm-search">
            <Icon name="search" size={17} />
            <input
              className="input"
              type="search"
              aria-label={L(`搜索${META[key].zh}`, `Search ${META[key].en}`)}
              placeholder={L("搜索名称、命名空间或规格", "Search name, namespace or spec")}
              value={resourceQuery[key] ?? ""}
              onChange={(event) => setResourceQuery((cur) => ({ ...cur, [key]: event.target.value }))}
            />
          </label>
          <span className="muted">{L(`共 ${resources[key].length} 项`, `${resources[key].length} items`)}</span>
        </div>
        <div>{resourceRows(key)}</div>
      </section>
    </>
  );

  const runCheckup = (index = -1) => {
    const stamp = new Date().toLocaleString(en ? "en-US" : "zh-CN", { hour12: false });
    const targets = index < 0 ? resources.checkups : [resources.checkups[index]];
    setResources((cur) => ({ ...cur, checkups: cur.checkups.map((r) => (targets.includes(r) ? { ...r, stamp } : r)) }));
    setCheckResult(stamp);
  };

  const openEdit = (key: ResourceKey, index: number) => {
    const prev: ResRow = index >= 0 ? resources[key][index] : { name: "", ns: key === "instanceTypes" || key === "preferences" ? "cluster" : NAMESPACES[0], status: "" };
    setEditState({
      key,
      index,
      name: prev.name,
      ns: prev.ns ?? "cluster",
      os: prev.os ?? UBU,
      cpu: prev.cpu ?? 2,
      memory: prev.memory ?? 4,
      disk: prev.disk ?? 40,
      status: prev.status ?? (key === "volumes" ? "Ready" : key === "policies" ? "Enabled" : "Cluster"),
      firmware: prev.firmware ?? "UEFI",
      mode: prev.mode ?? "自动收敛",
      note: prev.note ?? "",
      error: "",
    });
  };

  const submitEdit = () => {
    if (!editState) return;
    const name = editState.name.trim();
    if (!/^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/.test(name)) {
      setEditState({ ...editState, error: L("名称可用小写字母、数字、点和短横线，首尾需为字母或数字。", "Use lowercase letters, digits, dots and hyphens; start and end with a letter or digit.") });
      return;
    }
    const rows = resources[editState.key];
    if (rows.some((r, i) => r.name === name && i !== editState.index)) {
      setEditState({ ...editState, error: L("名称已存在，请更换名称。", "This name already exists. Choose another.") });
      return;
    }
    const base = editState.index >= 0 ? rows[editState.index] : undefined;
    const obj: ResRow = {
      ...(base ?? { status: "" }),
      name,
      ns: editState.ns,
      note: editState.note.trim(),
    };
    if (["templates", "preferences", "volumes", "instanceTypes"].includes(editState.key)) obj.os = editState.os;
    if (editState.key === "templates" || editState.key === "instanceTypes") {
      obj.cpu = editState.cpu;
      obj.memory = editState.memory;
    }
    if (editState.key === "templates" || editState.key === "volumes") obj.disk = editState.disk;
    if (editState.key === "preferences") obj.firmware = editState.firmware;
    if (editState.key === "policies") {
      obj.mode = editState.mode;
      obj.status = editState.status;
    } else if (!obj.status) {
      obj.status = editState.key === "volumes" ? "Ready" : "Cluster";
    }
    setResources((cur) => {
      const next = [...cur[editState.key]];
      if (editState.index < 0) next.unshift(obj);
      else next[editState.index] = obj;
      return { ...cur, [editState.key]: next };
    });
    setEditState(null);
    notify(L(`${name} 已保存`, `${name} saved`));
  };

  // ── Dialogs ──────────────────────────────────────────────────────────────
  const detailVm = detailName ? lookup(detailName) : undefined;
  const detailTask = detailVm ? findTask(detailVm.name) : undefined;
  const resRow = resDetail ? resources[resDetail.key][resDetail.index] : undefined;

  const availableForSchedule = schedule ? vms.filter((v) => v.status === "Running" && !findTask(v.name)) : [];
  const scheduleVm = schedule ? lookup(schedule.machine) : undefined;
  const scheduleTargets = scheduleVm ? NODES.filter((n) => n !== scheduleVm.node) : NODES;

  return (
    <div data-od-id="vm-page">
      {section === "overview" && overview()}
      {section === "catalog" && catalogView()}
      {section === "vms" && vmsView()}
      {section !== "overview" && section !== "catalog" && section !== "vms" && resourcesView(section as ResourceKey)}

      {createState ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setCreateState(null)}>
          <section className="modal" style={{ width: 620 }} role="dialog" aria-modal="true" aria-label={L("创建虚拟机", "Create VM")}>
            <header className="modal-title">
              <h2>{L("创建虚拟机", "Create VM")}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setCreateState(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <form
                className="stack vm-form"
                id="vm-form"
                onSubmit={(event) => {
                  event.preventDefault();
                  submitCreate();
                }}
              >
                {createState.os === "custom" ? (
                  <label className="field">
                    <span>{L("镜像来源", "Image source")}</span>
                    <input className="input" value={createState.source} onChange={(e) => setCreateState({ ...createState, source: e.target.value })} placeholder="https://example.com/image.qcow2" />
                  </label>
                ) : null}
                <div className="grid2">
                  <label className="field">
                    <span>{L("虚拟机名称", "VM name")}</span>
                    <input className="input" value={createState.name} onChange={(e) => setCreateState({ ...createState, name: e.target.value })} placeholder={L("如 ubuntu-dev-01", "e.g. ubuntu-dev-01")} maxLength={63} autoFocus />
                  </label>
                  <label className="field">
                    <span>{L("命名空间", "Namespace")}</span>
                    <select className="select" value={createState.ns} onChange={(e) => setCreateState({ ...createState, ns: e.target.value })}>
                      {NAMESPACES.map((n) => (
                        <option key={n} value={n}>
                          {n}
                        </option>
                      ))}
                    </select>
                  </label>
                </div>
                <div className="vm-os-choice">
                  <div>
                    <OsIcon os={createState.os === "custom" ? "" : createState.os} />
                  </div>
                  <label className="field">
                    <span>{L("操作系统镜像", "OS image")}</span>
                    <select className="select" value={createState.os} onChange={(e) => setCreateState({ ...createState, os: e.target.value, custom: e.target.value === "custom" })}>
                      {[...new Set([...CATALOG.map((c) => c.os), ...(createState.os !== "custom" ? [createState.os] : [])])].map((os) => (
                        <option key={os} value={os}>
                          {os}
                        </option>
                      ))}
                      <option value="custom">{L("自定义镜像", "Custom image")}</option>
                    </select>
                  </label>
                </div>
                <div className="vm-specs">
                  <label className="field">
                    <span>vCPU</span>
                    <input className="input" type="number" min={1} max={CPU_CAP} value={createState.cpu} onChange={(e) => setCreateState({ ...createState, cpu: Number(e.target.value) })} />
                  </label>
                  <label className="field">
                    <span>{L("内存（GiB）", "Memory (GiB)")}</span>
                    <input className="input" type="number" min={1} max={MEM_CAP} value={createState.memory} onChange={(e) => setCreateState({ ...createState, memory: Number(e.target.value) })} />
                  </label>
                  <label className="field">
                    <span>{L("磁盘（GiB）", "Disk (GiB)")}</span>
                    <input className="input" type="number" min={1} value={createState.disk} onChange={(e) => setCreateState({ ...createState, disk: Number(e.target.value) })} />
                  </label>
                </div>
                <label className="vm-launch row" style={{ gap: 8 }}>
                  <input type="checkbox" checked={createState.start} onChange={(e) => setCreateState({ ...createState, start: e.target.checked })} />
                  {L("创建后立即启动", "Start immediately")}
                </label>
                <div className="small muted">{L("示例虚拟机仅保存在当前浏览器，不占用真实集群资源。", "Sample VMs are stored only in this browser and use no cluster resources.")}</div>
                {createError ? (
                  <p role="alert" className="small" style={{ color: "var(--red)" }}>
                    {createError}
                  </p>
                ) : null}
              </form>
            </div>
            <footer className="modal-foot">
              <button type="button" className="btn" onClick={() => setCreateState(null)}>
                {L("取消", "Cancel")}
              </button>
              <button type="button" className="btn primary" onClick={submitCreate}>
                {L("创建虚拟机", "Create VM")}
              </button>
            </footer>
          </section>
        </div>
      ) : null}

      {detailVm ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setDetailName(null)}>
          <section className="modal" style={{ width: 560 }} role="dialog" aria-modal="true" aria-label={L("虚拟机详情", "VM details")}>
            <header className="modal-title">
              <h2>{L("虚拟机详情", "VM details")}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setDetailName(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="stack">
                <div className="row between wrap">
                  <div className="row vm-id">
                    <OsIcon os={detailVm.os} />
                    <div>
                      <h3>{detailVm.name}</h3>
                      <div className="muted">{detailVm.os}</div>
                    </div>
                  </div>
                  <Status value={detailVm.status} en={en} />
                </div>
                <section className="vm-block">
                  <h3>{L("基本信息", "Basics")}</h3>
                  <dl className="vm-props">
                    {[
                      [L("命名空间", "Namespace"), detailVm.namespace],
                      [L("创建时长", "Age"), age(detailVm)],
                      [L("所在节点", "Node"), detailVm.node],
                      ["IP", detailVm.ip],
                    ].map(([k, v]) => (
                      <div key={k}>
                        <dt>{k}</dt>
                        <dd>{v}</dd>
                      </div>
                    ))}
                  </dl>
                  {detailVm.ip !== "—" ? (
                    <button type="button" className="btn sm" onClick={() => navigator.clipboard?.writeText(detailVm.ip).catch(() => undefined)}>
                      <Icon name="copy" size={15} />
                      {L("复制 IP 地址", "Copy IP")}
                    </button>
                  ) : null}
                </section>
                <section className="vm-block">
                  <h3>{L("资源配置", "Resources")}</h3>
                  <dl className="vm-props">
                    {[
                      [L("处理器", "CPU"), `${detailVm.cpu} vCPU`],
                      [L("内存", "Memory"), `${detailVm.memory} GiB`],
                      [L("磁盘", "Disk"), `${detailVm.disk} GiB`],
                      [L("存储类型", "Storage"), detailVm.storage ?? L("共享存储", "Shared storage")],
                    ].map(([k, v]) => (
                      <div key={k}>
                        <dt>{k}</dt>
                        <dd>{v}</dd>
                      </div>
                    ))}
                  </dl>
                </section>
                {detailTask ? (
                  <section className="vm-block">
                    <div className="row between">
                      <h3>{L("迁移任务", "Migration")}</h3>
                      <Status value={detailTask.status} en={en} />
                    </div>
                    <p>
                      {detailTask.from} → {detailTask.to}
                    </p>
                    {detailTask.status === "Migrating" ? (
                      <div className="vm-bar" aria-hidden="true">
                        <i style={{ width: "72%", background: "var(--accent)" }} />
                      </div>
                    ) : null}
                  </section>
                ) : null}
              </div>
            </div>
            <footer className="modal-foot">
              <button type="button" className="btn" onClick={() => togglePower(detailVm, true)} disabled={detailVm.status === "Starting" || detailVm.status === "Error"}>
                <Icon name={detailVm.status === "Running" ? "square" : "play"} size={16} />
                {detailVm.status === "Running" ? L("停止", "Stop") : L("启动", "Start")}
              </button>
              {detailVm.status === "Running" ? (
                <button type="button" className="btn primary" onClick={() => openTerminal(detailVm)}>
                  <Icon name="terminal" size={16} />
                  {L("模拟控制台", "Simulated console")}
                </button>
              ) : null}
            </footer>
          </section>
        </div>
      ) : null}

      {resDetail && resRow ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setResDetail(null)}>
          <section className="modal" style={{ width: 500 }} role="dialog" aria-modal="true" aria-label={en ? `${META[resDetail.key].en} details` : `${META[resDetail.key].zh}详情`}>
            <header className="modal-title">
              <h2>{en ? `${META[resDetail.key].en} details` : `${META[resDetail.key].zh}详情`}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setResDetail(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="stack">
                <div className="row between wrap vm-id">
                  <h3>{resRow.name}</h3>
                  <Status value={resRow.status} en={en} />
                </div>
                <div className="vm-block">
                  <dl className="vm-props">
                    {[
                      [L("命名空间", "Namespace"), resRow.ns],
                      [en ? META[resDetail.key].fieldEn ?? "" : META[resDetail.key].fieldZh ?? "", descOf(resDetail.key, resRow)],
                      ...(resDetail.key === "templates"
                        ? ([
                            [L("计算规格", "Compute"), `${resRow.cpu} vCPU · ${resRow.memory} GiB`],
                            [L("磁盘", "Disk"), `${resRow.disk} GiB`],
                          ] as [string, string][])
                        : []),
                      ...(resRow.firmware ? ([[L("启动固件", "Firmware"), resRow.firmware]] as [string, string][]) : []),
                      ...(resRow.stamp ? ([[L("最近一次检查", "Last check"), resRow.stamp]] as [string, string][]) : []),
                    ].map(([k, v]) => (
                      <div key={k}>
                        <dt>{k}</dt>
                        <dd>{v}</dd>
                      </div>
                    ))}
                  </dl>
                  {resRow.status === "Importing" ? (
                    <div className="vm-bar" aria-hidden="true">
                      <i style={{ width: "68%", background: "var(--accent)" }} />
                    </div>
                  ) : null}
                </div>
                <div className="vm-block">
                  <h3>{resDetail.key === "checkups" ? L("检查结果", "Check result") : L("说明", "Description")}</h3>
                  <p>{resRow.note || L("暂无说明", "No description")}</p>
                </div>
              </div>
            </div>
            <footer className="modal-foot">
              {resDetail.key !== "checkups" ? (
                <button type="button" className="btn" onClick={() => { const d = resDetail; setResDetail(null); openEdit(d.key, d.index); }}>
                  {L("编辑", "Edit")}
                </button>
              ) : (
                <button type="button" className="btn primary" onClick={() => runCheckup(resDetail.index)}>
                  <Icon name="refresh-cw" size={16} />
                  {L("重新检查", "Recheck")}
                </button>
              )}
              {resDetail.key !== "checkups" ? (
                resRow.status === "Importing" ? (
                  <button
                    type="button"
                    className="btn primary"
                    onClick={() => {
                      setResources((cur) => ({ ...cur, volumes: cur.volumes.map((r, i) => (i === resDetail.index ? { ...r, status: "Ready", note: "CDI 导入完成" } : r)) }));
                      setResDetail(null);
                      notify(L("可引导卷已就绪", "Bootable volume is ready"));
                    }}
                  >
                    {L("完成模拟导入", "Finish simulated import")}
                  </button>
                ) : resRow.status === "Draft" ? null : (
                  <button
                    type="button"
                    className="btn primary"
                    onClick={() => {
                      const os = resRow.os ?? UBU;
                      setResDetail(null);
                      openCreate(CATALOG.some((c) => c.os === os) ? os : UBU, resRow);
                    }}
                  >
                    <Icon name="plus" size={16} />
                    {L("创建虚拟机", "Create VM")}
                  </button>
                )
              ) : null}
            </footer>
          </section>
        </div>
      ) : null}

      {editState ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setEditState(null)}>
          <section className="modal" style={{ width: 560 }} role="dialog" aria-modal="true" aria-label={L("编辑", "Edit")}>
            <header className="modal-title">
              <h2>{editState.index < 0 ? (en ? META[editState.key].actionEn : META[editState.key].actionZh) : L(`编辑${META[editState.key].zh}`, `Edit ${META[editState.key].en}`)}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setEditState(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <form className="stack vm-form" onSubmit={(e) => { e.preventDefault(); submitEdit(); }}>
                <div className="grid2">
                  <label className="field">
                    <span>{L("名称", "Name")}</span>
                    <input className="input" value={editState.name} onChange={(e) => setEditState({ ...editState, name: e.target.value })} maxLength={63} autoFocus />
                  </label>
                  <label className="field">
                    <span>{L("命名空间", "Namespace")}</span>
                    {editState.key === "instanceTypes" || editState.key === "preferences" ? (
                      <select className="select" value="cluster" disabled>
                        <option value="cluster">cluster</option>
                      </select>
                    ) : (
                      <select className="select" value={editState.ns} onChange={(e) => setEditState({ ...editState, ns: e.target.value })}>
                        {[...new Set(["cluster", ...NAMESPACES, "openshift", "openshift-virtualization-os-images"])].map((ns) => (
                          <option key={ns} value={ns}>
                            {ns}
                          </option>
                        ))}
                      </select>
                    )}
                  </label>
                </div>
                {["templates", "preferences", "volumes"].includes(editState.key) ? (
                  <label className="field">
                    <span>{L("操作系统", "Operating system")}</span>
                    <select className="select" value={editState.os} onChange={(e) => setEditState({ ...editState, os: e.target.value })}>
                      {[...new Set([editState.os, ...CATALOG.map((c) => c.os)])].filter(Boolean).map((os) => (
                        <option key={os} value={os}>
                          {os}
                        </option>
                      ))}
                    </select>
                  </label>
                ) : null}
                {["templates", "instanceTypes"].includes(editState.key) ? (
                  <div className="vm-specs">
                    <label className="field">
                      <span>vCPU</span>
                      <input className="input" type="number" min={1} value={editState.cpu} onChange={(e) => setEditState({ ...editState, cpu: Number(e.target.value) })} />
                    </label>
                    <label className="field">
                      <span>{L("内存（GiB）", "Memory (GiB)")}</span>
                      <input className="input" type="number" min={1} value={editState.memory} onChange={(e) => setEditState({ ...editState, memory: Number(e.target.value) })} />
                    </label>
                    {editState.key === "templates" ? (
                      <label className="field">
                        <span>{L("磁盘（GiB）", "Disk (GiB)")}</span>
                        <input className="input" type="number" min={1} value={editState.disk} onChange={(e) => setEditState({ ...editState, disk: Number(e.target.value) })} />
                      </label>
                    ) : null}
                  </div>
                ) : null}
                {editState.key === "templates" ? (
                  <label className="field">
                    <span>{L("发布状态", "Publication status")}</span>
                    <select className="select" value={editState.status} onChange={(e) => setEditState({ ...editState, status: e.target.value })}>
                      <option value="Ready">{L("已就绪", "Ready")}</option>
                      <option value="Draft">{L("草稿", "Draft")}</option>
                    </select>
                  </label>
                ) : null}
                {editState.key === "preferences" ? (
                  <label className="field">
                    <span>{L("启动固件", "Firmware")}</span>
                    <select className="select" value={editState.firmware} onChange={(e) => setEditState({ ...editState, firmware: e.target.value })}>
                      <option value="UEFI">UEFI</option>
                      <option value="BIOS">BIOS</option>
                    </select>
                  </label>
                ) : null}
                {editState.key === "volumes" ? (
                  <label className="field">
                    <span>{L("容量（GiB）", "Size (GiB)")}</span>
                    <input className="input" type="number" min={1} value={editState.disk} onChange={(e) => setEditState({ ...editState, disk: Number(e.target.value) })} />
                  </label>
                ) : null}
                {editState.key === "policies" ? (
                  <>
                    <label className="field">
                      <span>{L("迁移方式", "Migration mode")}</span>
                      <select className="select" value={editState.mode} onChange={(e) => setEditState({ ...editState, mode: e.target.value })}>
                        {["自动收敛", "允许后拷贝", "专用迁移网络"].map((mode) => (
                          <option key={mode} value={mode}>
                            {mode}
                          </option>
                        ))}
                      </select>
                    </label>
                    <label className="field">
                      <span>{L("策略状态", "Policy status")}</span>
                      <select className="select" value={editState.status} onChange={(e) => setEditState({ ...editState, status: e.target.value })}>
                        <option value="Enabled">{L("已启用", "Enabled")}</option>
                        <option value="Paused">{L("已暂停", "Paused")}</option>
                      </select>
                    </label>
                  </>
                ) : null}
                <label className="field">
                  <span>{L("说明", "Description")}</span>
                  <textarea className="textarea" rows={2} maxLength={300} value={editState.note} onChange={(e) => setEditState({ ...editState, note: e.target.value })} placeholder={L("可选", "Optional")} />
                </label>
                {editState.error ? (
                  <p role="alert" className="small" style={{ color: "var(--red)" }}>
                    {editState.error}
                  </p>
                ) : null}
              </form>
            </div>
            <footer className="modal-foot">
              <button type="button" className="btn" onClick={() => setEditState(null)}>
                {L("取消", "Cancel")}
              </button>
              <button type="button" className="btn primary" onClick={submitEdit}>
                {editState.index < 0 ? (en ? META[editState.key].actionEn : META[editState.key].actionZh) : L("保存", "Save")}
              </button>
            </footer>
          </section>
        </div>
      ) : null}

      {schedule ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setSchedule(null)}>
          <section className="modal" style={{ width: 500 }} role="dialog" aria-modal="true" aria-label={L("计划迁移", "Schedule migration")}>
            <header className="modal-title">
              <h2>{L("计划迁移", "Schedule migration")}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setSchedule(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="stack">
                <label className="field">
                  <span>{L("虚拟机", "Virtual machine")}</span>
                  <select
                    className="select"
                    value={schedule.machine}
                    onChange={(e) => {
                      const machine = e.target.value;
                      const vm = lookup(machine);
                      const target = NODES.find((n) => n !== vm?.node) ?? NODES[0];
                      setSchedule({ machine, target });
                    }}
                  >
                    {availableForSchedule.map((v) => (
                      <option key={v.name} value={v.name}>
                        {v.name} · {v.node}
                      </option>
                    ))}
                  </select>
                </label>
                <label className="field">
                  <span>{L("目标节点", "Target node")}</span>
                  <select className="select" value={schedule.target} onChange={(e) => setSchedule({ ...schedule, target: e.target.value })}>
                    {scheduleTargets.map((n) => (
                      <option key={n} value={n}>
                        {n}
                      </option>
                    ))}
                  </select>
                </label>
              </div>
            </div>
            <footer className="modal-foot">
              <button type="button" className="btn" onClick={() => setSchedule(null)}>
                {L("取消", "Cancel")}
              </button>
              <button
                type="button"
                className="btn primary"
                onClick={() => {
                  const vm = scheduleVm;
                  if (!vm) return;
                  setMigrations((cur) => [{ name: vm.name, from: vm.node, to: schedule.target, status: "Scheduled" }, ...cur]);
                  setSchedule(null);
                  notify(L("已加入迁移计划", "Added to migration plan"));
                }}
              >
                {L("加入计划", "Add to plan")}
              </button>
            </footer>
          </section>
        </div>
      ) : null}

      {terminal ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setTerminal(null)}>
          <section className="modal" style={{ width: 610 }} role="dialog" aria-modal="true" aria-label={L("模拟控制台", "Simulated console")}>
            <header className="modal-title">
              <h2>{L("模拟控制台", "Simulated console")}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setTerminal(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="vm-terminal">
                <pre aria-live="polite">{terminal.log.join("\n")}</pre>
                <form
                  className="row"
                  onSubmit={(event) => {
                    event.preventDefault();
                    runCommand();
                  }}
                >
                  <span>$</span>
                  <input aria-label={L("输入模拟命令", "Enter simulated command")} autoComplete="off" maxLength={100} spellCheck={false} value={terminalInput} onChange={(e) => setTerminalInput(e.target.value)} autoFocus />
                  <button type="submit">{L("执行", "Run")}</button>
                </form>
              </div>
            </div>
            <footer className="modal-foot">
              <button type="button" className="btn" onClick={() => { const name = terminal.name; setTerminal(null); setDetailName(name); }}>
                {L("返回详情", "Back to details")}
              </button>
            </footer>
          </section>
        </div>
      ) : null}

      {checkResult ? (
        <div className="shade" onClick={(event) => event.target === event.currentTarget && setCheckResult(null)}>
          <section className="modal" style={{ width: 520 }} role="dialog" aria-modal="true" aria-label={L("虚拟化检查结果", "Virtualization check results")}>
            <header className="modal-title">
              <h2>{L("虚拟化检查结果", "Virtualization check results")}</h2>
              <button type="button" className="icon-btn" aria-label={L("关闭", "Close")} onClick={() => setCheckResult(null)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="stack">
                <p className="muted small">{L(`模拟检查于 ${checkResult} 完成。`, `Simulated check completed at ${checkResult}.`)}</p>
                {resources.checkups.map((r) => (
                  <div className="vm-block" key={r.name}>
                    <div className="row between">
                      <b>{r.subject ?? r.name}</b>
                      <Status value={r.status} en={en} />
                    </div>
                    <p>{r.note}</p>
                  </div>
                ))}
              </div>
            </div>
            <footer className="modal-foot">
              <button type="button" className="btn primary" onClick={() => setCheckResult(null)}>
                {L("完成", "Done")}
              </button>
            </footer>
          </section>
        </div>
      ) : null}

      {notice ? (
        <div role="status" aria-live="polite" style={{ position: "fixed", bottom: 24, left: "50%", transform: "translateX(-50%)", zIndex: 1400, background: "#142b54", color: "#fff", padding: "12px 18px", borderRadius: 12, fontSize: 13, boxShadow: "0 8px 40px #0d265a30" }}>
          {notice}
        </div>
      ) : null}
    </div>
  );
}

function VmSign({ vm }: { vm: Pick<VM, "name" | "namespace" | "os"> }) {
  return (
    <span className="vm-sign">
      <OsIcon os={vm.os} />
      <span>
        <b>{vm.name}</b>
        <small>{vm.namespace}</small>
      </span>
    </span>
  );
}

function PageHead({ title, subtitle, actions }: { title: string; subtitle?: string; actions?: ReactNode }) {
  return (
    <div className="page-head" data-od-id="page-head">
      <div>
        <h1>{title}</h1>
        {subtitle ? <p>{subtitle}</p> : null}
      </div>
      {actions ? <div className="row wrap">{actions}</div> : null}
    </div>
  );
}
