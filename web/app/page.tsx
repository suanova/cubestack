"use client";

// Compute Console landing (工作台), rebuilt to mirror the CubeStack
// interactive-design prototype: full-bleed hero with the cluster illustration
// and live stats, the workloads panel (services / environments / VMs) and the
// GPU allocation + attention panels. Every number is read from the cluster
// through /api/overview, /api/inferenceservices and /api/devenvironments.

import Link from "next/link";
import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties } from "react";

import type { DevEnvironmentSummary } from "@/app/api/devenvironments/route";
import type { InferenceServiceSummary } from "@/app/api/inferenceservices/route";
import type { OverviewSummary } from "@/app/api/overview/route";
import { useBranding, DEFAULT_BRAND } from "@/components/shell/brandingStore";
import { Icon, type UiIconName } from "@/components/ui/Icon";
import { ModelGlyph } from "@/components/ui/ModelGlyph";
import { apiFetch, withBasePath } from "@/lib/base-path";
import { useI18n } from "@/lib/i18n";
import { DEFAULT_DASHBOARD_NAME } from "@/lib/perses/config";
import { initialVMs } from "@/lib/vmSeed";

const WORK_PAGE_SIZE = 5;
type WorkTab = 0 | 1 | 2;

interface PoolChip {
  color: string;
  hint: string;
  label: string;
}

function relativeAge(iso: string | null, en: boolean): string {
  if (!iso) return "—";
  const ms = Date.now() - new Date(iso).getTime();
  if (!Number.isFinite(ms) || ms < 0) return "—";
  const days = Math.max(0, Math.floor(ms / 86_400_000));
  if (days === 0) return en ? "today" : "今天";
  return en ? `${days}d ago` : `${days} 天前`;
}

function Sparkline({ values }: { values: number[] }) {
  if (values.length < 2) return null;
  const max = Math.max(...values, 1);
  const min = Math.min(...values);
  const pts = values
    .map((v, i) => {
      const x = (i / (values.length - 1)) * 96;
      const y = 27 - ((v - min) / (max - min || 1)) * 21;
      return `${x.toFixed(1)} ${y.toFixed(1)}`;
    })
    .join(" L");
  return (
    <span className="mini-number">
      <svg viewBox="0 0 96 30" aria-hidden="true">
        <path d={`M${pts} L96 30 L0 30 Z`} fill="currentColor" opacity="0.12" />
        <path d={`M${pts}`} fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
      </svg>
    </span>
  );
}

