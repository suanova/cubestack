"use client";

import { Fragment, useEffect, useMemo, useState } from "react";
import styles from "./access-control.module.css";
import { Icon } from "@/components/ui/Icon";

type Section = "quota" | "users" | "organizations" | "projects" | "project-detail" | "roles" | "audit";
type Role = "Platform Admin" | "Org Admin" | "Project Admin" | "Project User";
type Membership = { scope: string; kind: "organization" | "project"; role: Role };
type Person = { name: string; email: string; initials: string; color: string; platformRole: Role | null; memberships: Membership[]; status: "Active" | "Pending" };
type Quota = { cpu: number; memory: number; storage: number; gpu: number };
type QuotaTarget = { kind: "organization" | "project"; name: string };
type Org = { name: string; slug: string; projects: number; admins: number; tone: string; quota: Quota };
type Project = { name: string; org: string; namespace: string; members: number; quota: "Applied" | "Pending" };

const initialOrgQuota: Quota = { cpu: 512, memory: 1024, storage: 16, gpu: 64 };
const initialProjectQuotas: Record<string, Quota> = {
  "LLM 推理": { cpu: 128, memory: 256, storage: 4, gpu: 16 },
  "模型训练": { cpu: 64, memory: 128, storage: 2, gpu: 8 },
  "视觉研究": { cpu: 64, memory: 128, storage: 4, gpu: 8 },
};
const quotaLabels: { key: keyof Quota; label: string; unit: string }[] = [
  { key: "cpu", label: "CPU", unit: "cores" },
  { key: "memory", label: "Memory", unit: "GiB" },
  { key: "storage", label: "PVC Storage", unit: "TiB" },
  { key: "gpu", label: "GPU", unit: "cards" },
];

const initialPeople: Person[] = [
  { name: "Alice Chen", email: "alice.chen@cubestack.io", initials: "AC", color: "blue", platformRole: "Platform Admin", memberships: [{ scope: "Suanova", kind: "organization", role: "Org Admin" }, { scope: "LLM 推理", kind: "project", role: "Project Admin" }, { scope: "模型训练", kind: "project", role: "Project Admin" }], status: "Active" },
  { name: "Bob Wang", email: "bob.wang@cubestack.io", initials: "BW", color: "cyan", platformRole: null, memberships: [{ scope: "Healthcare AI", kind: "organization", role: "Org Admin" }, { scope: "医疗 RAG", kind: "project", role: "Project Admin" }], status: "Active" },
  { name: "David Li", email: "david.li@cubestack.io", initials: "DL", color: "violet", platformRole: null, memberships: [{ scope: "Suanova", kind: "organization", role: "Org Admin" }, { scope: "LLM 推理", kind: "project", role: "Project Admin" }, { scope: "视觉研究", kind: "project", role: "Project User" }], status: "Active" },
  { name: "Carol Zhang", email: "carol.zhang@cubestack.io", initials: "CZ", color: "green", platformRole: null, memberships: [{ scope: "LLM 推理", kind: "project", role: "Project User" }, { scope: "视觉研究", kind: "project", role: "Project User" }], status: "Active" },
  { name: "Lin Sun", email: "lin.sun@cubestack.io", initials: "LS", color: "orange", platformRole: null, memberships: [{ scope: "Suanova", kind: "organization", role: "Org Admin" }, { scope: "模型训练", kind: "project", role: "Project Admin" }, { scope: "医疗 RAG", kind: "project", role: "Project User" }], status: "Active" },
];

const roleOrder: Role[] = ["Platform Admin", "Org Admin", "Project Admin", "Project User"];
const initialOrganizations: Org[] = [
  { name: "Suanova", slug: "org_suanova", projects: 5, admins: 2, tone: "violet", quota: { cpu: 512, memory: 1024, storage: 16, gpu: 64 } },
  { name: "Healthcare AI", slug: "org_healthcare", projects: 8, admins: 3, tone: "green", quota: { cpu: 512, memory: 1024, storage: 16, gpu: 64 } },
  { name: "Research Lab", slug: "org_research", projects: 3, admins: 1, tone: "blue", quota: { cpu: 512, memory: 1024, storage: 16, gpu: 64 } },
];
const initialProjects: Project[] = [
  { name: "LLM 推理", org: "Suanova", namespace: "llm-inference", members: 12, quota: "Applied" },
  { name: "模型训练", org: "Suanova", namespace: "model-training", members: 8, quota: "Applied" },
  { name: "医疗 RAG", org: "Healthcare AI", namespace: "healthcare-rag", members: 5, quota: "Pending" },
  { name: "视觉研究", org: "Research Lab", namespace: "vision-research", members: 9, quota: "Applied" },
];
const keycloakUsers = [
  { name: "Taylor Lee", email: "taylor.lee@cubestack.io", sub: "kc_73f2...d91a", bound: false },
  { name: "Morgan Yu", email: "morgan.yu@cubestack.io", sub: "kc_0a6c...9e33", bound: false },
  { name: "Alice Chen", email: "alice.chen@cubestack.io", sub: "kc_48a1...b027", bound: true },
];
const initialEvents = [
  { action: "Role changed", target: "Bob Wang → Project Admin", actor: "Alice Chen", time: "10:32 AM", result: "Success" },
  { action: "Member added", target: "David Li · LLM Inference", actor: "Bob Wang", time: "09:45 AM", result: "Success" },
  { action: "Quota updated", target: "Suanova · GPU 8 → 12", actor: "Alice Chen", time: "Yesterday", result: "Success" },
  { action: "Member removed", target: "Lin Sun · Model Training", actor: "Bob Wang", time: "Yesterday", result: "Blocked" },
];

function Glyph({ name, size = 18 }: { name: string; size?: number }) {
  const paths: Record<string, React.ReactNode> = {
    brand: <><path d="M12 2 21 7v10l-9 5-9-5V7l9-5Z"/><path d="m12 12 9-5M12 12v10M12 12 3 7"/></>,
    shield: <><path d="M12 3 20 6v5c0 5-3.4 8-8 10-4.6-2-8-5-8-10V6l8-3Z"/><path d="m9 12 2 2 4-4"/></>,
    users: <><path d="M16 20v-1.5a4 4 0 0 0-4-4H7a4 4 0 0 0-4 4V20"/><circle cx="9.5" cy="7" r="4"/><path d="M17 4a4 4 0 0 1 0 7.8M21 20v-1.5a4 4 0 0 0-3-3.87"/></>,
    org: <><rect x="3" y="7" width="18" height="14" rx="2"/><path d="M8 7V4h8v3M8 11v2m4-2v2m4-2v2M8 17v1m4-1v1m4-1v1"/></>,
    folder: <><path d="M3 7a2 2 0 0 1 2-2h5l2 2h7a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7Z"/><path d="M3 10h18"/></>,
    grid: <><rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="3" width="7" height="7" rx="1"/><rect x="3" y="14" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/></>,
    clock: <><circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/></>,
    plus: <path d="M12 5v14M5 12h14"/>,
    search: <><circle cx="10.8" cy="10.8" r="6.8"/><path d="m16 16 4.5 4.5"/></>,
    chevron: <path d="m9 18 6-6-6-6"/>,
  };
  return <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">{paths[name] || paths.grid}</svg>;
}

