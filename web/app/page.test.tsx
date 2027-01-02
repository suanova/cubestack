import { createElement } from "react";
import { createRoot } from "react-dom/client";
import { act } from "react-dom/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import OverviewPage from "./page";
import { overviewSummary as summary } from "@/test/fixtures/overview";

vi.mock("next/link", () => ({
  default: (props: Record<string, unknown>) => createElement("a", props),
}));

vi.mock("@/lib/perses/theme", () => ({
  platformPalette: {
    light: { accent: "#1677ff", bg: "#ffffff", surface: "#f7f8fa", fg: "#111111", muted: "#6b7280", border: "#d9dee7" },
    dark: { accent: "#1677ff", bg: "#111111", surface: "#1f1f1f", fg: "#ffffff", muted: "#9ca3af", border: "#34373c" },
  },
  usePlatformTheme: () => "light",
}));

function cardText(container: HTMLElement, dataOdId: string): string {
  return container.querySelector(`[data-od-id="${dataOdId}"]`)?.textContent ?? "";
}

describe("overview landing page", () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem("cubestack-locale", "zh-CN");
    document.documentElement.dataset.locale = "zh-CN";
    (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
    document.body.innerHTML = "";
  });

  function renderPage() {
    const container = document.createElement("div");
    document.body.appendChild(container);
    const root = createRoot(container);
    act(() => {
      root.render(createElement(OverviewPage));
    });
    return { container, root };
  }

  const sampleServices = [
    { name: "deepseek-v3-llm", namespace: "inference", engine: "vllm", modelRef: "DeepSeek-V3", phase: "Ready", gpuRoles: [{ name: "main", gpuPerPod: 8, replicas: 1, groupSize: 1 }], gpuPerPod: 8, metrics: { qps: 142, p95: 48, tps: null, spark: [1, 2, 3, 2, 4] } },
    { name: "qwen2.5-72b", namespace: "inference", engine: "sglang", modelRef: "Qwen2.5-72B", phase: "Progressing", gpuRoles: [{ name: "main", gpuPerPod: 4, replicas: 1, groupSize: 1 }], gpuPerPod: 4, metrics: null },
  ];

  function stubOverview(payload: object, ok = true) {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.includes("/api/inferenceservices")) return { ok: true, status: 200, json: async () => ({ items: sampleServices }) };
        if (url.includes("/api/devenvironments")) return { ok: true, status: 200, json: async () => ({ items: [] }) };
        return { ok, status: ok ? 200 : 500, json: async () => payload };
      }),
    );
  }

  it("shows a loading state until the cluster request resolves", () => {
    stubOverview(summary());
    const { container, root } = renderPage();

    expect(container.querySelector('[data-od-id="overview-loading"]')).not.toBeNull();
    expect(container.textContent).toContain("加载中…");

    act(() => root.unmount());
  });

  it("renders the hero stats, workload rows and GPU allocation from live data", async () => {
    stubOverview(summary());
    const { container, root } = renderPage();
    await act(async () => {});

    expect(container.textContent).toContain("Kubernetes v1.29 · 16 节点");
    expect(cardText(container, "kpi-util")).toContain("GPU 利用率");
    expect(cardText(container, "kpi-util")).toContain("62%");
    expect(cardText(container, "kpi-mem")).toContain("显存占用");
    expect(cardText(container, "kpi-mem")).toContain("58%");
    expect(cardText(container, "kpi-alloc")).toContain("80/ 128");
    expect(cardText(container, "kpi-nodes")).toContain("15/ 16");

    // Workloads panel: live service rows under the inference tab.
    const work = cardText(container, "workloads-panel");
    expect(work).toContain("工作负载");
    expect(work).toContain("deepseek-v3-llm");
    expect(work).toContain("已就绪");
    expect(work).toContain("142");
    expect(work).toContain("qwen2.5-72b");

    // GPU allocation panel: 128 cells + legend counts.
    const pool = container.querySelector(".home-pool") as HTMLElement;
    expect(pool.textContent).toContain("GPU 资源分配");
    expect(pool.textContent).toContain("63");
    expect(pool.textContent).toContain("已分配 80 / 128 张");
    expect(pool.querySelectorAll(".pool-cells button")).toHaveLength(128);
    expect(pool.textContent).toContain("50");
    expect(pool.textContent).toContain("30");
    expect(pool.textContent).toContain("48");

    // Inbox derives attention items from the summary.
    const inbox = container.querySelector(".home-inbox") as HTMLElement;
    expect(inbox.textContent).toContain("节点未就绪");
    expect(inbox.textContent).toContain("推理服务准备中");
    expect(inbox.textContent).toContain("开发环境已停止");

    act(() => root.unmount());
  });

  it("shows dashes without trend data", async () => {
    stubOverview(summary({ trend: null }));
    const { container, root } = renderPage();
    await act(async () => {});

    expect(cardText(container, "kpi-util")).toContain("—");
    expect(cardText(container, "kpi-mem")).toContain("—");
    expect(cardText(container, "kpi-alloc")).toContain("80");

    act(() => root.unmount());
  });

  it("polls /api/overview every 30s and pauses while the tab is hidden", async () => {
    vi.useFakeTimers();
    const first = summary();
    const second = summary({ trend: null });
    const third = summary({ trend: null });
    second.nodes.total = 17;
    third.nodes.total = 18;
    let calls = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.includes("/api/inferenceservices") || url.includes("/api/devenvironments")) {
          return { ok: true, status: 200, json: async () => ({ items: [] }) };
        }
        const payload = [first, second, third][Math.min(calls, 2)];
        calls += 1;
        return { ok: true, status: 200, json: async () => payload };
      }),
    );

    const { container, root } = renderPage();
    await act(async () => {});
    expect(calls).toBe(1);
    expect(container.textContent).toContain("16 节点");

    await act(async () => {
      vi.advanceTimersByTime(30_000);
      await Promise.resolve();
    });
    expect(calls).toBe(2);
    expect(container.textContent).toContain("17 节点");

    Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await act(async () => {
      vi.advanceTimersByTime(120_000);
    });
    expect(calls).toBe(2);

    Object.defineProperty(document, "hidden", { configurable: true, get: () => false });
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await act(async () => {
      vi.advanceTimersByTime(30_000);
      await Promise.resolve();
    });
    expect(calls).toBe(3);
    expect(container.textContent).toContain("18 节点");

    act(() => root.unmount());
  });

  it("shows an error with a retry button when the cluster request fails", async () => {
    stubOverview({ error: "Failed to load overview" }, false);
    const { container, root } = renderPage();
    await act(async () => {});

    expect(container.querySelector('[data-od-id="overview-error"]')).not.toBeNull();
    expect(cardText(container, "overview-error")).toContain("加载失败");
    expect(cardText(container, "overview-error")).toContain("重试");

    act(() => root.unmount());
  });
});
