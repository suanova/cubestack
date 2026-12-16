"use client";

// Sidebar: brand block + nav tree, matching the static prototype pages' `.side`
// (public/overview.html). The nav lists the platform modules; 监控中心 is a real
// link to /dashboards. Modules without a page yet render as dimmed placeholders
// — no link to the prototype's static .html pages. Each item carries a
// data-od-id hook for the shell's test tooling.

import { Box, SxProps, Theme, Typography } from "@mui/material";
import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { useEffect, useState, type MouseEvent as ReactMouseEvent } from "react";

import { IconName, NavIcon } from "@/components/shell/NavIcons";
import {
  DEFAULT_BRAND,
  ensureBrandingLoaded,
  useBranding,
} from "@/components/shell/brandingStore";
import { offerHandoffFromFloatingChat } from "@/components/cubepilot/agentHandoff";
import { getTabSnapshot, setStoredTab } from "@/components/cubepilot/tabStore";
import { withViewTransition } from "@/components/cubepilot/viewTransition";
import { withBasePath } from "@/lib/base-path";
import { MessageKey, useI18n } from "@/lib/i18n";
import { isActive } from "@/lib/nav";

interface NavItem {
  key: MessageKey;
  /** Real Next route; absent for placeholder modules without a page yet. */
  href?: string;
  icon: IconName;
  /** Test hook (data-od-id), consistent with side-nav/topnav/theme-toggle. */
  dataOdId: string;
}

const LINK_ITEMS: NavItem[] = [
  { key: "nav.overview", href: "/", icon: "grid", dataOdId: "nav-overview" },
  {
    key: "nav.monitoring",
    href: "/dashboards",
    icon: "activity",
    dataOdId: "nav-monitoring",
  },
  { key: "nav.inference", href: "/inference-services", icon: "server", dataOdId: "nav-inference" },
  { key: "nav.devenv", href: "/dev-environments", icon: "code", dataOdId: "nav-devenv" },
  { key: "nav.cubepilot", href: "/cubepilot", icon: "spark", dataOdId: "nav-copilot" },
];

interface AccessItem {
  key: MessageKey;
  hash: string;
  icon: IconName;
  dataOdId: string;
}

const ACCESS_ITEMS: AccessItem[] = [
  { key: "nav.ac.users", hash: "users", icon: "users", dataOdId: "nav-access-users" },
  { key: "nav.ac.organizations", hash: "organizations", icon: "org", dataOdId: "nav-access-organizations" },
  { key: "nav.ac.projects", hash: "projects", icon: "folder", dataOdId: "nav-access-projects" },
  { key: "nav.ac.quota", hash: "quota", icon: "org", dataOdId: "nav-access-quota" },
  { key: "nav.ac.roles", hash: "roles", icon: "shield", dataOdId: "nav-access-roles" },
  { key: "nav.ac.audit", hash: "audit", icon: "clock", dataOdId: "nav-access-audit" },
];

/** The hash the current tab is showing; sub-nav sections live in `#section`. */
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

function AccessLink({ item, pathname, label }: { item: AccessItem; pathname: string; label: string }) {
  const hash = useCurrentHash();
  const active = pathname === "/access-control" && (hash === item.hash || (hash === "" && item.hash === "users"));
  return (
    <Box
      component="a"
      href={withBasePath(`/access-control#${item.hash}`)}
      data-od-id={item.dataOdId}
      aria-current={active ? "page" : undefined}
      sx={{
        display: "flex",
        alignItems: "center",
        gap: "9px",
        padding: "7px 10px 7px 30px",
        borderRadius: "var(--radius)",
        fontSize: 13,
        color: "text.secondary",
        textDecoration: "none",
        ...(active ? { bgcolor: "var(--accent-soft)", color: "var(--accent-strong)", fontWeight: 550 } : {}),
        "&:hover": { bgcolor: "var(--surface)", color: "text.primary" },
      }}
    >
      <NavIcon name={item.icon} size={14} />
      <Box component="span" sx={{ lineHeight: 1.4 }}>
        {label}
      </Box>
    </Box>
  );
}

function NavLink({
  item,
  pathname,
  label,
}: {
  item: NavItem;
  pathname: string;
  label: string;
}) {
  const active = item.href !== undefined && isActive(item.href, pathname);
  const router = useRouter();
  const sx: SxProps<Theme> = {
    display: "flex",
    alignItems: "center",
    gap: "9px",
    padding: "8px 10px",
    borderRadius: "var(--radius)",
    fontSize: 13.5,
    color: "text.secondary",
    ...(active
      ? {
          bgcolor: "var(--accent-soft)",
          color: "var(--accent-strong)",
          fontWeight: 550,
        }
      : {}),
  };
  const content = (
    <>
      <NavIcon name={item.icon} />
      <Box component="span" sx={{ lineHeight: 1.4 }}>
        {label}
      </Box>
    </>
  );
  if (item.href === undefined) {
    // Placeholder module with no page yet: show the label, link to nothing.
    return (
      <Box component="span" data-od-id={item.dataOdId} sx={{ ...sx, opacity: 0.65 }}>
        {content}
      </Box>
    );
  }
  // The two navigations that ARE a conversation changing size: entering the
  // assistant's chat page, and leaving it while its agent pane is on screen. Both go
  // through a view transition (the panel thread growing into the pane, the pane
  // collapsing back into the launcher) and the entry also hands over whatever the
  // floating panel is showing. Every other link navigates as it always did.
  const entersChat = item.href === "/cubepilot";
  const leavesChatPane = pathname === "/cubepilot" && getTabSnapshot() === "chat";
  const onClick =
    entersChat || leavesChatPane
      ? (event: ReactMouseEvent<HTMLAnchorElement>) => {
          // Anything but a plain left click is the browser's (new tab, new
          // window, download): those must keep working, un-transitioned.
          if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
          event.preventDefault();
          if (entersChat) {
            // The module opens on whichever tab was last used, and the reader
            // asked for the assistant: landing on 自动化任务 with the thread
            // handed over behind it would answer a different request.
            setStoredTab("chat");
            offerHandoffFromFloatingChat();
          }
          withViewTransition(
            () => router.push(item.href as string),
            entersChat
              ? () => !!document.querySelector('[data-od-id="pane-chat"]')
              : () => !!document.querySelector('[data-od-id="fchat-fab"]'),
          );
        }
      : undefined;
  return (
    <Box
      component={Link}
      href={item.href}
      data-od-id={item.dataOdId}
      aria-current={active ? "page" : undefined}
      onClick={onClick}
      sx={{
        ...sx,
        textDecoration: "none",
        "&:hover": { bgcolor: "var(--surface)", color: "text.primary" },
      }}
    >
      {content}
    </Box>
  );
}

