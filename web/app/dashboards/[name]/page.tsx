"use client";

// Dashboard viewer page: fetch the dashboard named by the route param and
// render it via PersesIslandHost (which mounts the react-18 perses island).
// Next 15 passes params to client pages as a Promise, unwrapped below.

import { Box, CircularProgress, Typography } from "@mui/material";
import { DashboardResource } from "@perses-dev/client";
import { useEffect, useState } from "react";

import { PersesIslandHost } from "@/components/perses/PersesIslandHost";
import { useI18n } from "@/lib/i18n";
import { PERSES_PROJECT } from "@/lib/perses/config";
import { fetchDashboard } from "@/lib/perses/perses-client";

export default function DashboardPage({ params }: { params: Promise<{ name: string }> }) {
  const { t } = useI18n();
  const [name, setName] = useState<string | null>(null);
  const [dashboard, setDashboard] = useState<DashboardResource | null>(null);
  const [viewError, setViewError] = useState<string | null>(null);

  // Next 15 passes params to segments as a Promise; unwrap it here (React 18
  // has no use() to hand the promise to, so resolve it in an effect).
  useEffect(() => {
    let cancelled = false;
    params.then((p) => {
      if (!cancelled) setName(p.name);
    });
    return () => {
      cancelled = true;
    };
  }, [params]);

  useEffect(() => {
    if (name === null) return;
    let cancelled = false;
    // Intentionally reset the view before fetching the new dashboard when the
    // route param changes. react-hooks v7 flags synchronous setState-in-effect.
    /* eslint-disable react-hooks/set-state-in-effect */
    setViewError(null);
    setDashboard(null);
    /* eslint-enable react-hooks/set-state-in-effect */
    fetchDashboard(PERSES_PROJECT, name)
      .then((resource) => {
        if (!cancelled) setDashboard(resource);
      })
      .catch((err: unknown) => {
        if (!cancelled) {
          setViewError(err instanceof Error ? err.message : String(err));
        }
      });
    return () => {
      cancelled = true;
    };
  }, [name]);

  const title = dashboard?.spec.display?.name ?? name ?? "";

  return (
    <Box className="frame" sx={{ p: "30px 0 64px" }}>
      <Typography
        component="h1"
        sx={{
          fontSize: { xs: 24, md: 28 },
          fontWeight: 625,
          letterSpacing: "-0.7px",
          lineHeight: 1.2,
          mb: "20px",
          color: "var(--heading)",
        }}
      >
        {title}
      </Typography>

      {viewError ? (
        <Typography color="error">{t("dash.viewError", { error: viewError })}</Typography>
      ) : !dashboard ? (
        <CircularProgress />
      ) : (
        <PersesIslandHost
          project={PERSES_PROJECT}
          dashboardName={dashboard.metadata.name}
          dashboardResource={dashboard}
        />
      )}
    </Box>
  );
}
