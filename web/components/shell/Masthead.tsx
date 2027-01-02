"use client";

// Top navigation chrome, mirroring the CubeStack interactive-design prototype:
// a 72px deep-navy masthead (.mast) with the wordmark, primary routes, the
// CubePilot pill and utility icons (search ⌘K, notifications, profile), plus
// the white section strip (.section-bar) for the hash-sectioned pages.

import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { useCallback, useEffect, useMemo, useRef, useState, type MouseEvent as ReactMouseEvent } from "react";

import { offerHandoffFromFloatingChat } from "@/components/cubepilot/agentHandoff";
import { getTabSnapshot, setStoredTab } from "@/components/cubepilot/tabStore";
import { withViewTransition } from "@/components/cubepilot/viewTransition";
import {
  DEFAULT_BRAND,
  ensureBrandingLoaded,
  useBranding,
} from "@/components/shell/brandingStore";
import { Icon, type UiIconName } from "@/components/ui/Icon";
import type { OverviewSummary } from "@/app/api/overview/route";
import { apiFetch, withBasePath } from "@/lib/base-path";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { isActive } from "@/lib/nav";
import { togglePlatformTheme, usePlatformTheme } from "@/lib/perses/theme";

interface TopRoute {
  key: MessageKey;
  href: string;
  dataOdId: string;
}

const PRIMARY_ROUTES: TopRoute[] = [
  { key: "nav.overview", href: "/", dataOdId: "nav-overview" },
  { key: "nav.inference", href: "/inference-services", dataOdId: "nav-inference" },
  { key: "nav.devenv", href: "/dev-environments", dataOdId: "nav-devenv" },
  { key: "nav.vms", href: "/virtual-machines", dataOdId: "nav-vms" },
];

const MORE_ROUTES: TopRoute[] = [
  { key: "nav.monitoring", href: "/dashboards", dataOdId: "nav-monitoring" },
  { key: "nav.accessControl", href: "/access-control", dataOdId: "nav-access-control" },
];

interface SectionItem {
  key: MessageKey;
  hash: string;
  dataOdId: string;
}

const ACCESS_SECTIONS: SectionItem[] = [
  { key: "nav.ac.users", hash: "users", dataOdId: "nav-access-users" },
  { key: "nav.ac.organizations", hash: "organizations", dataOdId: "nav-access-organizations" },
  { key: "nav.ac.projects", hash: "projects", dataOdId: "nav-access-projects" },
  { key: "nav.ac.quota", hash: "quota", dataOdId: "nav-access-quota" },
  { key: "nav.ac.roles", hash: "roles", dataOdId: "nav-access-roles" },
  { key: "nav.ac.audit", hash: "audit", dataOdId: "nav-access-audit" },
];

const VM_SECTIONS: SectionItem[] = [
  { key: "nav.vm.overview", hash: "overview", dataOdId: "nav-vm-overview" },
  { key: "nav.vm.catalog", hash: "catalog", dataOdId: "nav-vm-catalog" },
  { key: "nav.vm.vms", hash: "vms", dataOdId: "nav-vm-instances" },
  { key: "nav.vm.templates", hash: "templates", dataOdId: "nav-vm-templates" },
  { key: "nav.vm.instanceTypes", hash: "instanceTypes", dataOdId: "nav-vm-instance-types" },
  { key: "nav.vm.preferences", hash: "preferences", dataOdId: "nav-vm-preferences" },
  { key: "nav.vm.volumes", hash: "volumes", dataOdId: "nav-vm-volumes" },
  { key: "nav.vm.policies", hash: "policies", dataOdId: "nav-vm-policies" },
  { key: "nav.vm.checkups", hash: "checkups", dataOdId: "nav-vm-checkups" },
];