export function Sidebar() {
  const pathname = usePathname();
  // Start expanded when the current route is already inside Access Control;
  // otherwise the group opens on first click.
  const [accessOpen, setAccessOpen] = useState(() => pathname.startsWith("/access-control"));
  const { t } = useI18n();
  // The cluster-wide logo + wordmark an admin set on the 设置 page. The server
  // renders the defaults; the store fills them in after hydration.
  const { logo, title, subtitle } = useBranding();
  useEffect(() => {
    ensureBrandingLoaded();
  }, []);

  const sectionLabelSx: SxProps<Theme> = {
    margin: 0,
    fontFamily: "var(--font-mono)",
    fontSize: 10.5,
    letterSpacing: "0.09em",
    textTransform: "uppercase",
    color: "text.secondary",
    padding: "0 10px 6px",
  };

  return (
    <Box
      component="aside"
      data-od-id="side-nav"
      sx={{
        borderRight: 1,
        borderColor: "divider",
        padding: "18px 14px",
        display: "flex",
        flexDirection: "column",
        gap: "26px",
        position: "sticky",
        top: 0,
        height: "100vh",
        overflowY: "auto",
        bgcolor: "background.default",
      }}
    >
      <Box
        component={Link}
        href="/"
        sx={{
          display: "flex",
          alignItems: "center",
          gap: "10px",
          padding: "2px 8px",
          textDecoration: "none",
          color: "text.primary",
        }}
      >
        {logo ? (
          // A custom logo sits to the left of the wordmark.
          <Box
            component="img"
            src={logo}
            // Decorative: the wordmark beside it already names the brand.
            alt=""
            data-od-id="brand-logo"
            sx={{
              display: "block",
              width: "auto",
              height: "auto",
              maxWidth: 96,
              maxHeight: 40,
              objectFit: "contain",
              flex: "none",
            }}
          />
        ) : (
          <Box
            sx={{
              width: 28,
              height: 28,
              borderRadius: "var(--radius)",
              bgcolor: "text.primary",
              color: "background.default",
              display: "grid",
              placeItems: "center",
              flex: "none",
            }}
          >
            <NavIcon name="brand" size={16} />
          </Box>
        )}
        <Box
          component="span"
          sx={{
            fontWeight: 650,
            fontSize: 14.5,
            letterSpacing: "-0.01em",
            lineHeight: 1.2,
            minWidth: 0,
          }}
        >
          {title || DEFAULT_BRAND}
          <Box
            component="small"
            sx={{
              display: "block",
              color: "text.secondary",
              fontWeight: 400,
              fontSize: 11,
            }}
          >
            {subtitle || t("brand.sub")}
          </Box>
        </Box>
      </Box>

      <Box
        component="nav"
        aria-label={t("nav.aria")}
        sx={{ display: "flex", flexDirection: "column", gap: "2px" }}
      >
        <Typography sx={sectionLabelSx}>{t("nav.section.portal")}</Typography>
        {LINK_ITEMS.map((item) => (
          <NavLink
            key={item.key}
            item={item}
            pathname={pathname}
            label={t(item.key)}
          />
        ))}
        <Box
          component="button"
          type="button"
          data-od-id="nav-access-control"
          aria-expanded={accessOpen}
          onClick={() => setAccessOpen((open) => !open)}
          sx={{
            display: "flex",
            alignItems: "center",
            gap: "9px",
            width: "100%",
            padding: "8px 10px",
            border: 0,
            borderRadius: "var(--radius)",
            background: "none",
            font: "inherit",
            fontSize: 13.5,
            textAlign: "left",
            cursor: "pointer",
            color: pathname.startsWith("/access-control") ? "var(--accent-strong)" : "text.secondary",
            fontWeight: pathname.startsWith("/access-control") ? 550 : 400,
            "&:hover": { bgcolor: "var(--surface)", color: "text.primary" },
          }}
        >
          <NavIcon name="shield" />
          <Box component="span" sx={{ lineHeight: 1.4 }}>
            {t("nav.accessControl")}
          </Box>
          <Box
            component="span"
            sx={{
              marginLeft: "auto",
              display: "flex",
              color: "text.secondary",
              transition: "transform 150ms ease",
              transform: accessOpen ? "rotate(90deg)" : "none",
            }}
          >
            <NavIcon name="chevron" size={13} />
          </Box>
        </Box>
        {accessOpen
          ? ACCESS_ITEMS.map((item) => (
              <AccessLink key={item.key} item={item} pathname={pathname} label={t(item.key)} />
            ))
          : null}
      </Box>
    </Box>
  );
}