const navItems: { id: Section; label: string; icon: string }[] = [
  { id: "users", label: "用户", icon: "users" },
  { id: "organizations", label: "组织", icon: "org" },
  { id: "projects", label: "项目", icon: "folder" },
  { id: "quota", label: "额度管理", icon: "org" },
  { id: "roles", label: "角色与权限", icon: "shield" },
  { id: "audit", label: "审计日志", icon: "clock" },
];

const SECTION_HASHES: Section[] = ["users", "organizations", "projects", "project-detail", "quota", "roles", "audit"];

export default function AccessControlPage() {
  const [section, setSection] = useState<Section>("users");
  const [people, setPeople] = useState(initialPeople);
  const [organizations, setOrganizations] = useState(initialOrganizations);
  const [projects, setProjects] = useState(initialProjects);
  const [events, setEvents] = useState(initialEvents);
  const [query, setQuery] = useState("");
  const [roleFilter, setRoleFilter] = useState("All roles");
  const [dialog, setDialog] = useState<"member" | "role" | "remove" | "quota" | "create-user" | "create-organization" | "create-project" | null>(null);
  const [selected, setSelected] = useState<Person>(initialPeople[0]);
  const [toast, setToast] = useState("");
  const [selectedKcUsers, setSelectedKcUsers] = useState<string[]>([]);
  const [projectTab, setProjectTab] = useState("Members");
  const [selectedProject, setSelectedProject] = useState("LLM 推理");
  const [projectQuotas, setProjectQuotas] = useState(initialProjectQuotas);
  const [quotaTarget, setQuotaTarget] = useState<QuotaTarget>({ kind: "organization", name: "Suanova" });
  const [quotaDraft, setQuotaDraft] = useState<Quota>(initialOrgQuota);
  const orgQuota = organizations.find((org) => org.name === "Suanova")?.quota ?? initialOrgQuota;
  const allocatedQuota = useMemo(() => Object.values(projectQuotas).reduce((total, quota) => ({
    cpu: total.cpu + quota.cpu,
    memory: total.memory + quota.memory,
    storage: total.storage + quota.storage,
    gpu: total.gpu + quota.gpu,
  }), { cpu: 0, memory: 0, storage: 0, gpu: 0 }), [projectQuotas]);
  const quotaTargetAllocation = quotaTarget.kind === "organization" ? allocatedQuota : projectQuotas[quotaTarget.name] ?? initialProjectQuotas["LLM 推理"];

  function go(next: Section) {
    setSection(next);
    if (typeof window !== "undefined") {
      window.history.replaceState(null, "", `#${next}`);
      window.dispatchEvent(new Event("hashchange"));
    }
  }

  useEffect(() => {
    const sync = () => {
      const next = window.location.hash.replace(/^#/, "") as Section;
      if (!SECTION_HASHES.includes(next)) return;
      // Only touch state when the URL really points at another section: a
      // redundant update can land while the router is mid-render.
      setSection((current) => (current === next ? current : next));
    };
    // Defer the first read: it runs on mount, which may coincide with the
    // router rendering the new route.
    const initial = window.setTimeout(sync, 0);
    window.addEventListener("hashchange", sync);
    window.addEventListener("popstate", sync);
    return () => {
      window.clearTimeout(initial);
      window.removeEventListener("hashchange", sync);
      window.removeEventListener("popstate", sync);
    };
  }, []);

  const visiblePeople = useMemo(() => people.filter((person) => {
    const matchesQuery = `${person.name} ${person.email} ${person.memberships.map((membership) => membership.scope).join(" ")}`.toLowerCase().includes(query.toLowerCase());
    return matchesQuery && (roleFilter === "All roles" || person.platformRole === roleFilter || person.memberships.some((membership) => membership.role === roleFilter));
  }), [people, query, roleFilter]);

  function announce(message: string) {
    setToast(message);
    window.setTimeout(() => setToast(""), 2600);
  }

  function saveMember(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    const email = String(data.get("email") || "").trim();
    const name = String(data.get("name") || "").trim() || email.split("@")[0];
    const role = String(data.get("role") || "Project User") as Role;
    if (!email) return;
    const fresh: Person = { name, email, initials: name.split(/\s+/).map((part) => part[0]).join("").slice(0, 2).toUpperCase(), color: "blue", platformRole: null, memberships: [{ scope: "LLM 推理", kind: "project", role }], status: "Active" };
    setPeople((current) => [fresh, ...current]);
    setEvents((current) => [{ action: "Member added", target: `${name} · LLM Inference`, actor: "Alice Chen", time: "Just now", result: "Success" }, ...current]);
    setDialog(null);
    setQuery("");
    go("users");
    announce(`${name} 已加入项目`);
  }

  function saveRole(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const scope = String(form.get("scope") || "");
    const role = String(form.get("role") || "Project User") as Role;
    const current = selected.memberships.find((membership) => membership.scope === scope);
    if (!current) return;
    const sameScopeAdmins = people.reduce((total, person) => total + person.memberships.filter((membership) => membership.scope === scope && membership.role === "Project Admin").length, 0);
    if (current.role === "Project Admin" && role !== "Project Admin" && sameScopeAdmins < 2) {
      announce(`无法降级 ${scope} 的最后一位 Project Admin，请先授予其他成员管理员角色`);
      return;
    }
    setPeople((people) => people.map((person) => person.email === selected.email ? { ...person, memberships: person.memberships.map((membership) => membership.scope === scope ? { ...membership, role } : membership) } : person));
    setEvents((events) => [{ action: "Role changed", target: `${selected.name} · ${scope} → ${role}`, actor: "Alice Chen", time: "just now", result: "Success" }, ...events]);
    setDialog(null);
    announce(`${selected.name} 在 ${scope} 的角色已更新`);
  }

  function saveOrganization(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const name = String(form.get("name") || "").trim();
    const slug = String(form.get("slug") || "").trim();
    if (!name || !slug) return;
    const quota: Quota = {
      cpu: Number(form.get("cpu")) || 0,
      memory: Number(form.get("memory")) || 0,
      storage: Number(form.get("storage")) || 0,
      gpu: Number(form.get("gpu")) || 0,
    };
    setOrganizations((current) => [{ name, slug, projects: 0, admins: 1, tone: "violet", quota }, ...current]);
    setEvents((current) => [{ action: "组织已创建", target: `${name} · ${slug}`, actor: "Alice Chen", time: "just now", result: "Success" }, ...current]);
    setDialog(null);
    announce(`组织 ${name} 已创建`);
  }

  function saveProject(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const name = String(form.get("name") || "").trim();
    const org = String(form.get("org") || "Suanova");
    if (!name) return;
    const quota: Quota = {
      cpu: Number(form.get("cpu")) || 0,
      memory: Number(form.get("memory")) || 0,
      storage: Number(form.get("storage")) || 0,
      gpu: Number(form.get("gpu")) || 0,
    };
    setProjects((current) => [{ name, org, namespace: name, members: 1, quota: "Pending" }, ...current]);
    setProjectQuotas((current) => ({ ...current, [name]: quota }));
    setEvents((current) => [{ action: "项目已创建", target: `${name} · ${org}`, actor: "Alice Chen", time: "just now", result: "Success" }, ...current]);
    setDialog(null);
    announce(`项目 ${name} 已创建，配额正在下发`);
  }

  function syncKeycloakUsers() {
    const chosen = keycloakUsers.filter((user) => !user.bound && selectedKcUsers.includes(user.email));
    if (chosen.length === 0) return;
    setPeople((current) => [...chosen.map((user) => ({ name: user.name, email: user.email, initials: user.name.split(/\s+/).map((part) => part[0]).join("").slice(0, 2).toUpperCase(), color: "blue", platformRole: null, memberships: [], status: "Active" as const })), ...current]);
    setEvents((current) => [{ action: "用户已同步", target: `${chosen.length} 个 Principal · 身份绑定完成`, actor: "Alice Chen", time: "just now", result: "Success" }, ...current]);
    setSelectedKcUsers([]);
    setDialog(null);
    announce(`已同步 ${chosen.length} 个用户`);
  }

  function openQuotaEditor(target: QuotaTarget) {
    setQuotaTarget(target);
    const source = target.kind === "organization" ? organizations.find((org) => org.name === target.name)?.quota ?? initialOrgQuota : projectQuotas[target.name] ?? initialProjectQuotas["LLM 推理"];
    setQuotaDraft({ ...source });
    setDialog("quota");
  }

  function saveQuota(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const nextQuota = Object.fromEntries(quotaLabels.map(({ key }) => [key, Number(form.get(key)) || 0])) as Quota;
    const overLimit = quotaLabels.find(({ key }) => quotaTarget.kind === "organization" ? nextQuota[key] < allocatedQuota[key] : nextQuota[key] > orgQuota[key] - allocatedQuota[key] + quotaTargetAllocation[key]);
    if (overLimit) {
      announce(quotaTarget.kind === "organization" ? `组织 ${overLimit.label} 上限不能低于已分配总量 ${allocatedQuota[overLimit.key]} ${overLimit.unit}` : `项目 ${overLimit.label} 配额超出组织可用额度 ${Math.max(0, orgQuota[overLimit.key] - allocatedQuota[overLimit.key] + quotaTargetAllocation[overLimit.key])} ${overLimit.unit}`);
      return;
    }
    if (quotaTarget.kind === "organization") setOrganizations((current) => current.map((org) => org.name === quotaTarget.name ? { ...org, quota: nextQuota } : org));
    else setProjectQuotas((current) => ({ ...current, [quotaTarget.name]: nextQuota }));
    setEvents((current) => [{ action: "配额更新", target: `${quotaTarget.name} · CPU ${nextQuota.cpu} · GPU ${nextQuota.gpu}`, actor: "Alice Chen", time: "刚刚", result: "Success" }, ...current]);
    setDialog(null);
    announce(`${quotaTarget.name} 配额已更新 · 新版本下发中`);
  }

  function removeMember() {
    setPeople((current) => current.filter((person) => person.email !== selected.email));
    setEvents((current) => [{ action: "Member removed", target: selected.name, actor: "Alice Chen", time: "Just now", result: "Success" }, ...current]);
    setDialog(null);
    announce(`${selected.name} 已移除`);
  }

  const roleText = (role: Role | null) => role ? ({ "Platform Admin": "平台管理员", "Org Admin": "组织管理员", "Project Admin": "项目管理员", "Project User": "项目成员" } as Record<Role, string>)[role] : "未分配";
  const roleClass = (role: Role | null) => `ac-${["blue", "teal", "purple", "orange"][role ? roleOrder.indexOf(role) : 0]}`;
  const toneClass = (index: number) => `ac-${["blue", "teal", "purple", "orange", "green"][index % 5]}`;
  const initialsOf = (name: string) => name.split(/\s+/).map((part) => part[0]).join("").slice(0, 2).toUpperCase();
  const activeCount = people.filter((person) => person.status === "Active").length;
  const pendingCount = people.filter((person) => person.status === "Pending").length;
  const statusChip = (status: Person["status"]) => status === "Active"
    ? <span className="status status-green">活跃</span>
    : <span className="status status-orange">待激活</span>;
  const orgNamesOf = (person: Person) => person.memberships.filter((m) => m.kind === "organization").map((m) => m.scope);
  const isLastProjectAdmin = selected.memberships.some((membership) => membership.role === "Project Admin" && people.reduce((total, person) => total + person.memberships.filter((other) => other.scope === membership.scope && other.role === "Project Admin").length, 0) < 2);
  const pageTitle = section === "project-detail" ? "LLM 推理" : section === "users" ? "成员目录" : section === "organizations" ? "组织管理" : section === "projects" ? "项目管理" : navItems.find((item) => item.id === section)?.label ?? "总览";
  const pageDescriptions: Partial<Record<Section, string>> = {
    users: "管理平台用户及其成员关系。主体（Principal）预先创建并与 Keycloak 身份绑定。",
    organizations: "管理组织、组织管理员与配额。仅平台管理员可创建或删除组织。",
    projects: "管理项目及其成员。每个项目与一个 Kubernetes 命名空间 1:1 对应。",
    "project-detail": "所属组织：Suanova · 命名空间：llm-inference · namespace_ready ✓",
    quota: "管理组织额度与项目分配。项目分配合计不得超过组织额度。",
    roles: "内置角色与权限矩阵。角色遵循可信管理员继承链：platform_admin ⊇ org_admin ⊇ project_admin ⊇ project_user。",
    audit: "访问控制操作的 append-only 审计事件。通过 request_id 与登录及决策日志关联。",
  };

  return (
    <div className={styles.page}>


        <div className="ac-root">
          <div className="page-head" data-od-id="page-head">
            <div>
              <h1>{pageTitle}</h1>
              <p>{section === "users" ? `${people.length} 位用户 · ${organizations.length} 个组织` : pageDescriptions[section] ?? ""}</p>
            </div>
            <div className="row wrap">
              {section === "users" ? <button type="button" className="btn primary" data-od-id="create-user-btn" onClick={() => { setSelectedKcUsers([]); setDialog("create-user"); }}><Icon name="plus" size={16} />创建用户</button> : section === "organizations" || section === "projects" ? <button type="button" className="btn primary" data-od-id={section === "organizations" ? "create-org-btn" : "create-project-btn"} onClick={() => setDialog(section === "organizations" ? "create-organization" : "create-project")}><Icon name="plus" size={16} />{section === "organizations" ? "创建组织" : "创建项目"}</button> : section === "project-detail" ? <button type="button" className="btn primary" onClick={() => go("projects")}>管理成员</button> : null}
            </div>
          </div>

          {section === "quota" && <section className="ac-root" data-od-id="ac-quota">
            <div className="panel ac-list" style={{ padding: 0 }}>
              <div className="ac-tools row wrap between">
                <div className="row wrap" style={{ gap: 26 }}>
                  {quotaLabels.map(({ key, label, unit }) => <div key={key} className={styles.quotaMetric} style={{ padding: "0 0 0 12px" }}><span>{label} 额度</span><b>{orgQuota[key]} {unit}</b><small>已分配 {allocatedQuota[key]} · 剩余 {orgQuota[key] - allocatedQuota[key]} {unit}</small></div>)}
                </div>
                <div className="row wrap ac-tools-input">
                  <button type="button" className="btn" onClick={() => openQuotaEditor({ kind: "organization", name: "Suanova" })}>设置组织额度</button>
                </div>
              </div>
              <div className="row between" style={{ padding: "20px 24px 0" }}>
                <div><h2 style={{ fontSize: 18 }}>项目额度分配</h2><p className="muted small">额度是组织上限中的分配值，不是瞬时用量保证。</p></div>
              </div>
              <div className="table-wrap ac-table" style={{ marginTop: 14 }}>
                <table>
                  <thead><tr><th>项目</th><th>组织</th><th>CPU</th><th>Memory</th><th>PVC Storage</th><th>GPU</th><th>下发</th><th /></tr></thead>
                  <tbody>{projects.map((project) => {
                    const quota = projectQuotas[project.name];
                    const used = quota ? { cpu: Math.round(quota.cpu * 0.72), memory: Math.round(quota.memory * 0.64), storage: Math.round(quota.storage * 0.45 * 10) / 10, gpu: Math.round(quota.gpu * 0.62) } : null;
                    return <tr key={project.namespace}>
                      <td><b>{project.name}</b><small className="muted" style={{ display: "block" }}>{project.org}</small></td>
                      <td>{project.org}</td>
                      <td>{quota ? <span className="ac-meter"><span className="row between"><span>{used!.cpu} / {quota.cpu} cores</span><b>{Math.round(used!.cpu / quota.cpu * 100)}%</b></span><span className="ac-track"><span style={{ width: `${Math.min(100, Math.round(used!.cpu / quota.cpu * 100))}%` }} /></span></span> : "—"}</td>
                      <td>{quota ? `${quota.memory} GiB` : "—"}</td>
                      <td>{quota ? `${quota.storage} TiB` : "—"}</td>
                      <td>{quota ? `${quota.gpu} cards` : "—"}</td>
                      <td>{project.quota === "Applied" ? <span className="status status-green">已生效</span> : <span className="status status-orange">待确认</span>}</td>
                      <td><button type="button" className="btn sm" onClick={() => { setSelectedProject(project.name); openQuotaEditor({ kind: "project", name: project.name }); }}>编辑额度</button></td>
                    </tr>;
                  })}</tbody>
                </table>
              </div>
              <div className={styles.tableFoot}><span>合计分配：CPU {allocatedQuota.cpu} cores · Memory {allocatedQuota.memory} GiB · Storage {allocatedQuota.storage} TiB · GPU {allocatedQuota.gpu} cards</span><span>组织额度：CPU {orgQuota.cpu} cores</span></div>
            </div>
          </section>}

          {section === "users" && <section className="ac-root" data-od-id="ac-users">
            <div className="panel ac-list ac-directory">
              <div className="ac-tools row wrap between">
                <div className="segmented" role="tablist">
                  <button type="button" role="tab" aria-selected={roleFilter === "All roles" && !query} className={roleFilter === "All roles" && !query ? "active" : ""} onClick={() => { setRoleFilter("All roles"); setQuery(""); }}>全部用户 {people.length}</button>
                  <button type="button" role="tab" aria-selected={false} onClick={() => setQuery("")}>活跃 {activeCount}</button>
                  <button type="button" role="tab" aria-selected={false} onClick={() => setQuery("")}>待激活 {pendingCount}</button>
                  <button type="button" role="tab" aria-selected={false} onClick={() => setQuery("")}>已禁用 0</button>
                </div>
                <div className="row wrap ac-tools-input">
                  <select className={styles.select + " select"} aria-label="全部角色" value={roleFilter} onChange={(event) => setRoleFilter(event.target.value)}>
                    <option value="All roles">全部角色</option>
                    {roleOrder.map((role) => <option key={role} value={role}>{roleText(role)}</option>)}
                  </select>
                  <label className="ac-search">
                    <Icon name="search" size={16} />
                    <input type="search" className="input" placeholder="搜索姓名、邮箱或组织" aria-label="搜索姓名、邮箱或组织" value={query} onChange={(event) => setQuery(event.target.value)} />
                  </label>
                </div>
              </div>
              <div className="ac-book">
                <section className="ac-roster" aria-label="成员列表">
                  <div className="table-wrap ac-table">
                    <table>
                      <thead><tr><th>用户</th><th>组织</th><th>角色</th><th>成员关系（组织 / 项目）</th><th>状态</th><th>操作</th></tr></thead>
                      <tbody>{visiblePeople.map((person) => (
                        <tr key={person.email} aria-selected={selected.email === person.email} style={{ cursor: "pointer", background: selected.email === person.email ? "color-mix(in srgb, var(--tint) 75%, var(--surface))" : undefined }} onClick={() => setSelected(person)} data-od-id={`ac-user-row-${person.email}`}>
                          <td><span className="row ac-address"><span className={`ac-avatar ${toneClass(people.indexOf(person))}`}>{person.initials || initialsOf(person.name)}</span><span><b>{person.name}</b><small>{person.email}</small></span></span></td>
                          <td className="ac-org-cell">{orgNamesOf(person)[0] ?? "未加入组织"}</td>
                          <td><span className={`ac-role ${roleClass(person.platformRole)}`}>{roleText(person.platformRole)}</span></td>
                          <td><div className={styles.memberTags}>{person.memberships.map((membership) => <span className={styles.memberTag} key={`${membership.scope}-${membership.role}`}><span className={styles.memberScope}>{membership.scope}</span><span className={`${styles.roleBadge} ${styles[`badge${roleOrder.indexOf(membership.role)}`]}`}>{membership.role}</span></span>)}{person.memberships.length === 0 ? <span className={styles.dash}>未加入组织或项目</span> : null}</div></td>
                          <td>{statusChip(person.status)}</td>
                          <td><div className="row" style={{ gap: 12 }}><button type="button" className="link" onClick={(event) => { event.stopPropagation(); setSelected(person); setDialog("role"); }}>编辑角色</button><button type="button" className="link" style={{ color: "var(--red)" }} onClick={(event) => { event.stopPropagation(); setSelected(person); setDialog("remove"); }}>移除</button></div></td>
                        </tr>
                      ))}</tbody>
                    </table>
                  </div>
                  {visiblePeople.length === 0 && <div className="empty">未找到匹配的用户</div>}
                  <div className="ac-footer row between"><span>共 {visiblePeople.length} 人</span><div className="row"><button type="button" className="icon-btn" aria-label="上一页"><Icon name="chevron-left" size={16} /></button><span>1 / 1</span><button type="button" className="icon-btn" aria-label="下一页"><Icon name="chevron-right" size={16} /></button></div></div>
                </section>
                <aside className="ac-profile" aria-label="用户资料">
                  <div className="ac-cover" aria-hidden="true">
                    <svg viewBox="0 0 400 118" preserveAspectRatio="none">
                      <g stroke="currentColor" fill="none" strokeWidth=".72">
                        {Array.from({ length: 26 }, (_, i) => <ellipse key={i} cx={285 + i * 4} cy={120 - i * 2} rx={195 - i * 3} ry="69" transform={`rotate(${-34 + i * 0.74} 290 80)`} />)}
                      </g>
                    </svg>
                  </div>
                  <div className="ac-person">
                    <div className="row between ac-bust">
                      <span className={`ac-avatar ${toneClass(people.indexOf(selected))}`}>{selected.initials || initialsOf(selected.name)}</span>
                      {statusChip(selected.status)}
                    </div>
                    <div className="ac-pname">{selected.name}</div>
                    <button type="button" className="ac-mail row" title="复制邮箱" onClick={() => { navigator.clipboard?.writeText(selected.email).catch(() => undefined); announce("邮箱已复制"); }}>{selected.email} <Icon name="copy" size={14} /></button>
                    <div className="ac-facts">
                      <div className="row between ac-line"><span className="muted">所属组织</span><div>{orgNamesOf(selected).length ? orgNamesOf(selected).map((name) => <button key={name} type="button" className="link" onClick={() => go("organizations")}>{name}</button>) : <span className="muted">未加入组织</span>}</div></div>
                      <div className="row between ac-line"><span className="muted">平台角色</span><div><span className={`ac-role ${roleClass(selected.platformRole)}`}>{roleText(selected.platformRole)}</span></div></div>
                    </div>
                    <h4>参与项目 <span>{selected.memberships.filter((m) => m.kind === "project").length}</span></h4>
                    <div className="ac-project-tags">
                      {selected.memberships.filter((m) => m.kind === "project").map((m) => <button key={m.scope} type="button" className="ac-tag" onClick={() => go("projects")}><Icon name="folder" size={15} />{m.scope} <Icon name="arrow-up-right" size={14} /></button>)}
                      {selected.memberships.every((m) => m.kind !== "project") && <span className="small muted">暂无项目</span>}
                    </div>
                    <h4>权限范围</h4>
                    <p className="muted">{selected.platformRole === "Platform Admin" ? "管理所有组织、账号与集群资源。" : selected.platformRole === "Org Admin" ? "管理所属组织内的项目和成员。" : selected.platformRole === "Project Admin" ? "管理所属项目内的成员和计算资源。" : selected.platformRole === "Project User" ? "在已加入的项目中使用分配的资源。" : "尚未分配角色。"}</p>
                    <div className="ac-person-actions">
                      <button type="button" className="btn primary" onClick={() => setDialog("role")}><Icon name="pencil" size={16} />编辑用户</button>
                      <button type="button" className="btn" onClick={() => { setDialog("remove"); }}>{selected.status === "Active" ? "禁用账号" : "启用账号"}</button>
                    </div>
                  </div>
                </aside>
              </div>
            </div>
          </section>}

          {section === "organizations" && <section className="ac-root" data-od-id="ac-organizations">
            <div className="panel ac-list">
              <div className="ac-tools row wrap between">
                <label className="ac-search">
                  <Icon name="search" size={16} />
                  <input type="search" className="input" placeholder="搜索组织名称或标识" aria-label="搜索组织名称或标识" value={query} onChange={(event) => setQuery(event.target.value)} />
                </label>
                {query && <button type="button" className="btn sm" onClick={() => setQuery("")}>清除</button>}
              </div>
              <div>
                {organizations.filter((item) => `${item.name} ${item.slug}`.toLowerCase().includes(query.toLowerCase())).map((org, index) => {
                  const orgMembers = people.filter((person) => orgNamesOf(person).includes(org.name));
                  return <article className="ac-entity" key={org.slug}>
                    <div className="row"><span className={`ac-icon ${toneClass(index)}`}><Icon name="building-2" size={20} /></span><div><button type="button" className="ac-title" onClick={() => openQuotaEditor({ kind: "organization", name: org.name })}>{org.name}</button><p className="muted small">{org.slug}</p></div></div>
                    <div><small>团队成员</small><button type="button" className="ac-people row" onClick={() => announce(`${org.name} · ${orgMembers.length} 位成员`)}><span className="ac-faces">{orgMembers.slice(0, 4).map((person) => <span key={person.email} className={`ac-avatar ${toneClass(people.indexOf(person))}`}>{person.initials}</span>)}</span>{orgMembers.length} 人</button></div>
                    <div><small>管理范围</small>{org.projects} 个项目 · {org.admins} 位管理员</div>
                    <div><small>资源配额</small><b style={{ fontWeight: 550 }}>{org.quota.cpu} cores · {org.quota.memory} GiB · {org.quota.storage} TiB · {org.quota.gpu} GPU</b></div>
                    <div className="row ac-end"><button type="button" className="btn sm" onClick={() => openQuotaEditor({ kind: "organization", name: org.name })}>管理配额</button><button type="button" className="link" onClick={() => { go("projects"); setQuery(""); }}>查看项目</button></div>
                  </article>;
                })}
                {organizations.filter((item) => `${item.name} ${item.slug}`.toLowerCase().includes(query.toLowerCase())).length === 0 && <div className="empty">未找到组织</div>}
              </div>
            </div>
          </section>}

          {section === "projects" && <section className="ac-root" data-od-id="ac-projects">
            <div className="panel ac-list">
              <div className="ac-tools row wrap between">
                <div className="row wrap ac-tools-input">
                  <select className={styles.select + " select"} aria-label="全部组织"><option>全部组织</option>{organizations.map((org) => <option key={org.slug}>{org.name}</option>)}</select>
                  <select className={styles.select + " select"} aria-label="全部角色"><option>全部角色</option><option>管理员</option><option>成员</option></select>
                </div>
                <label className="ac-search">
                  <Icon name="search" size={16} />
                  <input type="search" className="input" placeholder="搜索项目、组织或 namespace" aria-label="搜索项目、组织或 namespace" value={query} onChange={(event) => setQuery(event.target.value)} />
                </label>
              </div>
              <div className="table-wrap ac-table">
                <table>
                  <thead><tr><th>项目</th><th>组织</th><th>Namespace</th><th>成员</th><th>配额下发</th><th>状态</th><th /></tr></thead>
                  <tbody>{projects.filter((item) => `${item.name} ${item.org} ${item.namespace}`.toLowerCase().includes(query.toLowerCase())).map((project) => <tr key={project.namespace}>
                    <td><span className="row" style={{ gap: 10 }}><span className={`ac-icon ${toneClass(projects.indexOf(project))}`} style={{ width: 32, height: 32, borderRadius: 9 }}><Icon name="folder" size={16} /></span><b>{project.name}</b></span></td>
                    <td>{project.org}</td>
                    <td><code>{project.namespace}</code></td>
                    <td>{project.members}</td>
                    <td><div className={styles.projectQuotaCell}><span className={project.quota === "Applied" ? styles.appliedTag : styles.pendingTag}><i />{project.quota}</span><small>GPU {projectQuotas[project.name]?.gpu ?? 0} / {orgQuota.gpu}</small><button type="button" onClick={() => { setSelectedProject(project.name); openQuotaEditor({ kind: "project", name: project.name }); }}>管理配额</button></div></td>
                    <td><span className="status status-green">正常</span></td>
                    <td><button type="button" className="btn sm" onClick={() => { setSelectedProject(project.name); setProjectTab("Members"); go("project-detail"); }}>查看</button></td>
                  </tr>)}</tbody>
                </table>
              </div>
              <div className={styles.tableFoot}>显示第 1–{projects.length} 条，共 {projects.length} 个项目</div>
            </div>
          </section>}


          {section === "project-detail" && <><div className={styles.tabs}>{["Overview", "Members", "Resources", "Quota", "Audit"].map((tab) => <button key={tab} className={`${styles.tab} ${projectTab === tab ? styles.tabOn : ""}`} onClick={() => setProjectTab(tab)}>{tab === "Overview" ? "总览" : tab === "Members" ? "成员" : tab === "Resources" ? "资源" : tab === "Quota" ? "配额" : "审计"}</button>)}</div>{projectTab === "Quota" ? <section className={styles.quotaBlock}><div className={styles.quotaTop}><div><h2>项目配额 · {selectedProject}</h2><p>配额是组织资源上限中的分配额度，不是瞬时用量保证。</p></div><button className={styles.buttonPrimary} onClick={() => openQuotaEditor({ kind: "project", name: selectedProject })}>编辑配额</button></div><div className={styles.quotaBars}>{quotaLabels.map(({key,label,unit}) => { const current = projectQuotas[selectedProject] ?? initialProjectQuotas["LLM 推理"]; const used = Math.round(current[key] * ({cpu:.62,memory:.72,storage:.54,gpu:.48}[key] ?? .5)); const percent = Math.min(100,Math.round(used/current[key]*100)); return <QuotaBar key={key} label={label} used={used} limit={current[key]} unit={unit} percent={percent}/>; })}</div><div className={styles.allocationNotice}><span className={styles.infoMark}>i</span><span>组织当前剩余：CPU {orgQuota.cpu - allocatedQuota.cpu} cores · Memory {orgQuota.memory - allocatedQuota.memory} GiB · Storage {orgQuota.storage - allocatedQuota.storage} TiB · GPU {orgQuota.gpu - allocatedQuota.gpu} cards。项目调整需保持分配合计不超过组织上限。</span></div><div className={styles.rolloutLine}><span className={styles.appliedTag}><i/> desired_version 4</span><span>→</span><span className={styles.pendingTag}><i/> applied_version 3 · 下发中</span></div></section> : projectTab === "Members" ? <section className={styles.sectionBlock}><div className={styles.sectionHead}><div><h2><Glyph name="users"/> 项目成员 <span className={styles.countTag}>12</span></h2><p>管理项目成员与角色。组织管理员自动继承管理员权限。</p></div><div className={styles.memberControls}><label className={styles.search}><Glyph name="search" size={17}/><input placeholder="搜索成员..." value={query} onChange={(event) => setQuery(event.target.value)}/></label><select className={styles.select}><option>全部角色</option><option>管理员</option><option>用户</option></select><button className={styles.buttonPrimary} onClick={() => setDialog("member")}><Glyph name="plus" size={15}/>添加成员</button></div></div><PeopleTable people={visiblePeople} onEdit={(person) => { setSelected(person); setDialog("role"); }} onRemove={(person) => { setSelected(person); setDialog("remove"); }}/><div className={styles.tableFoot}>显示 1–{visiblePeople.length} 条，共 12 名成员</div></section> : <div className={styles.sectionBlock}><div className={styles.detailEmpty}><Glyph name={projectTab === "Overview" ? "grid" : projectTab === "Audit" ? "clock" : "folder"} size={24}/><b>{projectTab === "Overview" ? "项目概览" : projectTab === "Resources" ? "Kubernetes 资源" : "项目审计事件"}</b><span>此交互原型重点展示项目成员和配额管理。其他详情可通过上方标签切换。</span></div></div>}</>}

          {section === "roles" && <div className={styles.roleLayout}><section className={styles.sectionBlock}><div className={styles.sectionHead}><div><h2><Glyph name="shield"/> 角色层级</h2><p>平台 → 组织 → 项目；管理员权限单向继承，不反向授予</p></div><span className={styles.inheritBadge}>INHERITANCE ON</span></div><div className={styles.roleHierarchy}>{roleOrder.map((role, index) => <div key={role} className={styles.roleHierarchyItem}><div className={`${styles.roleIcon} ${styles[`roleTone${index}`]}`}><Glyph name={index < 2 ? (index === 0 ? "shield" : "org") : "users"} size={18}/></div><div className={styles.roleInfo}><b>{role}</b><code>{["platform_admin", "org_admin", "project_admin", "project_user"][index]}</code><small>{["全平台所有组织与项目的完整管理权限", "本组织所有项目的管理员权限", "管理本项目成员与全部业务资源", "读取项目、管理开发环境；仅访问自己的开发环境 / 虚拟机"][index]}</small></div>{index < 3 && <div className={styles.roleConnector}><span>inherits</span><i>↓</i></div>}</div>)}</div></section><section className={styles.sectionBlock}><div className={styles.sectionHead}><div><h2><Glyph name="grid"/> 权限矩阵</h2><p>控制面由 IAM DB 角色强一致判断</p></div><span className={styles.matrixHint}>Read only · v0.2</span></div><div className={styles.tableWrap}><table className={styles.matrix}><thead><tr><th>操作 / 资源</th>{roleOrder.map((role) => <th key={role}>{role.replace(" ", "\n")}</th>)}</tr></thead><tbody>{[["管理组织",1,0,0,0],["设置组织配额",1,0,0,0],["创建 / 删除项目",1,1,0,0],["分配项目配额",1,1,0,0],["管理项目成员",1,1,1,0],["管理开发环境",1,1,1,1],["管理推理服务",1,1,1,1],["管理虚拟机",1,1,1,0],["管理用户",1,1,1,0]].map(([label,...cells])=><tr key={String(label)}><td>{label}</td>{cells.map((allowed,index)=><td key={index}><span className={allowed ? styles.check : styles.dash}>{allowed ? "✓" : "—"}</span></td>)}</tr>)}</tbody></table></div><div className={styles.matrixNote}><span className={styles.infoMark}>i</span> Project User 仅能访问自己创建的 DevEnvironment / VM；InferenceService 可读项目内全部资源。</div></section><section className={`${styles.sectionBlock} ${styles.guardrail}`}><span className={styles.guardrailIcon}>!</span><div><b>安全边界</b><p>管理操作由 IAM 数据库角色授权；工作负载读写由 SpiceDB 检查。撤权立即写入 <code>blocked</code> 屏障，异步清理完成后再移除屏障。</p></div></section></div>}

          {section === "audit" && <section className={styles.sectionBlock}><div className={styles.sectionHead}><div><h2><Glyph name="clock"/> 审计日志 <span className={styles.countTag}>Append-only</span></h2><p>管理操作与授权变更 · request_id 串联端到端调用</p></div><button className={styles.buttonSecondary} onClick={() => announce("审计日志已导出（演示）")}>导出 CSV</button></div><div className={styles.toolbar}><label className={styles.search}><Glyph name="search" size={17}/><input placeholder="搜索 Actor、操作、目标或 Request ID..." value={query} onChange={(event) => setQuery(event.target.value)}/></label><select className={styles.select}><option>所有操作</option><option>成员变更</option><option>角色变更</option></select><select className={styles.select}><option>最近 30 天</option><option>最近 7 天</option></select></div><EventTable events={events.filter((event) => `${event.action} ${event.target} ${event.actor}`.toLowerCase().includes(query.toLowerCase()))} audit/></section>}

          <div className="vm-footlinks" style={{ justifyContent: "space-between" }}><span><b>CubeStack IAM</b> · unified identity &amp; authorization</span><span>管理面由 IAM DB 授权 · 数据面由 SpiceDB 决策</span></div>
        </div>

      {dialog && <div className={styles.modalBackdrop} role="presentation" onMouseDown={(event) => { if (event.target === event.currentTarget) setDialog(null); }}><section className={`${styles.dialog} ${dialog === "create-user" || dialog === "create-organization" || dialog === "create-project" ? styles.dialogWide : ""}`} role="dialog" aria-modal="true" aria-labelledby="modal-title"><div className={styles.modalHead}><div><div className={styles.eyebrow}>IAM · CONTROL PLANE</div><h2 id="modal-title">{dialog === "member" ? "添加项目成员" : dialog === "role" ? "编辑成员角色" : dialog === "remove" ? "移除项目成员" : dialog === "create-user" ? "同步 Keycloak 用户" : dialog === "create-organization" ? "创建组织" : dialog === "create-project" ? "创建项目" : "编辑资源配额"}</h2></div><button className={styles.modalClose} onClick={() => setDialog(null)} aria-label="关闭">×</button></div>
        {dialog === "member" && <form onSubmit={saveMember}><p className={styles.modalIntro}>从已预创建的主体中选择；Mockup 不调用真实 IAM API。</p><label className={styles.fieldLabel}>姓名<input required name="name" placeholder="例如：Taylor Lee" autoFocus/></label><label className={styles.fieldLabel}>邮箱 / Keycloak 身份<input required type="email" name="email" placeholder="name@company.com"/></label><label className={styles.fieldLabel}>项目角色<select name="role" defaultValue="Project User"><option>Project User</option><option>Project Admin</option></select></label><div className={styles.modalInfo}><span className={styles.infoMark}>i</span><span>撤销成员资格将立即写入 blocked 屏障，确保权限 fail-closed。</span></div><ModalButtons cancel={() => setDialog(null)} primary="添加成员"/></form>}
        {dialog === "role" && <form onSubmit={saveRole}><div className={styles.selectedPerson}><div className={`${styles.avatar} ${styles[selected.color]}`}>{selected.initials}</div><div><b>{selected.name}</b><small>{selected.email}</small></div></div><p className={styles.modalIntro}>一个用户可在多个组织与项目中拥有不同角色；请选择要调整的作用范围。</p><label className={styles.fieldLabel}>作用范围<select name="scope" defaultValue={selected.memberships[0]?.scope}>{selected.memberships.map((membership) => <option key={membership.scope} value={membership.scope}>{membership.scope} · {membership.kind === "organization" ? "组织" : "项目"}</option>)}</select></label><label className={styles.fieldLabel}>角色<select name="role" defaultValue={selected.memberships[0]?.role}>{roleOrder.map((role) => <option key={role}>{role}</option>)}</select></label><div className={styles.modalInfo}><span className={styles.infoMark}>i</span><span>降级角色采用 PATCH；成员移除仍使用 fail-closed 流程。</span></div><ModalButtons cancel={() => setDialog(null)} primary="保存角色"/></form>}
        {dialog === "create-organization" && <form onSubmit={saveOrganization}><p className={styles.modalIntro}>创建组织并指定首位管理员；组织是项目、成员与配额的管理边界。</p><div className={styles.formGrid}>
          <label className={styles.fieldLabel}>组织名称<input name="name" required placeholder="例如：Suanova Research" /></label>
          <label className={styles.fieldLabel}>组织 slug<input name="slug" required pattern="[a-z0-9-]+" placeholder="例如：suanova-research" /><small className={styles.fieldHint}>仅小写字母、数字和连字符，创建后不可更改。</small></label>
          <label className={styles.fieldLabel}>首位组织管理员<select name="admin" required defaultValue="alice.chen@cubestack.io">{people.map((person) => <option key={person.email} value={person.email}>{person.name} · {person.email}</option>)}</select></label>
          <label className={styles.fieldLabel}>CPU 配额 (cores)<input name="cpu" type="number" min="0" defaultValue="512" /></label>
          <label className={styles.fieldLabel}>Memory 配额 (GiB)<input name="memory" type="number" min="0" defaultValue="1024" /></label>
          <label className={styles.fieldLabel}>PVC Storage (TiB)<input name="storage" type="number" min="0" defaultValue="16" /></label>
          <label className={styles.fieldLabel}>GPU (cards)<input name="gpu" type="number" min="0" defaultValue="64" /><small className={styles.fieldHint}>组织额度可在创建后继续调整。</small></label>
        </div><div className={styles.modalInfo}><span className={styles.infoMark}>i</span><span>组织管理员自动继承其下所有项目的管理员权限；创建组织与审计事件在同一事务中写入。</span></div><ModalButtons cancel={() => setDialog(null)} primary="创建组织" /></form>}
        {dialog === "create-project" && <form onSubmit={saveProject}><p className={styles.modalIntro}>创建项目并分配组织配额；项目名称同时作为 Kubernetes Namespace，创建后不可更改。</p><div className={styles.formGrid}>
          <label className={styles.fieldLabel}>项目名称 / Project<input name="name" required pattern="[a-z0-9-]+" placeholder="例如：model-training" /></label>
          <label className={styles.fieldLabel}>所属组织<select name="org" defaultValue="Suanova">{organizations.map((org) => <option key={org.slug}>{org.name}</option>)}</select></label>
          <label className={styles.fieldLabel}>CPU 配额 (cores)<input name="cpu" type="number" min="0" defaultValue="8" /></label>
          <label className={styles.fieldLabel}>Memory 配额 (GiB)<input name="memory" type="number" min="0" defaultValue="16" /></label>
          <label className={styles.fieldLabel}>PVC Storage (TiB)<input name="storage" type="number" min="0" defaultValue="1" /></label>
          <label className={styles.fieldLabel}>GPU (cards)<input name="gpu" type="number" min="0" defaultValue="0" /></label>
        </div><div className={styles.modalInfo}><span className={styles.infoMark}>i</span><span>项目配额合计不能超过组织可用上限；保存后由 IAM Controller 异步下发 ResourceQuota。</span></div><ModalButtons cancel={() => setDialog(null)} primary="创建项目" /></form>}
        {dialog === "create-user" && <div><p className={styles.modalIntro}>选择一个或多个 Keycloak 用户；IAM 会为每个用户预创建 Principal 并绑定身份。</p><div className={styles.tableWrap}><table><thead><tr><th/><th>Keycloak 用户</th><th>subject (sub)</th><th>状态</th></tr></thead><tbody>{keycloakUsers.map((user) => {
          const checked = selectedKcUsers.includes(user.email);
          return <tr key={user.email} className={checked ? styles.selectedRow : ""} onClick={() => { if (user.bound) return; setSelectedKcUsers((current) => checked ? current.filter((email) => email !== user.email) : [...current, user.email]); }}>
            <td><input type="checkbox" checked={checked} disabled={user.bound} readOnly /></td>
            <td><b>{user.name}</b><small className={styles.tableSecondary}>{user.email}</small></td>
            <td><code>{user.sub}</code></td>
            <td>{user.bound ? <span className={styles.successTag}><i/>已绑定</span> : <span className={styles.pendingTag}><i/>未绑定</span>}</td>
          </tr>;
        })}</tbody></table></div><div className={styles.modalInfo}><span className={styles.infoMark}>i</span><span>已绑定的用户不会重复同步；subject 使用不可变 sub，issuer 必须与 token 中的 iss 原值一致。</span></div><div className={styles.modalActions}><button type="button" className={styles.buttonSecondary} onClick={() => setDialog(null)}>取消</button><button type="button" className={styles.buttonPrimary} disabled={selectedKcUsers.length === 0} onClick={syncKeycloakUsers}>{selectedKcUsers.length ? `同步 ${selectedKcUsers.length} 个用户` : "同步选中的用户"}</button></div></div>}
        {dialog === "remove" && <div>{isLastProjectAdmin ? <div className={styles.dangerCallout}><span>!</span><div><b>无法移除最后一位 Project Admin</b><p>{selected.name} 是此项目最后一位管理员。请先授予另一位成员 Project Admin 角色。</p></div></div> : <div className={styles.dangerCallout}><span>!</span><div><b>确认移除成员</b><p>移除 {selected.name} 的项目成员资格。IAM 会立即启用 blocked 屏障，并异步清理 SpiceDB 关系。</p></div></div>}<div className={styles.modalActions}><button type="button" className={styles.buttonSecondary} onClick={() => setDialog(null)}>取消</button>{isLastProjectAdmin ? <button type="button" className={styles.buttonPrimary} onClick={() => setDialog(null)}>知道了</button> : <button type="button" className={styles.buttonPrimary} onClick={removeMember}>确认移除</button>}</div></div>}
        {dialog === "quota" && <form onSubmit={saveQuota}><p className={styles.modalIntro}>{quotaTarget.kind === "organization" ? "设置组织资源总上限。已有项目分配不得超过新上限，低于已分配总额时将拒绝保存。" : "为项目分配组织配额；各项目分配总和不可超过组织上限。名称空间配额变更将异步下发。"}</p><div className={styles.quotaEditScope}><span>{quotaTarget.kind === "organization" ? "组织" : "项目"}</span><b>{quotaTarget.name}</b>{quotaTarget.kind === "project" && <small>组织上限：CPU {orgQuota.cpu} · Memory {orgQuota.memory} GiB · Storage {orgQuota.storage} TiB · GPU {orgQuota.gpu}</small>}</div><div className={styles.quotaInputGrid}>{quotaLabels.map(({key,label,unit}) => <label className={styles.fieldLabel} key={key}>{label} · {unit}<input type="number" min={quotaTarget.kind === "organization" ? allocatedQuota[key] : 0} max={quotaTarget.kind === "project" ? Math.max(0, orgQuota[key] - allocatedQuota[key] + quotaTargetAllocation[key]) : undefined} required name={key} value={quotaDraft[key]} onChange={(event) => setQuotaDraft((current) => ({ ...current, [key]: Number(event.target.value) || 0 }))}/><small>{quotaTarget.kind === "organization" ? `已分配 ${allocatedQuota[key]} ${unit}` : `项目已分配 ${quotaTargetAllocation[key]} ${unit} · 可调整上限 ${Math.max(0,orgQuota[key] - allocatedQuota[key] + quotaTargetAllocation[key])}`}</small></label>)}</div><div className={styles.modalInfo}><span className={styles.infoMark}>i</span><span>配额单位映射到 Kubernetes ResourceQuota：CPU cores、Memory GiB、PVC Storage TiB、GPU cards。保存后 IAM Controller 异步 reconcile。</span></div><div className={styles.modalActions}><button type="button" className={styles.buttonSecondary} onClick={() => setDialog(null)}>取消</button><button type="submit" className={styles.buttonPrimary}>保存并下发</button></div></form>}
      </section></div>}
      {toast && <div className={styles.toast} role="status"><span>✓</span>{toast}</div>}
    </div>
  );
}

function EventTable({ events, audit = false }: { events: typeof initialEvents; audit?: boolean }) {
  return <div className={styles.tableWrap}><table><thead><tr>{audit && <th>时间</th>}<th>操作</th><th>目标</th><th>执行者</th>{audit && <th>Request ID</th>}<th>结果</th></tr></thead><tbody>{events.map((event, index) => <tr key={`${event.action}-${event.target}-${index}`}>{audit && <td className={styles.mutedCell}>Nov {30-index}, 2026 · {event.time}</td>}<td><span className={styles.actionName}>{event.action}</span></td><td>{event.target}</td><td>{event.actor}</td>{audit && <td><code>req-{124356+index}</code></td>}<td><span className={event.result === "Success" ? styles.successTag : styles.deniedTag}><i/>{event.result}</span></td></tr>)}</tbody></table>{events.length === 0 && <div className={styles.emptyState}>没有符合条件的记录</div>}</div>;
}
function PeopleTable({ people, onEdit, onRemove }: { people: Person[]; onEdit: (person: Person) => void; onRemove: (person: Person) => void }) {
  return <div className={styles.tableWrap}><table><thead><tr><th>用户</th><th>平台角色</th><th>成员关系（组织 / 项目）</th><th>Principal ID</th><th>状态</th><th>操作</th></tr></thead><tbody>{people.map((person, index) => <tr key={person.email}>
    <td><span className={styles.userCell}><span className={`${styles.avatar} ${styles[person.color]}`}>{person.initials}</span><span><b>{person.name}</b><small>{person.email}</small></span></span></td>
    <td>{person.platformRole ? <span className={`${styles.roleBadge} ${styles[`badge${roleOrder.indexOf(person.platformRole)}`]}`}>{person.platformRole}</span> : <span className={styles.dash}>—</span>}</td>
    <td><div className={styles.memberTags}>{person.memberships.map((membership) => <span className={styles.memberTag} key={`${membership.scope}-${membership.role}`}><span className={styles.memberScope}>{membership.scope}</span><span className={`${styles.roleBadge} ${styles[`badge${roleOrder.indexOf(membership.role)}`]}`}>{membership.role}</span></span>)}{person.memberships.length === 0 ? <span className={styles.dash}>未加入组织或项目</span> : null}</div></td>
    <td><code>p_01J{["ABC", "DEF", "GHI", "JKL", "MNO"][index % 5]}</code></td>
    <td><span className={styles.activeText}><i/>{person.status}</span></td>
    <td><div className={styles.rowActions}><button type="button" onClick={() => onEdit(person)}>编辑角色</button><span/><button type="button" className={styles.removeAction} onClick={() => onRemove(person)}>移除</button></div></td>
  </tr>)}</tbody></table>{people.length === 0 && <div className={styles.emptyState}>未找到匹配的用户</div>}</div>;
}
function QuotaBar({ label, used, limit, unit, percent }: { label: string; used: number; limit: number; unit: string; percent: number }) {
  return <div className={styles.quotaBar}><div className={styles.quotaBarHead}><span>{label}</span><b>{used} / {limit} {unit}</b></div><div className={styles.quotaTrack}><span className={percent >= 85 ? styles.quotaHigh : ""} style={{ width: `${percent}%` }}/></div><div className={styles.quotaBarFoot}><span>已使用 {percent}%</span><span>组织上限由 Platform Admin 管理</span></div></div>;
}

function ModalButtons({ cancel, primary }: { cancel: () => void; primary: string }) {
  return <div className={styles.modalActions}><button type="button" className={styles.buttonSecondary} onClick={cancel}>取消</button><button type="submit" className={styles.buttonPrimary}>{primary}</button></div>;
}