export default function OverviewPage() {
  const { t, locale } = useI18n();
  const en = locale !== "zh-CN";
  const { title, subtitle } = useBranding();

  const [data, setData] = useState<OverviewSummary | null>(null);
  const [failed, setFailed] = useState(false);
  const [errorMsg, setErrorMsg] = useState("");
  const [reloadKey, setReloadKey] = useState(0);
  const [services, setServices] = useState<InferenceServiceSummary[]>([]);
  const [environments, setEnvironments] = useState<DevEnvironmentSummary[]>([]);

  const [workTab, setWorkTab] = useState<WorkTab>(0);
  const [workPage, setWorkPage] = useState(1);
  const [searchOpen, setSearchOpen] = useState(false);
  const [term, setTerm] = useState("");
  const [newOpen, setNewOpen] = useState(false);
  const [clusterOpen, setClusterOpen] = useState(false);
  const inputRef = useRef<HTMLInputElement | null>(null);
  const newMenuRef = useRef<HTMLDivElement | null>(null);

  const loadOverview = useCallback(() => {
    apiFetch("/api/overview")
      .then((res) => (res.ok ? res.json() : Promise.reject(new Error(`HTTP ${res.status}`))))
      .then((d: OverviewSummary) => {
        setData(d);
        setFailed(false);
        setErrorMsg("");
      })
      .catch((err: Error) => {
        setErrorMsg(err.message);
        setFailed(true);
      });
  }, []);

  useEffect(() => {
    let cancelled = false;
    let timer: ReturnType<typeof setInterval> | undefined;

    const load = () => {
      apiFetch("/api/overview")
        .then((res) => (res.ok ? res.json() : Promise.reject(new Error(`HTTP ${res.status}`))))
        .then((d: OverviewSummary) => {
          if (cancelled) return;
          setData(d);
          setFailed(false);
          setErrorMsg("");
        })
        .catch((err: Error) => {
          if (cancelled) return;
          setErrorMsg(err.message);
          setFailed(true);
        });
    };

    load();
    timer = setInterval(load, 30_000);

    apiFetch("/api/inferenceservices")
      .then((res) => (res.ok ? res.json() : { items: [] }))
      .then((body: { items?: InferenceServiceSummary[] }) => {
        if (!cancelled) setServices(Array.isArray(body.items) ? body.items : []);
      })
      .catch(() => undefined);
    apiFetch("/api/devenvironments")
      .then((res) => (res.ok ? res.json() : { items: [] }))
      .then((body: { items?: DevEnvironmentSummary[] }) => {
        if (!cancelled) setEnvironments(Array.isArray(body.items) ? body.items : []);
      })
      .catch(() => undefined);

    const onVisibility = () => {
      if (document.hidden) {
        if (timer) clearInterval(timer);
        timer = undefined;
      } else if (!timer) {
        timer = setInterval(load, 30_000);
      }
    };
    document.addEventListener("visibilitychange", onVisibility);

    return () => {
      cancelled = true;
      if (timer) clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [reloadKey]);

  useEffect(() => {
    if (searchOpen) inputRef.current?.focus();
  }, [searchOpen]);

  useEffect(() => {
    if (!newOpen) return;
    const handler = (event: MouseEvent) => {
      if (newMenuRef.current && !newMenuRef.current.contains(event.target as Node)) setNewOpen(false);
    };
    document.addEventListener("mousedown", handler);
    return () => document.removeEventListener("mousedown", handler);
  }, [newOpen]);

  const trendLast = (arr?: number[]): number | null => {
    if (!arr || arr.length === 0) return null;
    return Math.round(arr[arr.length - 1]);
  };
  const utilLast = trendLast(data?.trend?.util);
  const memLast = trendLast(data?.trend?.mem);
  const allocated = data ? data.gpu.allocated : 0;
  const totalCards = data ? data.gpu.totalCards : 0;

  const dashHref = (name = DEFAULT_DASHBOARD_NAME) => `/dashboards?dashboard=${name}`;

  const stats: Array<{ id: string; icon: UiIconName; label: string; value: string; unit: string; href: string }> = [
    {
      id: "kpi-util",
      icon: "gauge",
      label: t("ov.stat.util"),
      value: utilLast === null ? "—" : String(utilLast),
      unit: utilLast === null ? "" : "%",
      href: dashHref("resource-overview-dashboard"),
    },
    {
      id: "kpi-mem",
      icon: "memory-stick",
      label: t("ov.stat.mem"),
      value: memLast === null ? "—" : String(memLast),
      unit: memLast === null ? "" : "%",
      href: dashHref("resource-overview-dashboard"),
    },
    {
      id: "kpi-alloc",
      icon: "layers",
      label: t("ov.stat.alloc"),
      value: String(allocated),
      unit: `/ ${totalCards}`,
      href: dashHref("resource-overview-dashboard"),
    },
    {
      id: "kpi-nodes",
      icon: "server",
      label: t("ov.stat.nodes"),
      value: String(data?.nodes.ready ?? "—"),
      unit: `/ ${data?.nodes.total ?? "—"}`,
      href: dashHref("resource-overview-dashboard"),
    },
  ];

  // ── Workload rows ────────────────────────────────────────────────────────
  interface WorkRow {
    key: string;
    name: string;
    sub: string;
    glyph: string;
    status: { label: string; tone: string };
    spec: string;
    end: React.ReactNode;
    href: string;
  }

  const phaseStatus = (phase: string | null | undefined, running?: boolean) => {
    const p = (phase ?? "").toLowerCase();
    if (p === "ready" || running) return { label: t("ov.status.ready"), tone: "green" };
    if (p === "running") return { label: t("ov.status.running"), tone: "green" };
    if (p === "progressing") return { label: t("ov.status.progressing"), tone: "blue" };
    if (p === "pending") return { label: t("ov.status.pending"), tone: "orange" };
    if (p === "starting") return { label: t("ov.status.starting"), tone: "orange" };
    if (p === "failed" || p === "error") return { label: t("ov.status.error"), tone: "red" };
    return { label: "—", tone: "" };
  };

  const inferenceRows: WorkRow[] = useMemo(
    () =>
      services.map((s) => {
        const total = s.gpuRoles?.length
          ? s.gpuRoles.reduce((sum, r) => sum + (r.gpuPerPod || 0) * (r.groupSize || 1) * (r.replicas || 1), 0)
          : s.gpuPerPod ?? 0;
        const qps = s.metrics?.qps;
        return {
          key: `${s.namespace}/${s.name}`,
          name: s.name,
          sub: `${s.engine ?? "—"} · ${s.namespace}`,
          glyph: s.modelRef || s.name,
          status: phaseStatus(s.phase),
          spec: `${total || "—"} × GPU`,
          end:
            qps != null ? (
              <span className="mini-number">
                <b>{Math.round(qps)}</b>
                {s.metrics?.spark?.length ? <Sparkline values={s.metrics.spark} /> : null}
              </span>
            ) : (
              <span className="muted">—</span>
            ),
          href: "/inference-services",
        };
      }),
    [services, t],
  );

  const devRows: WorkRow[] = useMemo(
    () =>
      environments.map((d) => {
        const typeLabel = d.type === "jupyter" ? "JupyterLab" : d.type === "ssh" ? "SSH" : "VS Code";
        const status = d.running
          ? { label: t("ov.status.running"), tone: "green" }
          : { label: t("ov.status.stopped"), tone: "" };
        return {
          key: `${d.namespace}/${d.name}`,
          name: d.name,
          sub: `${typeLabel} · ${d.namespace}`,
          glyph: typeLabel,
          status,
          spec: `${d.resources?.cpu ?? "—"} 核 / ${(d.resources?.memory ?? "—").replace("Gi", "")} GiB`,
          end: <span className="muted">{relativeAge(d.createdAt, en)}</span>,
          href: "/dev-environments",
        };
      }),
    [environments, t, en],
  );

  const vmRows: WorkRow[] = useMemo(
    () =>
      initialVMs.map((vm) => ({
        key: `${vm.namespace}/${vm.name}`,
        name: vm.name,
        sub: `${vm.os} · ${vm.namespace}`,
        glyph: vm.os,
        status:
          vm.status === "Running"
            ? { label: t("ov.status.running"), tone: "green" }
            : vm.status === "Stopped"
              ? { label: t("ov.status.stopped"), tone: "" }
              : vm.status === "Starting"
                ? { label: t("ov.status.starting"), tone: "orange" }
                : { label: t("ov.status.error"), tone: "red" },
        spec: `${vm.cpu} 核 / ${vm.memory} GiB`,
        end: <span className="muted">{vm.ip}</span>,
        href: "/virtual-machines#vms",
      })),
    [t],
  );

  const tabMeta = [
    { label: t("nav.inference"), rows: inferenceRows, href: "/inference-services", heading: t("ov.col.name"), end: t("ov.col.inf.end"), spec: t("ov.col.inf.spec") },
    { label: t("nav.devenv"), rows: devRows, href: "/dev-environments", heading: t("ov.col.dev.name"), end: t("ov.col.dev.end"), spec: t("ov.col.dev.spec") },
    { label: t("nav.vms"), rows: vmRows, href: "/virtual-machines#vms", heading: t("ov.col.vm.name"), end: t("ov.col.vm.end"), spec: t("ov.col.vm.spec") },
  ];
  const meta = tabMeta[workTab];
  const filtered = meta.rows.filter((r) =>
    `${r.name} ${r.sub} ${r.spec}`.toLowerCase().includes(term.trim().toLowerCase()),
  );
  const pageCount = Math.max(1, Math.ceil(filtered.length / WORK_PAGE_SIZE));
  const safePage = Math.min(workPage, pageCount);
  const visibleRows = filtered.slice((safePage - 1) * WORK_PAGE_SIZE, safePage * WORK_PAGE_SIZE);

  const selectTab = (i: WorkTab) => {
    setWorkTab(i);
    setTerm("");
    setWorkPage(1);
  };

  // ── GPU pool ─────────────────────────────────────────────────────────────
  const pool = data?.gpu;
  const chips: PoolChip[] = useMemo(() => {
    if (!pool) return [];
    const make = (count: number, color: string, label: string) =>
      Array.from({ length: Math.max(0, count) }, (_, i) => ({
        color,
        label,
        hint: t("ov.pool.cellHint", { name: label, state: `#${i + 1}` }),
      }));
    return [
      ...make(pool.compute, "var(--pool-a)", t("ov.pool.computeShort")),
      ...make(pool.inference, "var(--pool-b)", t("ov.pool.inferenceShort")),
      ...make(pool.free, "var(--idle)", t("ov.pool.freeShort")),
    ];
  }, [pool, t]);
  const allocPct = totalCards > 0 ? Math.round((allocated / totalCards) * 100) : 0;

  const inbox = data
    ? [
        data.nodes.ready < data.nodes.total
          ? {
              icon: "triangle-alert" as const,
              tone: "orange",
              title: t("ov.inbox.nodes"),
              sub: t("ov.inbox.nodesSub", { ready: data.nodes.ready, total: data.nodes.total }),
              href: "/virtual-machines",
            }
          : null,
        data.inference.ready < data.inference.total
          ? {
              icon: "box" as const,
              tone: "teal",
              title: t("ov.inbox.inference"),
              sub: t("ov.inbox.inferenceSub", { count: data.inference.total - data.inference.ready }),
              href: "/inference-services",
            }
          : null,
        data.devenv.stopped > 0
          ? {
              icon: "square-terminal" as const,
              tone: "purple",
              title: t("ov.inbox.devenv"),
              sub: t("ov.inbox.devenvSub", { count: data.devenv.stopped }),
              href: "/dev-environments",
            }
          : null,
      ].filter(Boolean)
    : [];

  const openNotifications = () => window.dispatchEvent(new CustomEvent("cs:open-notifications"));

  return (
    <>
      <section className="hero" data-od-id="page-head">
        <div className="frame hero-in">
          <div className="h-scene" aria-hidden="true">
            <div className="h-board">
              <img src={withBasePath("/cluster-board.svg")} alt="" />
            </div>
          </div>
          <div className="hero-info">
            <div className="h-title">
              <h1>{t("ov.hero.title")}</h1>
              {failed ? (
                <span
                  data-od-id="overview-error"
                  className="cluster-label"
                  role="status"
                  style={{ borderColor: "#ffb33c66", background: "#ffb33c14", color: "#ffd9c9" }}
                >
                  <i style={{ background: "var(--orange)", boxShadow: "none" }} />
                  {t("ov.loadError", { error: errorMsg })}
                  <button
                    type="button"
                    onClick={() => {
                      setData(null);
                      setFailed(false);
                      setErrorMsg("");
                      setReloadKey((k) => k + 1);
                      loadOverview();
                    }}
                    style={{ color: "#fff", fontWeight: 600, marginLeft: 4 }}
                  >
                    {t("ov.retry")}
                  </button>
                </span>
              ) : (
                <button
                  type="button"
                  data-od-id={data ? "cluster-label" : "overview-loading"}
                  className="cluster-label"
                  title={t("ov.cluster.title")}
                  onClick={() => data && setClusterOpen(true)}
                >
                  <i />
                  {data ? t("ov.sub", { version: data.nodes.version ?? "—", nodes: String(data.nodes.total) }) : t("ov.loading")}
                  <Icon name="chevron-down" size={14} />
                </button>
              )}
            </div>
            <div className="h-stats" data-od-id="kpi-row">
              {stats.map((stat) => (
                <Link
                  key={stat.id}
                  href={stat.href}
                  data-od-id={stat.id}
                  title={t("ov.stat.view", { label: stat.label })}
                  className="h-stat"
                >
                  <span>
                    <Icon name={stat.icon} size={16} />
                    {stat.label}
                  </span>
                  <strong>
                    {stat.value}
                    {stat.unit ? (
                      stat.unit.startsWith("%") ? (
                        <small>{stat.unit}</small>
                      ) : (
                        <em>{stat.unit}</em>
                      )
                    ) : null}
                  </strong>
                </Link>
              ))}
            </div>
            <div className="hero-actions">
              <div className="menu-box" ref={newMenuRef}>
                <button
                  type="button"
                  className="h-create"
                  aria-expanded={newOpen}
                  onClick={() => setNewOpen((v) => !v)}
                >
                  <Icon name="plus" size={18} />
                  {t("ov.action.create")}
                  <Icon name="chevron-down" size={15} />
                </button>
                <div className="menu-pop" hidden={!newOpen}>
                  <Link href="/inference-services" onClick={() => setNewOpen(false)}>
                    <Icon name="boxes" size={17} />
                    {t("ov.action.inference")}
                  </Link>
                  <Link href="/dev-environments" onClick={() => setNewOpen(false)}>
                    <Icon name="square-terminal" size={17} />
                    {t("ov.action.devenv")}
                  </Link>
                  <Link href="/virtual-machines#vms" onClick={() => setNewOpen(false)}>
                    <Icon name="monitor" size={17} />
                    {t("ov.action.vm")}
                  </Link>
                </div>
              </div>
              <Link className="h-watch" href="/dashboards">
                <Icon name="activity" size={17} />
                {t("ov.action.monitor")}
              </Link>
            </div>
          </div>
        </div>
      </section>

      <div className="frame home-deck">
        <section className="panel" data-od-id="workloads-panel">
          <div className="work-title">
            <h2>{t("ov.workloads.title")}</h2>
            <div className="row">
              <button
                type="button"
                className="icon-btn"
                title={t("ov.workloads.search", { type: meta.label })}
                aria-label={t("ov.workloads.search", { type: meta.label })}
                onClick={() => {
                  setSearchOpen((v) => !v);
                  setTerm("");
                }}
              >
                <Icon name={searchOpen ? "x" : "search"} size={17} />
              </button>
              <span className="w-vertical" />
              <Link className="h-all" href={meta.href}>
                {t("ov.workloads.all")}
                <Icon name="arrow-up-right" size={15} />
              </Link>
            </div>
          </div>
          {searchOpen ? (
            <div className="work-lookup">
              <Icon name="search" size={16} />
              <input
                ref={inputRef}
                type="search"
                value={term}
                placeholder={t("ov.workloads.searchPlaceholder", { type: meta.label })}
                aria-label={t("ov.workloads.searchPlaceholder", { type: meta.label })}
                onChange={(event) => {
                  setTerm(event.target.value);
                  setWorkPage(1);
                }}
                onKeyDown={(event) => {
                  if (event.key === "Escape") {
                    setSearchOpen(false);
                    setTerm("");
                  }
                }}
              />
            </div>
          ) : (
            <div className="work-tabs" role="tablist">
              {tabMeta.map((tab, i) => (
                <button
                  key={tab.label}
                  type="button"
                  role="tab"
                  aria-pressed={workTab === i}
                  aria-selected={workTab === i}
                  onClick={() => selectTab(i as WorkTab)}
                >
                  {tab.label} <b>{tab.rows.length}</b>
                </button>
              ))}
            </div>
          )}
          <div className="work-labels">
            <span>{meta.heading}</span>
            <span>{t("ov.col.status")}</span>
            <span>{meta.spec}</span>
            <span>{meta.end}</span>
            <span />
          </div>
          {visibleRows.length ? (
            visibleRows.map((row) => (
              <Link key={row.key} href={row.href} className="work-line">
                <span className="work-entity">
                  <span className="work-logo">
                    <ModelGlyph name={row.glyph} size={26} />
                  </span>
                  <span className="work-txt">
                    <b>{row.name}</b>
                    <small>{row.sub}</small>
                  </span>
                </span>
                <div className="work-phase">
                  <span className={`status${row.status.tone ? ` status-${row.status.tone}` : ""}`}>{row.status.label}</span>
                </div>
                <span className="work-spec">{row.spec}</span>
                <div className="work-end">{row.end}</div>
                <span className="icon-btn more-work" aria-label={t("ov.workloads.more", { name: row.name })}>
                  <Icon name="ellipsis" size={19} />
                </span>
              </Link>
            ))
          ) : (
            <div className="empty">{t("ov.workloads.empty", { type: meta.label })}</div>
          )}
          <div className="work-foot row between">
            <span>{t("ov.workloads.total", { count: filtered.length })}</span>
            {pageCount > 1 ? (
              <div className="row">
                <button
                  type="button"
                  className="icon-btn"
                  aria-label={t("ov.workloads.prev")}
                  disabled={safePage === 1}
                  onClick={() => setWorkPage((p) => Math.max(1, p - 1))}
                >
                  <Icon name="chevron-left" size={16} />
                </button>
                {safePage} / {pageCount}
                <button
                  type="button"
                  className="icon-btn"
                  aria-label={t("ov.workloads.next")}
                  disabled={safePage === pageCount}
                  onClick={() => setWorkPage((p) => Math.min(pageCount, p + 1))}
                >
                  <Icon name="chevron-right" size={16} />
                </button>
              </div>
            ) : null}
          </div>
        </section>

        <aside>
          <section className="panel home-pool">
            <div className="row between">
              <h2>{t("ov.pool.title")}</h2>
              <Link className="h-all" href={dashHref()}>
                {t("ov.pool.detail")}
                <Icon name="arrow-up-right" size={15} />
              </Link>
            </div>
            <div className="pool-percent">
              <b>
                {totalCards > 0 ? allocPct : "—"}
                {totalCards > 0 ? <small>%</small> : null}
              </b>
              <span>{t("ov.pool.allocated", { used: allocated, total: totalCards })}</span>
            </div>
            <div className="pool-cells" role="group" aria-label={t("ov.pool.title")}>
              {chips.map((chip, i) => (
                <button
                  key={i}
                  type="button"
                  style={{ "--cell": chip.color } as CSSProperties}
                  data-hint={chip.hint}
                  aria-label={chip.hint}
                  title={chip.hint}
                />
              ))}
            </div>
            <div className="pool-key">
              <Link href={dashHref()}>
                <i style={{ background: "var(--pool-a)" }} />
                {t("ov.pool.computeShort")} <b>{pool?.compute ?? 0}</b>
              </Link>
              <Link href={dashHref()}>
                <i style={{ background: "var(--pool-b)" }} />
                {t("ov.pool.inferenceShort")} <b>{pool?.inference ?? 0}</b>
              </Link>
              <Link href={dashHref()}>
                <i style={{ background: "var(--idle)" }} />
                {t("ov.pool.freeShort")} <b>{pool?.free ?? 0}</b>
              </Link>
            </div>
          </section>

          <section className="panel home-inbox">
            <div className="row between">
              <h2>
                {t("ov.inbox.title")} <small>{inbox.length}</small>
              </h2>
              <button type="button" className="h-all" onClick={openNotifications}>
                {t("ov.inbox.center")}
                <Icon name="arrow-up-right" size={15} />
              </button>
            </div>
            {inbox.length ? (
              inbox.map((item) =>
                item ? (
                  <Link key={item.title} href={item.href} className="inbox-item">
                    <i style={{ "--c": `var(--${item.tone})` } as CSSProperties}>
                      <Icon name={item.icon} size={18} />
                    </i>
                    <div>
                      <b>{item.title}</b>
                      <small>{item.sub}</small>
                    </div>
                    <Icon name="chevron-right" size={16} />
                  </Link>
                ) : null,
              )
            ) : (
              <div className="empty" style={{ padding: "20px 0", fontSize: 13 }}>
                {data ? t("ov.inbox.ok") : t("ov.loading")}
              </div>
            )}
          </section>
        </aside>
      </div>

      <footer className="frame h-tail">
        <span>
          {title || DEFAULT_BRAND}
          {subtitle ? ` · ${subtitle}` : ""} · {t("ov.foot.env")}
        </span>
        <a href={withBasePath("/docs")} style={{ display: "inline-flex", alignItems: "center", gap: 6, color: "inherit" }}>
          <Icon name="circle-help" size={15} />
          {t("ov.foot.help")}
        </a>
      </footer>

      {clusterOpen && data ? (
        <div
          className="shade"
          onClick={(event) => {
            if (event.target === event.currentTarget) setClusterOpen(false);
          }}
        >
          <section className="modal" style={{ width: 410 }} role="dialog" aria-modal="true" aria-label={t("ov.cluster.title")}>
            <header className="modal-title">
              <h2>{t("ov.cluster.title")}</h2>
              <button type="button" className="icon-btn" aria-label={t("shell.close")} onClick={() => setClusterOpen(false)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="stack">
                <div className="row between">
                  <span>{t("ov.cluster.status")}</span>
                  <span className="status status-green">{t("ov.cluster.healthy")}</span>
                </div>
                <div className="row between">
                  <span>{t("ov.cluster.version")}</span>
                  <b>{data.nodes.version ?? "—"}</b>
                </div>
                <div className="row between">
                  <span>{t("ov.cluster.nodeReady")}</span>
                  <b>
                    {data.nodes.ready} / {data.nodes.total}
                  </b>
                </div>
                <div className="row between">
                  <span>{t("ov.cluster.gpu")}</span>
                  <b>{t("ov.cluster.gpuValue", { total: data.gpu.totalCards })}</b>
                </div>
                <div className="row between">
                  <span>{t("ov.cluster.pools")}</span>
                  <b>{t("ov.cluster.poolsValue")}</b>
                </div>
              </div>
            </div>
            <footer className="modal-foot">
              <Link className="btn primary" href="/dashboards" onClick={() => setClusterOpen(false)}>
                {t("ov.cluster.openDash")}
              </Link>
            </footer>
          </section>
        </div>
      ) : null}
    </>
  );
}