function useCurrentHash(): string {
  const [hash, setHash] = useState("");
  useEffect(() => {
    const sync = () => setHash(window.location.hash.replace(/^#/, ""));
    sync();
    window.addEventListener("hashchange", sync);
    return () => window.removeEventListener("hashchange", sync);
  }, []);
  return hash;
}

/** White strip under the masthead for the two hash-sectioned pages. */
export function SectionNav() {
  const pathname = usePathname();
  const { t } = useI18n();
  const hash = useCurrentHash();

  const group =
    pathname === "/access-control"
      ? ACCESS_SECTIONS
      : pathname === "/virtual-machines"
        ? VM_SECTIONS
        : null;
  if (!group) return null;
  const defaultHash = pathname === "/access-control" ? "users" : "overview";
  const activeHash = hash || defaultHash;

  return (
    <div className="section-bar" data-od-id="section-nav">
      <nav className="frame section-nav" aria-label={t("nav.aria")}>
        {group.map((item) => {
          const active = activeHash === item.hash;
          return (
            <a
              key={item.key}
              href={withBasePath(`${pathname}#${item.hash}`)}
              data-od-id={item.dataOdId}
              aria-current={active ? "page" : undefined}
            >
              {t(item.key)}
            </a>
          );
        })}
      </nav>
    </div>
  );
}

function BotArt() {
  return (
    <svg className="bot" aria-hidden="true" viewBox="0 0 50 50" fill="none" width="19" height="19">
      <defs>
        <linearGradient id="cp-flare" x1="0" y1="0" x2="1" y2="1">
          <stop stopColor="#d8efff" />
          <stop offset=".35" stopColor="#5eacff" />
          <stop offset=".76" stopColor="#2c71ff" />
          <stop offset="1" stopColor="#584ade" />
        </linearGradient>
      </defs>
      <g fill="url(#cp-flare)">
        <path d="M24 2Q26 2 26 7C27 16 33 22 43 23Q49 24 47 26Q47 27 42 27C32 29 27 35 26 45Q24 51 22 45C21 35 16 29 6 27Q-2 25 6 23C17 21 21 14 22 6Q22 2 24 2Z" />
        <path d="M41 0Q42 8 50 9Q42 10 41 18Q40 10 32 9Q40 8 41 0Z" />
      </g>
      <path d="M24 5 23.6 25 6 25Q22 22 24 5M24 45 23.6 25 44 25Q26 28 24 45" fill="#f1f7ff" opacity=".6" />
    </svg>
  );
}

interface SearchEntry {
  label: string;
  kind: string;
  href: string;
}

function useClickOutside<T extends HTMLElement>(open: boolean, onOutside: () => void) {
  const ref = useRef<T | null>(null);
  useEffect(() => {
    if (!open) return;
    const handler = (event: MouseEvent) => {
      if (ref.current && !ref.current.contains(event.target as Node)) onOutside();
    };
    document.addEventListener("mousedown", handler);
    return () => document.removeEventListener("mousedown", handler);
  }, [open, onOutside]);
  return ref;
}

export function Masthead() {
  const pathname = usePathname();
  const router = useRouter();
  const { t, locale, setLocale } = useI18n();
  const { logo, title } = useBranding();
  const themeMode = usePlatformTheme();
  useEffect(() => {
    ensureBrandingLoaded();
  }, []);

  const [user, setUser] = useState("");
  const [isAdmin, setIsAdmin] = useState(false);
  const [moreOpen, setMoreOpen] = useState(false);
  const [profileOpen, setProfileOpen] = useState(false);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [searchOpen, setSearchOpen] = useState(false);
  const [searchTerm, setSearchTerm] = useState("");
  const [notifOpen, setNotifOpen] = useState(false);
  const [docsOpen, setDocsOpen] = useState(false);
  const [overview, setOverview] = useState<OverviewSummary | null>(null);

  const moreRef = useClickOutside<HTMLDivElement>(moreOpen, useCallback(() => setMoreOpen(false), []));
  const profileRef = useClickOutside<HTMLDivElement>(profileOpen, useCallback(() => setProfileOpen(false), []));

  useEffect(() => {
    apiFetch("/api/auth/me")
      .then((res) => (res.ok ? res.json() : Promise.reject()))
      .then((body: { user?: string; isAdmin?: boolean }) => {
        setUser(body.user ?? "");
        setIsAdmin(body.isAdmin === true);
      })
      .catch(() => setUser(""));
  }, []);

  const openNotifications = useCallback(() => {
    setNotifOpen(true);
    if (!overview) {
      apiFetch("/api/overview")
        .then((res) => (res.ok ? res.json() : null))
        .then((body: OverviewSummary | null) => {
          if (body) setOverview(body);
        })
        .catch(() => undefined);
    }
  }, [overview]);

  const searchEntries = useMemo<SearchEntry[]>(() => {
    const entries: SearchEntry[] = [
      ...PRIMARY_ROUTES.map((r) => ({ label: t(r.key), kind: t("shell.page"), href: r.href })),
      ...MORE_ROUTES.map((r) => ({ label: t(r.key), kind: t("shell.page"), href: r.href })),
      { label: t("nav.cubepilot"), kind: t("shell.page"), href: "/cubepilot" },
      { label: t("nav.settings"), kind: t("shell.page"), href: "/settings" },
      ...VM_SECTIONS.map((s) => ({
        label: t(s.key),
        kind: t("nav.vms"),
        href: `/virtual-machines#${s.hash}`,
      })),
      ...ACCESS_SECTIONS.map((s) => ({
        label: t(s.key),
        kind: t("nav.accessControl"),
        href: `/access-control#${s.hash}`,
      })),
    ];
    const term = searchTerm.trim().toLowerCase();
    if (!term) return entries;
    return entries.filter((e) => `${e.label} ${e.kind}`.toLowerCase().includes(term));
  }, [searchTerm, t]);

  // Pages can ask the shell to open the notification drawer (overview inbox).
  useEffect(() => {
    const open = () => openNotifications();
    window.addEventListener("cs:open-notifications", open);
    return () => window.removeEventListener("cs:open-notifications", open);
  }, [openNotifications]);

  // Global shortcuts: ⌘K / Ctrl+K opens search, Escape closes overlays.
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setSearchOpen(true);
        setMoreOpen(false);
        setProfileOpen(false);
      }
      if (event.key === "Escape") {
        setSearchOpen(false);
        setNotifOpen(false);
        setDrawerOpen(false);
        setDocsOpen(false);
        setMoreOpen(false);
        setProfileOpen(false);
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  const moreActive = MORE_ROUTES.some((r) => isActive(r.href, pathname)) || pathname === "/settings";
  const copilotSelected = pathname === "/cubepilot" || pathname.startsWith("/cubepilot/");

  const onNavClick = (item: TopRoute) => (event: ReactMouseEvent<HTMLAnchorElement>) => {
    const entersChat = item.href === "/cubepilot";
    const leavesChatPane = pathname === "/cubepilot" && getTabSnapshot() === "chat";
    if (!entersChat && !leavesChatPane) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
    event.preventDefault();
    if (entersChat) {
      setStoredTab("chat");
      offerHandoffFromFloatingChat();
    }
    withViewTransition(
      () => router.push(item.href),
      entersChat ? () => !!document.querySelector('[data-od-id="pane-chat"]') : () => !!document.querySelector('[data-od-id="fchat-fab"]'),
    );
  };

  const onCopilotClick = (event: ReactMouseEvent<HTMLAnchorElement>) => {
    const leavesChatPane = pathname === "/cubepilot" && getTabSnapshot() === "chat";
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
    event.preventDefault();
    if (!leavesChatPane) {
      setStoredTab("chat");
      offerHandoffFromFloatingChat();
    }
    withViewTransition(
      () => router.push("/cubepilot"),
      () => !!document.querySelector('[data-od-id="pane-chat"]'),
    );
  };

  const interests = overview
    ? [
        overview.nodes.total > overview.nodes.ready
          ? {
              icon: "triangle-alert" as UiIconName,
              tone: "orange",
              title: t("shell.notifNodeNotReady", { count: overview.nodes.total - overview.nodes.ready }),
              sub: `${overview.nodes.ready} / ${overview.nodes.total}`,
              href: "/virtual-machines",
            }
          : null,
        overview.inference.total > overview.inference.ready
          ? {
              icon: "box" as UiIconName,
              tone: "teal",
              title: t("shell.notifInfNotReady", { count: overview.inference.total - overview.inference.ready }),
              sub: `${overview.inference.ready} / ${overview.inference.total}`,
              href: "/inference-services",
            }
          : null,
        overview.devenv.stopped > 0
          ? {
              icon: "square-terminal" as UiIconName,
              tone: "purple",
              title: t("shell.notifDevStopped", { count: overview.devenv.stopped }),
              sub: `${overview.devenv.running} / ${overview.devenv.total}`,
              href: "/dev-environments",
            }
          : null,
      ].filter(Boolean)
    : [];

  const themeLabel = themeMode === "dark" ? t("theme.toLight") : t("theme.toDark");
  const brandLogo = logo || withBasePath("/logo.svg");
  const closeAll = () => {
    setMoreOpen(false);
    setProfileOpen(false);
  };

  const sectionItems: SectionItem[] =
    pathname === "/virtual-machines" ? VM_SECTIONS : pathname === "/access-control" ? ACCESS_SECTIONS : [];

  return (
    <>
      <header id="header" data-od-id="topnav">
        <div className="frame mast">
          <button
            type="button"
            className="open-links mast-ico"
            aria-label={t("shell.openNav")}
            onClick={() => setDrawerOpen(true)}
          >
            <Icon name="menu" size={22} />
          </button>
          <Link href="/" title={title || DEFAULT_BRAND}>
            <span className="wordmark">
              <img src={brandLogo} alt="" data-od-id="brand-logo" />
              <b>{title || DEFAULT_BRAND}</b>
            </span>
          </Link>
          <nav className="main-nav" aria-label={t("nav.aria")}>
            {PRIMARY_ROUTES.map((item) => (
              <Link
                key={item.dataOdId}
                href={item.href}
                className="top-route"
                data-od-id={item.dataOdId}
                aria-current={isActive(item.href, pathname) ? "page" : undefined}
                onClick={onNavClick(item)}
              >
                {t(item.key)}
              </Link>
            ))}
            <div className="menu-box" ref={moreRef}>
              <button
                type="button"
                className="top-route"
                data-od-id="nav-more"
                aria-expanded={moreOpen}
                aria-current={moreActive ? "page" : undefined}
                onClick={() => {
                  setMoreOpen((v) => !v);
                  setProfileOpen(false);
                }}
              >
                {t("nav.more")}
                <Icon name="chevron-down" size={13} />
              </button>
              <div id="moreRoutes" className="menu-pop site-drop" hidden={!moreOpen}>
                {MORE_ROUTES.map((item) => (
                  <Link
                    key={item.dataOdId}
                    href={item.href}
                    data-od-id={item.dataOdId}
                    aria-current={isActive(item.href, pathname) ? "page" : undefined}
                    onClick={closeAll}
                  >
                    <Icon name={item.href === "/dashboards" ? "chart-no-axes-combined" : "shield-check"} size={16} />
                    {t(item.key)}
                  </Link>
                ))}
                {isAdmin ? (
                  <Link
                    href="/settings"
                    data-od-id="nav-settings"
                    aria-current={pathname === "/settings" ? "page" : undefined}
                    onClick={closeAll}
                  >
                    <Icon name="settings" size={16} />
                    {t("nav.settings")}
                  </Link>
                ) : null}
              </div>
            </div>
          </nav>
          <div className="mast-actions">
            <Link
              href="/cubepilot"
              title={t("nav.cubepilot")}
              className={`copilot${copilotSelected ? " selected" : ""}`}
              data-od-id="nav-copilot"
              aria-current={copilotSelected ? "page" : undefined}
              onClick={onCopilotClick}
            >
              <BotArt />
              <b>CubePilot</b>
            </Link>
            <i className="mast-divider" />
            <button
              type="button"
              aria-label={t("shell.search")}
              title={`${t("shell.searchTitle")} ⌘ K`}
              className="mast-ico"
              data-od-id="search-trigger"
              onClick={() => setSearchOpen(true)}
            >
              <Icon name="search" size={20} />
            </button>
            <button
              type="button"
              aria-label={t("shell.notifications")}
              title={t("shell.notifications")}
              className={`mast-ico ntf${interests.length ? " ntf-new" : ""}`}
              data-od-id="notifications-trigger"
              onClick={openNotifications}
            >
              <Icon name="bell" size={19} />
            </button>
            <div className="menu-box" ref={profileRef}>
              <button
                type="button"
                aria-label={t("shell.account")}
                className="profile"
                data-od-id="current-user"
                aria-expanded={profileOpen}
                onClick={() => {
                  setProfileOpen((v) => !v);
                  setMoreOpen(false);
                }}
              >
                <i>{user ? user.charAt(0).toUpperCase() : "A"}</i>
                <Icon name="chevron-down" size={14} />
              </button>
              <div className="menu-pop" hidden={!profileOpen}>
                {user ? (
                  <small>
                    {user}
                    {isAdmin ? ` · ${t("auth.adminTag")}` : ""}
                  </small>
                ) : null}
                {isAdmin ? (
                  <button
                    type="button"
                    data-od-id="settings-menu-item"
                    onClick={() => {
                      closeAll();
                      router.push("/settings");
                    }}
                  >
                    <Icon name="settings" size={16} />
                    {t("nav.settings")}
                  </button>
                ) : null}
                <button
                  type="button"
                  data-od-id="docs-button"
                  onClick={() => {
                    closeAll();
                    setDocsOpen(true);
                  }}
                >
                  <Icon name="book-open" size={16} />
                  {t("shell.help")}
                </button>
                <button
                  type="button"
                  data-od-id="theme-toggle"
                  onClick={() => togglePlatformTheme()}
                >
                  <Icon name={themeMode === "dark" ? "sun" : "moon"} size={16} />
                  {themeLabel}
                </button>
                <button
                  type="button"
                  data-od-id="lang-switch"
                  onClick={() =>
                    setLocale(locale === "zh-CN" ? "en" : locale === "en" ? "zh-TW" : "zh-CN")
                  }
                >
                  <Icon name="globe" size={16} />
                  {t("lang.switch")}
                </button>
                <button
                  type="button"
                  data-od-id="logout-button"
                  onClick={async () => {
                    closeAll();
                    try {
                      await apiFetch("/api/auth/logout", { method: "POST" });
                    } finally {
                      router.replace("/login");
                    }
                  }}
                >
                  <Icon name="log-out" size={16} />
                  {t("auth.logout")}
                </button>
              </div>
            </div>
          </div>
        </div>
      </header>

      {sectionItems.length ? <SectionNav /> : null}

      {/* Search palette (⌘K), prototype openSearch(). */}
      {searchOpen ? (
        <div
          className="shade"
          onClick={(event) => {
            if (event.target === event.currentTarget) setSearchOpen(false);
          }}
        >
          <section className="modal" style={{ width: 560 }} role="dialog" aria-modal="true" aria-label={t("shell.searchTitle")}>
            <header className="modal-title">
              <h2>{t("shell.searchTitle")}</h2>
              <button type="button" className="icon-btn" aria-label={t("shell.close")} onClick={() => setSearchOpen(false)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body" style={{ paddingTop: 16 }}>
              <input
                className="input"
                autoFocus
                placeholder={t("shell.searchPlaceholder")}
                aria-label={t("shell.search")}
                value={searchTerm}
                onChange={(event) => setSearchTerm(event.target.value)}
                onKeyDown={(event) => {
                  if (event.key === "Enter" && searchEntries[0]) {
                    setSearchOpen(false);
                    setSearchTerm("");
                    router.push(searchEntries[0].href);
                  }
                }}
              />
              <div className="search-results">
                {searchEntries.length ? (
                  searchEntries.map((entry) => (
                    <a
                      key={`${entry.href}-${entry.label}`}
                      className="hit"
                      href={withBasePath(entry.href)}
                      onClick={(event) => {
                        event.preventDefault();
                        setSearchOpen(false);
                        setSearchTerm("");
                        router.push(entry.href);
                      }}
                    >
                      {entry.label}
                      <span className="muted">{entry.kind}</span>
                    </a>
                  ))
                ) : (
                  <div className="empty">{t("shell.searchEmpty")}</div>
                )}
              </div>
            </div>
          </section>
        </div>
      ) : null}

      {/* Notification drawer, prototype notifications(). */}
      {notifOpen ? (
        <div
          className="shade side"
          onClick={(event) => {
            if (event.target === event.currentTarget) setNotifOpen(false);
          }}
        >
          <section className="modal" style={{ width: 422 }} role="dialog" aria-modal="true" aria-label={t("shell.notifTitle")}>
            <header className="modal-title">
              <h2>{t("shell.notifTitle")}</h2>
              <button type="button" className="icon-btn" aria-label={t("shell.close")} onClick={() => setNotifOpen(false)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <div className="stack">
                {interests.length ? (
                  interests.map((item) =>
                    item ? (
                      <div className="help-item" key={item.title}>
                        <div className="row">
                          <span className={`status status-${item.tone === "teal" ? "blue" : item.tone}`}>
                            {item.title}
                          </span>
                        </div>
                        <p>{item.sub}</p>
                        <a
                          className="link"
                          href={withBasePath(item.href)}
                          onClick={(event) => {
                            event.preventDefault();
                            setNotifOpen(false);
                            router.push(item.href);
                          }}
                        >
                          {t("shell.notifGo")}
                          <Icon name="arrow-right" size={14} />
                        </a>
                      </div>
                    ) : null,
                  )
                ) : (
                  <div className="empty">{t("shell.notifEmpty")}</div>
                )}
              </div>
            </div>
          </section>
        </div>
      ) : null}

      {/* Mobile route drawer, prototype mobileMenu(). */}
      {drawerOpen ? (
        <div
          className="shade side"
          onClick={(event) => {
            if (event.target === event.currentTarget) setDrawerOpen(false);
          }}
        >
          <section className="modal" style={{ width: 410 }} role="dialog" aria-modal="true" aria-label={t("shell.navTitle")}>
            <header className="modal-title">
              <h2>{t("shell.navTitle")}</h2>
              <button type="button" className="icon-btn" aria-label={t("shell.close")} onClick={() => setDrawerOpen(false)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body">
              <nav className="jump-nav">
                {PRIMARY_ROUTES.map((item) => (
                  <Link key={item.dataOdId} href={item.href} className={isActive(item.href, pathname) ? "selected" : ""} onClick={() => setDrawerOpen(false)}>
                    <Icon name={item.href === "/" ? "layout-grid" : item.href === "/inference-services" ? "boxes" : item.href === "/dev-environments" ? "code-xml" : "monitor"} size={18} />
                    {t(item.key)}
                  </Link>
                ))}
                {MORE_ROUTES.map((item) => (
                  <Link key={item.dataOdId} href={item.href} className={isActive(item.href, pathname) ? "selected" : ""} onClick={() => setDrawerOpen(false)}>
                    <Icon name={item.href === "/dashboards" ? "chart-no-axes-combined" : "shield-check"} size={18} />
                    {t(item.key)}
                  </Link>
                ))}
                {sectionItems.length ? (
                  <div>
                    {sectionItems.map((s) => (
                      <a key={s.hash} href={withBasePath(`${pathname}#${s.hash}`)} onClick={() => setDrawerOpen(false)}>
                        {t(s.key)}
                      </a>
                    ))}
                  </div>
                ) : null}
                <Link href="/cubepilot" onClick={() => setDrawerOpen(false)}>
                  <Icon name="sparkles" size={18} />
                  {t("nav.cubepilot")}
                </Link>
                <Link href="/settings" onClick={() => setDrawerOpen(false)}>
                  <Icon name="settings" size={18} />
                  {t("nav.settings")}
                </Link>
              </nav>
            </div>
          </section>
        </div>
      ) : null}

      {/* Documentation dialog (iframe over the page). */}
      {docsOpen ? (
        <div
          className="shade"
          onClick={(event) => {
            if (event.target === event.currentTarget) setDocsOpen(false);
          }}
        >
          <section
            className="modal"
            style={{ width: "min(1100px, 92vw)", height: "85vh" }}
            role="dialog"
            aria-modal="true"
            aria-label={t("docs.title", { brand: title || DEFAULT_BRAND })}
          >
            <header className="modal-title">
              <h2>{t("docs.title", { brand: title || DEFAULT_BRAND })}</h2>
              <button type="button" className="icon-btn" aria-label={t("docs.close")} onClick={() => setDocsOpen(false)}>
                <Icon name="x" size={19} />
              </button>
            </header>
            <div className="modal-body" style={{ padding: 0, overflow: "hidden" }}>
              <iframe
                src={withBasePath("/docs")}
                title={t("docs.title", { brand: title || DEFAULT_BRAND })}
                style={{ display: "block", width: "100%", height: "100%", border: 0 }}
              />
            </div>
          </section>
        </div>
      ) : null}
    </>
  );
}
