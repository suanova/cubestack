// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";

import { authedGet, bareGet } from "@/test/auth";
import { clearGatewayCaches } from "@/lib/cubepilot/gateway";

const { listNamespacedService } = vi.hoisted(() => ({ listNamespacedService: vi.fn() }));
vi.mock("@/lib/kubernetes", () => ({
  getCoreClient: () => ({ listNamespacedService }),
  getKubeConfig: () => ({ getCurrentCluster: () => null }),
}));

const { GET } = await import("./route");

describe("/api/cubepilot/playground/services", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
    listNamespacedService.mockReset();
    clearGatewayCaches();
    delete process.env.SESSION_SECRET;
  });

  it("rejects unauthenticated requests", async () => {
    expect((await GET(await bareGet(), undefined)).status).toBe(401);
  });

  it("fetches from the legacy override and displays the separately advertised endpoint", async () => {
    vi.stubEnv("CUBESTACK_GATEWAT_URL", "http://gw.test:8080");
    vi.stubEnv("CUBESTACK_GATEWAY_PUBLIC_URL", "https://models.test:30443");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        expect(url).toBe("http://gw.test:8080/v1/models");
        return new Response(JSON.stringify({ object: "list", data: [{ id: "qwen38-27b-fp16", owned_by: "cubestack" }, { id: "dsv4" }] }), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }),
    );
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(200);
    const body = (await res.json()) as { models: Array<{ id: string; ownedBy: string }>; endpoint: string | null };
    expect(body.models).toEqual([
      { id: "qwen38-27b-fp16", ownedBy: "cubestack" },
      { id: "dsv4", ownedBy: "" },
    ]);
    expect(body.endpoint).toBe("https://models.test:30443");
  });

  it.each([
    { publicUrl: "", displayed: null },
    { publicUrl: "https://gateway.example:30443/", displayed: "https://gateway.example:30443" },
    { publicUrl: "https://gateway.example/api/", displayed: "https://gateway.example/api" },
    { publicUrl: "https://gateway.example/?token=private", displayed: null },
    { publicUrl: "https://gateway.example/#private", displayed: null },
    { publicUrl: "https://gateway.example/?", displayed: null },
    { publicUrl: "https://gateway.example/#", displayed: null },
    { publicUrl: "https://user:pass@gateway.example/", displayed: null },
    { publicUrl: "https://gateway.envoy-gateway-system.svc.cluster.local/", displayed: null },
    { publicUrl: "https://192.168.10.2:30443/", displayed: "https://192.168.10.2:30443" },
    { publicUrl: "https://[fd00:1::2]:30443/", displayed: "https://[fd00:1::2]:30443" },
    { publicUrl: "http://test.localhost.:8899/", displayed: null },
    { publicUrl: "http://127.0.0.2/", displayed: null },
    { publicUrl: "http://[::1]/", displayed: null },
    { publicUrl: "http://[::ffff:127.0.0.1]/", displayed: null },
    { publicUrl: "http://169.254.169.254/", displayed: null },
    { publicUrl: "http://[fe90::1]/", displayed: null },
    { publicUrl: "http://0.0.0.0:8080/", displayed: null },
    { publicUrl: "http://[::]:8080/", displayed: null },
  ])("keeps the internal address out of the copy field (public URL '$publicUrl')", async ({ publicUrl, displayed }) => {
    vi.stubEnv("KUBERNETES_SERVICE_HOST", "10.0.0.1");
    vi.stubEnv("KUBERNETES_SERVICE_PORT", "443");
    vi.stubEnv("CUBESTACK_GATEWAY_PUBLIC_URL", publicUrl);
    listNamespacedService.mockResolvedValue({
      items: [{
        metadata: { name: "internal", labels: { "cubestack.io/gateway-internal-for": "cubestack-gateway" } },
        spec: { type: "ClusterIP", ports: [{ port: 443 }] },
      }],
    });
    const fetchMock = vi.fn(async () => Response.json({ data: [] }));
    vi.stubGlobal("fetch", fetchMock);
    const res = await GET(await authedGet(), undefined);
    expect(await res.json()).toEqual({ models: [], endpoint: displayed });
    expect(fetchMock).toHaveBeenCalledWith("https://internal.envoy-gateway-system.svc/v1/models", expect.anything());
  });

  it.each([
    ["CUBESTACK_GATEWAY_URL", "http://localhost:8899"],
    ["CUBESTACK_GATEWAY_URL", "https://192.168.10.2:30443"],
    ["CUBESTACK_GATEWAY_URL", "https://custom.corp.example"],
    ["CUBESTACK_GATEWAT_URL", "http://gw.test:8080"],
  ])("fetches the configured catalog without publishing %s=%s", async (variable, upstream) => {
    vi.stubEnv(variable, upstream);
    vi.stubEnv("CUBESTACK_GATEWAY_PUBLIC_URL", "");
    const fetchMock = vi.fn(async () => Response.json({ data: [] }));
    vi.stubGlobal("fetch", fetchMock);
    const res = await GET(await authedGet(), undefined);
    expect(await res.json()).toEqual({ models: [], endpoint: null });
    expect(fetchMock).toHaveBeenCalledWith(`${upstream}/v1/models`, expect.anything());
  });

  it("returns 502 without the upstream detail when /v1/models fails", async () => {
    vi.stubEnv("CUBESTACK_GATEWAT_URL", "http://gw.test:8080");
    vi.stubGlobal("fetch", vi.fn(async () => new Response("boom", { status: 404 })));
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(502);
    // A fixed phrase, not the upstream body or the status: nothing downstream
    // shows it, and an internal detail is not this route's to hand out.
    expect(await res.json()).toEqual({ models: [], endpoint: null, error: "model catalog unavailable" });
  });

  it("returns 502 without the transport error when the gateway is unreachable", async () => {
    // The shape a cluster with no platform model service produces: Node's fetch
    // rejects with "TypeError: fetch failed" (cause ENOTFOUND), and that string
    // used to travel all the way into the page.
    vi.stubEnv("CUBESTACK_GATEWAT_URL", "http://gw.test:8080");
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        throw new TypeError("fetch failed");
      }),
    );
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(502);
    expect(await res.json()).toEqual({ models: [], endpoint: null, error: "model catalog unavailable" });
  });

  it("returns 503 with the same fixed phrase when no gateway is resolvable", async () => {
    // No env override and no discoverable Service: the body must not repeat the
    // resolution hint (an env var name, a namespace) either.
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(503);
    expect(await res.json()).toEqual({ models: [], endpoint: null, error: "model catalog unavailable" });
  });
});
