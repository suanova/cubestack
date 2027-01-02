"use client";

// 智能助手 (CubePilot) — three-tab portal page: 聊天 / 自动化任务 / 配置,
// rebuilt from the reference web app (github.com/suanova/cubepilot web/src)
// against the portal's /api/cubepilot/* demo routes. The panes stay mounted
// across tab switches (their fetch/state is preserved), like the prototype's
// hidden pane divs in public/copilot.html. The chat pane is the unified
// conversation surface for inference models and the CubePilot agent
// (public/chat.html).

import { Box } from "@mui/material";
import { useSyncExternalStore, useState } from "react";

import { ChatPane } from "@/components/cubepilot/ChatPane";
import { ConfigPane } from "@/components/cubepilot/ConfigPane";
import { TasksPane } from "@/components/cubepilot/TasksPane";
import {
  CUBEPILOT_TABS,
  getServerTabSnapshot,
  getTabSnapshot,
  setStoredTab,
  subscribeTab,
  type CubepilotTab,
} from "@/components/cubepilot/tabStore";
import { useI18n } from "@/lib/i18n";

export default function CubepilotPage() {
  const { t } = useI18n();
  const tab = useSyncExternalStore(subscribeTab, getTabSnapshot, getServerTabSnapshot);
  // The room's height is the reader's call: expanded, it is the page — the head
  // and the tab row fold away and the conversation takes the rows they had. The
  // flag only ever applies to the chat tab, so a selection that lands elsewhere
  // (the agent card's own way into 配置) still finds that tab's rows in place.
  const [roomExpanded, setRoomExpanded] = useState(false);
  const headless = tab === "chat" && roomExpanded;

  const tabItems: { id: CubepilotTab; label: string }[] = CUBEPILOT_TABS.map((id) => ({
    id,
    label: t(`cubepilot.tab.${id}`),
  }));

  return (
    <Box
      sx={{
        p: "26px 28px 64px",
        // The chat tab fills to the window bottom (its floating composer is
        // pinned to the viewport's bottom edge), so no page bottom padding.
        paddingBottom: tab === "chat" ? 0 : "64px",
        // …and it takes the height that is actually left, as a flex column: the
        // head is as tall as its text needs (a translated subtitle can wrap
        // where another does not), and the conversation absorbs the difference
        // instead of being pushed off the bottom edge. 77px is the app chrome
        // above this page -- the sticky topbar plus this box's top padding.
        ...(tab === "chat"
          ? {
              height: "calc(100dvh - 77px)",
              display: "flex",
              flexDirection: "column",
              minHeight: 0,
              // Narrow: the card goes back to its own height and the page
              // scrolls, which is what this layout has always done.
              "@media (max-width: 1180px)": { height: "auto", display: "block" },
            }
          : {}),
        mx: "auto",
        width: "100%",
      }}
    >
      {headless ? null : (
        // The prototype's .pt-header: title block and tab row share one line
        // over a hairline. Tabs stay a sibling of page-head (their own element,
        // not nested in it) — page-head is only the title block.
        <div className="pt-header row between wrap" style={{ marginBottom: 20 }}>
          <div data-od-id="page-head">
            <h1>{t("nav.cubepilot")}</h1>
            <p className="muted" style={{ fontSize: 13.5, marginTop: 6 }}>{t("cubepilot.sub")}</p>
          </div>
          <div
            role="tablist"
            aria-label={t("nav.cubepilot")}
            data-od-id="cubepilot-tabs"
            className="pt-tabs"
          >
            {tabItems.map((item) => {
              const active = tab === item.id;
              return (
                <button
                  key={item.id}
                  type="button"
                  role="tab"
                  id={`tab-${item.id}`}
                  aria-selected={active}
                  aria-controls={`pane-${item.id}`}
                  onClick={() => setStoredTab(item.id)}
                  data-od-id={`cp-tab-${item.id}`}
                  className={active ? "active" : undefined}
                  style={{ border: 0, cursor: "pointer", fontFamily: "inherit" }}
                >
                  {item.label}
                </button>
              );
            })}
          </div>
        </div>
      )}

      <Box
        hidden={tab !== "chat"}
        role="tabpanel"
        id="pane-chat"
        aria-labelledby="tab-chat"
        data-od-id="pane-chat"
        // The chat pane is what absorbs the leftover height: a flex container,
        // so the card inside it stretches rather than being told a number.
        sx={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
      >
        <ChatPane roomExpanded={headless} onToggleRoom={() => setRoomExpanded((open) => !open)} />
      </Box>
      <Box hidden={tab !== "tasks"} role="tabpanel" id="pane-tasks" aria-labelledby="tab-tasks" data-od-id="pane-tasks">
        <TasksPane />
      </Box>
      <Box hidden={tab !== "config"} role="tabpanel" id="pane-config" aria-labelledby="tab-config" data-od-id="pane-config">
        <ConfigPane />
      </Box>
    </Box>
  );
}
