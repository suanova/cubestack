// @vitest-environment node
import { readFile } from "node:fs/promises";

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { dictionaries } from "@/lib/i18n/dictionaries";

import { authedGet, authedRequest } from "@/test/auth";

const {
  listNamespace,
  createNamespacedSecret,
  listClusterCustomObject,
  getNamespacedCustomObject,
  patchNamespacedCustomObject,
  createNamespacedCustomObject,
  deleteNamespacedCustomObject,
} = vi.hoisted(() => ({
  listNamespace: vi.fn(),
  createNamespacedSecret: vi.fn(),
  listClusterCustomObject: vi.fn(),
  getNamespacedCustomObject: vi.fn(),
  patchNamespacedCustomObject: vi.fn(),
  createNamespacedCustomObject: vi.fn(),
  deleteNamespacedCustomObject: vi.fn(),
}));

vi.mock("@/lib/kubernetes", () => ({
  getCoreClient: () => ({ listNamespace, createNamespacedSecret }),
  getCustomObjectsClient: () => ({ listClusterCustomObject, getNamespacedCustomObject, patchNamespacedCustomObject, createNamespacedCustomObject, deleteNamespacedCustomObject }),
}));

/** The cluster fixture mirrors the real KinD data: one running, one stopped env. */
function stubCluster() {
  listNamespace.mockResolvedValue({ items: [{ metadata: { name: "project-a" } }, { metadata: { name: "default" } }] });
  listClusterCustomObject.mockResolvedValue({
    items: [
      {
        metadata: {
          name: "jupyter-nlp-ln",
          namespace: "project-a",
          creationTimestamp: "2026-09-01T06:12:00Z",
        },
        spec: {
          type: "jupyter",
          image: "harbor.isuanova.com/suanova/cuda-pytorch:latest",
          running: true,
          resources: { gpu: { vendor: "nvidia", count: 2, model: "H200" }, cpu: "16", memory: "64Gi" },
          storage: { size: "200Gi", mountPath: "/home/ubuntu" },
          lifecycle: { idleTimeout: 3600 },
        },
        status: {
          phase: { name: "Running" },
          endpoints: [{ name: "jupyter", address: "https://dev.cubestack.local/ws/jupyter-nlp-ln" }],
          conditions: [
            { type: "PodScheduled", status: "True", reason: "Scheduled", message: "" },
            { type: "Ready", status: "True", reason: "Running", message: "" },
          ],
          sshClientKeySecret: { name: "jupyter-nlp-ln-ssh-client-key" },
          jupyterTokenSecret: { name: "jupyter-nlp-ln-jupyter-token", namespace: "project-a" },
        },
      },
      {
        metadata: {
          name: "ssh-dataset-prep",
          namespace: "project-a",
          creationTimestamp: "2026-08-30T12:00:00Z",
        },
        spec: {
          type: "ssh",
          image: "harbor.isuanova.com/suanova/ssh-ubuntu22.04:latest",
          running: false,
          // No count: the projection has to apply the CRD's default of 1.
          resources: { gpu: { vendor: "metax" }, cpu: "32", memory: "128Gi" },
        },
        status: { phase: { name: "Stopped" } },
      },
    ],
  });
}

async function importRoute() {
  return import("./route");
}

function clearMocks() {
  listNamespace.mockClear();
  createNamespacedSecret.mockClear();
  listClusterCustomObject.mockClear();
  getNamespacedCustomObject.mockClear();
  patchNamespacedCustomObject.mockClear();
  createNamespacedCustomObject.mockClear();
  deleteNamespacedCustomObject.mockClear();
}

describe("GET /api/devenvironments", () => {
  beforeEach(() => {
    vi.resetModules();
    clearMocks();
    stubCluster();
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("lists every environment, newest first, projected with resolved spec/status", async () => {
    const { GET } = await importRoute();
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(200);
    const body = await res.json();
    // Newest first: jupyter-nlp-ln (09-01) before ssh-dataset-prep (08-30).
    expect(body.items.map((i: { name: string }) => i.name)).toEqual(["jupyter-nlp-ln", "ssh-dataset-prep"]);

    const [jupyter] = body.items;
    expect(jupyter).toMatchObject({
      name: "jupyter-nlp-ln",
      namespace: "project-a",
      type: "jupyter",
      image: "harbor.isuanova.com/suanova/cuda-pytorch:latest",
      running: true,
      resources: { gpu: { vendor: "nvidia", count: 2, model: "H200" }, cpu: "16", memory: "64Gi" },
      storage: { size: "200Gi", mountPath: "/home/ubuntu" },
      idleTimeout: 3600,
      phase: "Running",
      sshClientKeySecret: "jupyter-nlp-ln-ssh-client-key",
      jupyterTokenSecret: { name: "jupyter-nlp-ln-jupyter-token", namespace: "project-a" },
      endpoints: [{ name: "jupyter", address: "https://dev.cubestack.local/ws/jupyter-nlp-ln" }],
    });
    expect(jupyter.conditions).toHaveLength(2);
    expect(jupyter.conditions[0]).toMatchObject({ type: "PodScheduled", status: "True" });

    const [, ssh] = body.items;
    expect(ssh.phase).toBe("Stopped");
    expect(ssh.endpoints).toEqual([]);
    // An ssh environment has no jupyter token, and the projection says so with
    // a null rather than an empty record the UI would have to know to skip.
    expect(ssh.jupyterTokenSecret).toBeNull();
    // gpu.vendor is taken as written and gpu.count falls back to the CRD's 1.
    // The model, unstated, is null rather than "" — an environment that left the
    // model open, which is a different statement from naming one.
    expect(ssh.resources.gpu).toEqual({ vendor: "metax", count: 1, model: null });
  });

  it("projects a T-Head environment as thead, not as the default vendor", async () => {
    listClusterCustomObject.mockResolvedValue({
      items: [
        {
          metadata: { name: "ppu-training", namespace: "project-a" },
          spec: {
            type: "ssh",
            image: "harbor.isuanova.com/suanova/ppu-pytorch:latest",
            resources: { gpu: { vendor: "thead", count: 2, model: "ZW-M890P" }, cpu: "32", memory: "128Gi" },
          },
        },
      ],
    });

    const { GET } = await importRoute();
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(200);
    const body = await res.json();
    // The vendor is taken as written for every value the CRD accepts: reading
    // every non-metax vendor as nvidia would show the T-Head environment as an
    // NVIDIA one, which is the whole two-vendor assumption resurfacing.
    expect(body.items[0].resources.gpu).toEqual({ vendor: "thead", count: 2, model: "ZW-M890P" });
  });

  it("projects an AMD environment as amd, not as the default vendor", async () => {
    listClusterCustomObject.mockResolvedValue({
      items: [
        {
          metadata: { name: "rocm-training", namespace: "project-a" },
          spec: {
            type: "ssh",
            image: "harbor.isuanova.com/suanova/rocm-pytorch:latest",
            resources: { gpu: { vendor: "amd", count: 4, model: "AMD_Instinct_MI300X_OAM" }, cpu: "32", memory: "128Gi" },
          },
        },
      ],
    });

    const { GET } = await importRoute();
    const res = await GET(await authedGet(), undefined);
    expect(res.status).toBe(200);
    const body = await res.json();
    expect(body.items[0].resources.gpu).toEqual({ vendor: "amd", count: 4, model: "AMD_Instinct_MI300X_OAM" });
  });

  it("projects spec.volumes / ports / runtime without inventing a workspace path", async () => {
    listClusterCustomObject.mockResolvedValue({
      items: [
        {
          metadata: { name: "pinned", namespace: "project-a" },
          spec: {
            type: "ssh",
            // The workspace is to outlive the environment, so the projection
            // has to carry that rather than the schema default.
            storage: { size: "100Gi", mountPath: "/data", pvcRetention: "retain" },
            volumes: [{ name: "data-cache", pvcName: "data-cache", mountPath: "/cache", readOnly: true }],
            ports: [{ name: "api", containerPort: 8080 }],
            runtime: {
              env: [
                { name: "HF_TOKEN", value: "hf_xxx" },
                { name: "HF_HOME", value: "/cache" },
                { name: "OPS_KEY", valueFrom: { secretKeyRef: { name: "ops", key: "key" } } },
              ],
              command: ["python", "-m", "jupyter", "lab"],
              args: ["--port", "8080"],
            },
          },
        },
        {
          metadata: { name: "derived", namespace: "project-a" },
          // spec.storage.size with no mountPath: the controller derives the
          // path, so the projection must say so rather than claim /workspace.
          spec: { type: "jupyter", storage: { size: "100Gi" } },
          // A SecretReference's namespace is optional: the controller writes the
          // token beside the environment, so the projection falls back to the
          // environment's own namespace rather than carrying a blank.
          status: { jupyterTokenSecret: { name: "derived-jupyter-token" } },
        },
      ],
    });
    const { GET } = await importRoute();
    const body = await (await GET(await authedGet(), undefined)).json();
    const [pinned, derived] = body.items;

    expect(pinned.storage).toEqual({ size: "100Gi", mountPath: "/data", pvcRetention: "retain" });
    expect(pinned.volumes).toEqual([{ name: "data-cache", pvcName: "data-cache", mountPath: "/cache", readOnly: true }]);
    // The type is defaulted the way the CRD does; a literal value is reduced to
    // "there is one" — the list never carries it — and a valueFrom is carried
    // as the source it reads from.
    expect(pinned.ports).toEqual([{ name: "api", type: "http", containerPort: 8080 }]);
    expect(pinned.env).toEqual([
      { name: "HF_TOKEN", hasValue: true, valueFrom: null },
      { name: "HF_HOME", hasValue: true, valueFrom: null },
      { name: "OPS_KEY", hasValue: false, valueFrom: "secretKeyRef ops/key" },
    ]);
    expect(pinned.command).toEqual(["python", "-m", "jupyter", "lab"]);
    expect(pinned.args).toEqual(["--port", "8080"]);
    expect(pinned.jupyterTokenSecret).toBeNull();

    // Never "unknown": the workspace of an object that predates the field is
    // reclaimed by the schema default, and the delete path reads this.
    expect(derived.storage).toEqual({ size: "100Gi", mountPath: null, pvcRetention: "delete" });
    expect(derived.jupyterTokenSecret).toEqual({ name: "derived-jupyter-token", namespace: "project-a" });
  });

  it("defaults absent spec fields so rendering never crashes", async () => {
    listClusterCustomObject.mockResolvedValue({
      items: [
        {
          metadata: { name: "minimal", namespace: "default" },
          // No spec at all: every optional field must still project.
        },
      ],
    });
    const { GET } = await importRoute();
    const res = await GET(await authedGet(), undefined);
    const body = await res.json();
    expect(body.items[0]).toEqual({
      name: "minimal",
      namespace: "default",
      createdAt: null,
      type: "ssh", // default type per the CRD
      image: "—",
      running: false,
      // No spec.resources.gpu block: the environment requests no accelerator,
      // which is a state the UI must render rather than invent a GPU for.
      resources: { gpu: null, cpu: "—", memory: "—" },
      storage: null,
      volumes: [],
      env: [],
      command: [],
      args: [],
      ports: [],
      idleTimeout: 0,
      sshEnabled: false,
      // The two states an object that carries neither field projects to: no
      // pin, and the CRD's default egress of restricted.
      nodeSelector: {},
      egressUnrestricted: false,
      phase: null,
      phaseReason: null,
      endpoints: [],
      conditions: [],
      sshClientKeySecret: null,
      jupyterTokenSecret: null,
    });
  });

  it("carries the pin verbatim and resolves an absent egress block to restricted", async () => {
    listClusterCustomObject.mockResolvedValue({
      items: [
        {
          metadata: { name: "pinned", namespace: "project-a" },
          spec: {
            type: "ssh",
            // Written by hand with more than the wizard's hostname pin: the panel
            // reports where the pod will land, so it carries the selector as the
            // environment states it rather than as the wizard would have written it.
            nodeSelector: { "kubernetes.io/hostname": "worker-01", "node-pool": "gpu" },
            network: { egress: { unrestricted: true } },
          },
        },
        {
          metadata: { name: "silent", namespace: "project-a" },
          // The state most environments are in: no network block at all, because
          // restricted is what the CRD applies to an absent field.
          spec: { type: "ssh" },
        },
      ],
    });
    const { GET } = await importRoute();
    const [pinned, silent] = (await (await GET(await authedGet(), undefined)).json()).items;

    expect(pinned.nodeSelector).toEqual({ "kubernetes.io/hostname": "worker-01", "node-pool": "gpu" });
    expect(pinned.egressUnrestricted).toBe(true);
    expect(silent.nodeSelector).toEqual({});
    expect(silent.egressUnrestricted).toBe(false);
  });
});

describe("POST /api/devenvironments", () => {
  beforeEach(() => {
    vi.resetModules();
    clearMocks();
    stubCluster();
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("rejects a name that is not a DNS-1035 label", async () => {
    const { POST } = await importRoute();
    const res = await POST(await authedRequest({ method: "POST", body: JSON.stringify({ name: "Bad Name", namespace: "project-a", type: "jupyter", image: "img", accelerator: "nvidia", gpuCount: 1 }) }), undefined);
    expect(res.status).toBe(400);
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("rejects a name starting with a digit", async () => {
    // A DNS-1123 label admits it; a Service name does not, and the operator's
    // admission policy follows the Service.
    const { POST } = await importRoute();
    const res = await POST(await authedRequest({ method: "POST", body: JSON.stringify({ name: "9lives", namespace: "project-a", type: "jupyter", image: "img", accelerator: "nvidia", gpuCount: 1 }) }), undefined);
    expect(res.status).toBe(400);
    expect(await res.json()).toMatchObject({ error: "nameInvalid" });
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("rejects an unknown namespace", async () => {
    const { POST } = await importRoute();
    const res = await POST(await authedRequest({ method: "POST", body: JSON.stringify({ name: "ok-name", namespace: "missing", type: "jupyter", image: "img", accelerator: "nvidia", gpuCount: 1 }) }), undefined);
    expect(res.status).toBe(400);
    expect(await res.json()).toMatchObject({ error: "namespaceMissing", params: { namespace: "missing" } });
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("rejects a duplicate env name in the namespace", async () => {
    const { POST } = await importRoute();
    const res = await POST(await authedRequest({ method: "POST", body: JSON.stringify({ name: "jupyter-nlp-ln", namespace: "project-a", type: "jupyter", image: "img", accelerator: "nvidia", gpuCount: 1 }) }), undefined);
    expect(res.status).toBe(400);
    expect(await res.json()).toMatchObject({ error: "nameTaken", params: { name: "jupyter-nlp-ln" } });
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("rejects an out-of-range gpuCount", async () => {
    const { POST } = await importRoute();
    const res = await POST(await authedRequest({ method: "POST", body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "jupyter", image: "img", accelerator: "nvidia", gpuCount: 0 }) }), undefined);
    expect(res.status).toBe(400);
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("rejects an accelerator that is not an offered choice", async () => {
    const { POST } = await importRoute();
    const res = await POST(await authedRequest({ method: "POST", body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "jupyter", image: "img", accelerator: "bogus", gpuCount: 1 }) }), undefined);
    expect(res.status).toBe(400);
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("takes any idle timeout an int32 can hold, and refuses what it cannot", async () => {
    // spec.lifecycle.idleTimeout is an int32 in seconds, 0 meaning "never shut
    // down", and the CRD bounds it no further — so the wizard's four presets are
    // not the API's rule. Anything wider than an int32 would come back from the
    // API server as an opaque 422, which is what this bound exists to prevent.
    expect(await postedSpec({ idleTimeout: 300 })).toMatchObject({ lifecycle: { idleTimeout: 300 } });
    expect(await postedSpec({ idleTimeout: 2147483647 })).toMatchObject({ lifecycle: { idleTimeout: 2147483647 } });

    expect(await rejectedPost({ idleTimeout: -1 })).toContain("idleTimeout");
    expect(await rejectedPost({ idleTimeout: 1.5 })).toContain("idleTimeout");
    expect(await rejectedPost({ idleTimeout: 2147483648 })).toContain("idleTimeout");
  });

  it("creates the CR with CRD-backed fields and carries over optional cpu/memory", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [{ metadata: { name: "jupyter-nlp-ln", namespace: "project-a" } }] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "jupyter-recsys",
          namespace: "project-a",
          type: "jupyter",
          image: "harbor.isuanova.com/suanova/cuda-pytorch:latest",
          accelerator: "nvidia",
          gpuCount: 4,
          cpu: "64",
          memory: "256Gi",
          storageGi: 300,
          idleTimeout: 1800,
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    const arg = createNamespacedCustomObject.mock.calls[0][0];
    expect(arg.namespace).toBe("project-a");
    expect(arg.plural).toBe("devenvironments");
    expect(arg.body).toMatchObject({
      apiVersion: "ai.cubestack.io/v1alpha1",
      kind: "DevEnvironment",
      metadata: { name: "jupyter-recsys", namespace: "project-a" },
      spec: {
        type: "jupyter",
        image: "harbor.isuanova.com/suanova/cuda-pytorch:latest",
        running: true,
        resources: { gpu: { vendor: "nvidia", count: 4 }, cpu: "64", memory: "256Gi" },
        // Derived from the image, never sent by the client: the self-authored
        // family runs as account ubuntu (uid/gid 1000, the platform default).
        runtime: { user: "ubuntu" },
        storage: { size: "300Gi" },
        lifecycle: { idleTimeout: 1800 },
      },
    });
  });

  it("pins the environment to the model it names, and leaves the model open otherwise", async () => {
    // The model is written in the vendor's own spelling — the value its device
    // plugin puts on the node label, which is what the operator matches it
    // against. Nothing here translates or normalises it.
    expect(await postedSpec({ accelerator: "nvidia", gpuCount: 2, gpuModel: "H200" })).toMatchObject({
      resources: { gpu: { vendor: "nvidia", count: 2, model: "H200" } },
    });

    // "Any" is the absence of the field, not an empty string: the CRD rejects a
    // zero-length model at MinLength 1, and an unpinned environment is free to
    // land on any node offering the vendor's card.
    const open = await postedSpec({ accelerator: "metax", gpuCount: 1 });
    expect(open.resources).toMatchObject({ gpu: { vendor: "metax", count: 1 } });
    expect((open.resources as { gpu: Record<string, unknown> }).gpu).not.toHaveProperty("model");

    // T-Head is accepted end to end, and its model is likewise written in the
    // spelling its plugin puts on the board-type label.
    expect(await postedSpec({ accelerator: "thead", gpuCount: 2, gpuModel: "ZW-M890P" })).toMatchObject({
      resources: { gpu: { vendor: "thead", count: 2, model: "ZW-M890P" } },
    });

    // AMD is accepted end to end, and its model is likewise written in the
    // spelling its plugin puts on the product-name label.
    expect(await postedSpec({ accelerator: "amd", gpuCount: 4, gpuModel: "AMD_Instinct_MI300X_OAM" })).toMatchObject({
      resources: { gpu: { vendor: "amd", count: 4, model: "AMD_Instinct_MI300X_OAM" } },
    });
  });

  it("ignores a model sent with no accelerator", async () => {
    // Like the count, the model is read only when one is wanted: "none" omits
    // the whole block, so there is nothing left for a model to describe — and a
    // request that describes nothing must not be refused for it.
    const spec = await postedSpec({ accelerator: "none", gpuModel: "H200" });
    expect("gpu" in (spec.resources as Record<string, unknown>)).toBe(false);
  });

  it("refuses a model that is not a name any node could carry", async () => {
    // The shape is the CRD's own (operator/api/v1alpha1/devenvironment_types.go):
    // a malformed model is refused because no cluster could ever satisfy one,
    // whereas a well-formed model this cluster does not have is a different
    // matter — the spec is applied as written and the environment stays Pending.
    expect(await rejectedPost({ accelerator: "nvidia", gpuModel: "H 200" })).toBe("gpuModelInvalid");
    expect(await rejectedPost({ accelerator: "nvidia", gpuModel: "-H200" })).toBe("gpuModelInvalid");
    expect(await rejectedPost({ accelerator: "nvidia", gpuModel: "a".repeat(64) })).toBe("gpuModelInvalid");

    // Which models exist is the cluster's business, not this route's.
    expect(await postedSpec({ accelerator: "metax", gpuModel: "MXC550" })).toMatchObject({
      resources: { gpu: { model: "MXC550" } },
    });
  });

  it("omits spec.resources.gpu entirely when no accelerator is requested", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "cpu-env",
          namespace: "project-a",
          type: "ssh",
          image: "harbor.isuanova.com/suanova/ssh-ubuntu22.04:latest",
          accelerator: "none",
          // Ignored: the CRD has no zero count, so a stray count must not
          // become a request for cards.
          gpuCount: 8,
          cpu: "16",
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    const spec = createNamespacedCustomObject.mock.calls[0][0].body.spec;
    // Absence is the only spelling of "no accelerator", and it is what keeps
    // the image out of the controller's brand gate.
    expect("gpu" in spec.resources).toBe(false);
  });

  it("falls back to the image's published identity when the client states none", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();

    await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "cpu-env", namespace: "project-a", type: "jupyter", image: "harbor.isuanova.com/suanova/cpu-pytorch:latest" }),
      }),
      undefined,
    );
    // Every shipped image runs as account ubuntu with the platform's default
    // 1000:1000, so only the account is stated.
    expect(createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime).toEqual({
      user: "ubuntu",
    });

    createNamespacedCustomObject.mockClear();
    await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "cuda-env", namespace: "project-a", type: "ssh", image: "harbor.isuanova.com/suanova/cuda-pytorch:latest" }),
      }),
      undefined,
    );
    // 1000:1000 already is the platform default, so nothing overrides it.
    expect(createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime).toEqual({
      user: "ubuntu",
    });
  });

  it("leaves spec.runtime unset for an unpublished image with no stated identity", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "byo-env", namespace: "project-a", type: "ssh", image: "harbor.local/ai-images/custom:1.0" }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    // Nothing states the identity: the platform does not publish this image and
    // the client did not describe it, so the CRD's defaults stay in force.
    expect("runtime" in createNamespacedCustomObject.mock.calls[0][0].body.spec).toBe(false);
  });

  it("lets the client override the account and uid/gid the image would imply", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "alice-env",
          namespace: "project-a",
          type: "jupyter",
          image: "harbor.isuanova.com/suanova/cpu-pytorch:latest",
          runtimeUser: "alice",
          runAsUser: 1500,
          runAsGroup: 1500,
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    // The account/uid pairing belongs to the image, not to the platform, and the
    // operator cannot look inside the image to check it (decision.md) — so what
    // the client states wins over what the catalog would have said.
    expect(createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime).toEqual({
      user: "alice",
      securityContext: { runAsUser: 1500, runAsGroup: 1500 },
    });
  });

  it("keeps the catalog's account when the client overrides only the uid", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "cuda-env",
          namespace: "project-a",
          type: "jupyter",
          image: "harbor.isuanova.com/suanova/cuda-pytorch:latest",
          runAsUser: 1500,
        }),
      }),
      undefined,
    );
    // The shipped images run 1000:1000, so a uid on its own states no group —
    // inventing one would move the workspace to a group the image does not use.
    expect(createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime).toEqual({
      user: "ubuntu",
      securityContext: { runAsUser: 1500 },
    });
  });

  it("treats runAsUser 0 as the root request: gid 0 and no account", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "root-env",
          namespace: "project-a",
          type: "ssh",
          image: "harbor.isuanova.com/suanova/ssh-ubuntu22.04:latest",
          runAsUser: 0,
          runAsGroup: 0,
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    const runtime = createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime;
    expect(runtime.securityContext).toEqual({ runAsUser: 0, runAsGroup: 0 });
    // The controller serves "root" itself and reports spec.runtime.user as
    // overridden, so sending one would only describe a field it ignores.
    expect("user" in runtime).toBe(false);
  });

  it("writes spec.runtime.sudo when the account is granted passwordless sudo", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "sudo-env",
          namespace: "project-a",
          type: "ssh",
          image: "harbor.isuanova.com/suanova/ssh-ubuntu22.04:latest",
          runtimeUser: "ubuntu",
          runAsUser: 1000,
          runAsGroup: 1000,
          sudo: true,
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    expect(createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime).toEqual({
      user: "ubuntu",
      securityContext: { runAsUser: 1000, runAsGroup: 1000 },
      sudo: true,
    });
  });

  it("drops sudo for a root environment, which already has the privilege", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "root-sudo-env",
          namespace: "project-a",
          type: "ssh",
          image: "harbor.isuanova.com/suanova/ssh-ubuntu22.04:latest",
          runAsUser: 0,
          runAsGroup: 0,
          sudo: true,
        }),
      }),
      undefined,
    );
    const runtime = createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime;
    expect(runtime.securityContext).toEqual({ runAsUser: 0, runAsGroup: 0 });
    expect("sudo" in runtime).toBe(false);
  });

  it("rejects an account the CRD's schema would refuse", async () => {
    const { POST } = await importRoute();
    for (const runtimeUser of ["Alice", "has space", "9lives", "a".repeat(33)]) {
      const res = await POST(
        await authedRequest({
          method: "POST",
          body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "jupyter", image: "img", runtimeUser }),
        }),
        undefined,
      );
      // Field-level 400 here rather than the API server's opaque 422 on the CR.
      expect(res.status).toBe(400);
      expect(createNamespacedCustomObject).not.toHaveBeenCalled();
    }
  });

  it("rejects a uid or gid that is not a non-negative integer", async () => {
    const { POST } = await importRoute();
    for (const ids of [{ runAsUser: -1 }, { runAsGroup: 1.5 }, { runAsUser: 2147483648 }, { runAsUser: 1e30 }]) {
      const res = await POST(
        await authedRequest({
          method: "POST",
          body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "jupyter", image: "img", ...ids }),
        }),
        undefined,
      );
      expect(res.status).toBe(400);
      expect(createNamespacedCustomObject).not.toHaveBeenCalled();
    }
  });

  it("rejects the account root without the uid 0 that actually asks for root", async () => {
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "jupyter", image: "img", runtimeUser: "root", runAsUser: 1000 }),
      }),
      undefined,
    );
    // A "root" account at uid 1000 is an image whose sshd serves root but whose
    // process is not root — almost always a mistake, and never what it reads as.
    expect(res.status).toBe(400);
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
  });

  // ── step 3's storage / runtime / network sections ──────────────────────────

  /** The spec the last successful POST wrote, for the step-3 cases below. */
  async function postedSpec(extra: Record<string, unknown>): Promise<Record<string, unknown>> {
    clearMocks();
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "ssh", image: "harbor.local/ai-images/custom:1.0", storageGi: 100, ...extra }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    return createNamespacedCustomObject.mock.calls[0][0].body.spec;
  }

  /** A request the route must refuse, asserting nothing reached the cluster. */
  /** The code a rejected create answers with, plus the values its sentence needs. */
  async function rejectedPost(extra: Record<string, unknown>): Promise<string> {
    clearMocks();
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "ssh", image: "img", storageGi: 100, ...extra }),
      }),
      undefined,
    );
    expect(res.status).toBe(400);
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
    // The route carries no prose: the console renders `dev.err.<code>` from its
    // own dictionaries, in the user's language.
    return (await res.json()).error;
  }

  it("states storage.mountPath only when it is given one", async () => {
    // Left empty the field is absent, not "/workspace": the controller derives
    // the path (and HOME) from the runtime identity, and a jupyter image's
    // workspace is /home/jovyan.
    const derived = await postedSpec({});
    expect(derived.storage).toEqual({ size: "100Gi" });

    const pinned = await postedSpec({ mountPath: "/data" });
    expect(pinned.storage).toEqual({ size: "100Gi", mountPath: "/data" });
  });

  it("states storage.pvcRetention only when the workspace is to outlive the environment", async () => {
    // "delete" is what the CRD applies to an absent field, so writing it would
    // put the platform's default in the user's mouth; the body names only the
    // decision that changes the outcome.
    const retained = await postedSpec({ pvcRetention: "retain" });
    expect(retained.storage).toEqual({ size: "100Gi", pvcRetention: "retain" });

    const explicitlyDefault = await postedSpec({ pvcRetention: "delete" });
    expect(explicitlyDefault.storage).toEqual({ size: "100Gi" });

    const silent = await postedSpec({});
    expect(silent.storage).toEqual({ size: "100Gi" });
  });

  it("rejects a pvcRetention outside the CRD's enum, or with no claim behind it", async () => {
    expect(await rejectedPost({ pvcRetention: "keep" })).toContain("pvcRetention");
    // spec.storage.pvcRetention lives inside spec.storage, so a policy with no
    // size beside it decides nothing — the API server would prune the block.
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "ssh", image: "img", pvcRetention: "retain" }),
      }),
      undefined,
    );
    expect(res.status).toBe(400);
    expect(createNamespacedCustomObject).not.toHaveBeenCalled();
    expect((await res.json()).error).toContain("pvcRetention");
  });

  it("rejects a workspace path that is not absolute, or that has no claim behind it", async () => {
    expect(await rejectedPost({ mountPath: "data" })).toBe("mountPathInvalid");
    expect(await rejectedPost({ mountPath: "/" })).toBe("mountPathInvalid");
    // spec.storage.mountPath lives inside spec.storage, so a path with no size
    // describes a mount nothing honours — the API server would prune it silently.
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({ name: "ok-name", namespace: "project-a", type: "ssh", image: "img", mountPath: "/data" }),
      }),
      undefined,
    );
    expect(res.status).toBe(400);
  });

  it("derives spec.volumes[].name from the PVC, uniquely", async () => {
    const spec = await postedSpec({
      volumes: [
        { pvcName: "Data_Cache", mountPath: "/data" },
        { pvcName: "data-cache", mountPath: "/cache" },
        { pvcName: "models", mountPath: "/models" },
      ],
    });
    // The name is the pod's own identifier, so it is slugged to a DNS-1123
    // label and de-duplicated rather than asked for — mounting the same PVC
    // twice under two paths is a legitimate request.
    expect(spec.volumes).toEqual([
      { name: "data-cache", pvcName: "Data_Cache", mountPath: "/data" },
      { name: "data-cache-2", pvcName: "data-cache", mountPath: "/cache" },
      { name: "models", pvcName: "models", mountPath: "/models" },
    ]);
  });

  it("rejects volume rows that are half-filled, relative, or at a taken path", async () => {
    expect(await rejectedPost({ volumes: [{ pvcName: "data-cache" }] })).toBe("volumeIncomplete");
    expect(await rejectedPost({ volumes: [{ pvcName: "data-cache", mountPath: "data" }] })).toBe("volumePathInvalid");
    expect(
      await rejectedPost({
        volumes: [
          { pvcName: "a", mountPath: "/data" },
          { pvcName: "b", mountPath: "/data" },
        ],
      }),
    ).toBe("volumePathDuplicate");
    // The workspace is a mount in the same pod, so its path is taken too.
    expect(await rejectedPost({ mountPath: "/data", volumes: [{ pvcName: "a", mountPath: "/data" }] })).toBe("volumePathDuplicate");
  });

  it("drops a volume row the user never filled", async () => {
    const spec = await postedSpec({ volumes: [{ pvcName: "", mountPath: "" }] });
    expect("volumes" in spec).toBe(false);
  });

  it("adds spec.runtime.env / .command / .args alongside the identity the image implies", async () => {
    createNamespacedCustomObject.mockResolvedValue({});
    listClusterCustomObject.mockResolvedValue({ items: [] });
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "ok-name",
          namespace: "project-a",
          type: "jupyter",
          image: "harbor.isuanova.com/suanova/cpu-pytorch:latest",
          env: [{ name: "HF_HOME", value: "/data/hf" }],
          command: 'python -m "my app"',
          args: '--port 8080 --name "a b"',
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    // Stating an environment variable does not unstate an identity: the two
    // are leaves of one spec.runtime, and the catalog still backs the account.
    // command and args are split by the same rule but land on different keys —
    // they override the image's ENTRYPOINT and its CMD respectively.
    expect(createNamespacedCustomObject.mock.calls[0][0].body.spec.runtime).toEqual({
      user: "ubuntu",
      env: [{ name: "HF_HOME", value: "/data/hf" }],
      command: ["python", "-m", "my app"],
      args: ["--port", "8080", "--name", "a b"],
    });
  });

  it("rejects env names the API server would, and a relative HOME", async () => {
    expect(await rejectedPost({ env: [{ name: "1BAD", value: "x" }] })).toBe("envNameInvalid");
    expect(await rejectedPost({ env: [{ name: "has space", value: "x" }] })).toBe("envNameInvalid");
    expect(await rejectedPost({ env: [{ value: "orphan" }] })).toBe("envNameRequired");
    expect(
      await rejectedPost({
        env: [
          { name: "A", value: "1" },
          { name: "A", value: "2" },
        ],
      }),
    ).toBe("envNameDuplicate");
    // HOME decides where the workspace mounts, so a relative one points the
    // container's home at a directory that cannot exist.
    expect(await rejectedPost({ env: [{ name: "HOME", value: "rel" }] })).toBe("envHomeNotAbsolute");
  });

  it("rejects an unbalanced quote in the arguments rather than guessing", async () => {
    expect(await rejectedPost({ args: '--name "a b' })).toBe("argsUnbalanced");
  });

  it("rejects an unbalanced quote in the command, naming that field", async () => {
    // Shares splitArgs with the arguments, but not its error message: one
    // shared wording would point the user at the box that is actually fine.
    expect(await rejectedPost({ command: 'python -c "print(1)' })).toBe("commandUnbalanced");
  });

  it("omits args, command and env when they state nothing", async () => {
    const spec = await postedSpec({ env: [{ name: "", value: "" }], args: "   ", command: "   " });
    expect("runtime" in spec).toBe(false);
  });

  it("defaults a port's type to http and lets http share a number", async () => {
    const spec = await postedSpec({
      ports: [
        { name: "api", containerPort: 8080 },
        { name: "admin", containerPort: 8080, type: "http" },
      ],
    });
    // The CRD's own default; http is published as a Gateway sub path, so
    // nothing stops two names sharing one container port.
    expect(spec.ports).toEqual([
      { name: "api", type: "http", containerPort: 8080 },
      { name: "admin", type: "http", containerPort: 8080 },
    ]);
  });

  it("rejects ports the CRD or the publisher would refuse", async () => {
    expect(await rejectedPost({ ports: [{ containerPort: 8080 }] })).toBe("portNameRequired");
    expect(await rejectedPost({ ports: [{ name: "api", containerPort: 0 }] })).toBe("portNumberInvalid");
    expect(await rejectedPost({ ports: [{ name: "api", containerPort: 65536 }] })).toBe("portNumberInvalid");
    expect(await rejectedPost({ ports: [{ name: "api", containerPort: 1.5 }] })).toBe("portNumberInvalid");
    expect(await rejectedPost({ ports: [{ name: "api", containerPort: 80, type: "sctp" }] })).toBe("portTypeInvalid");
    expect(
      await rejectedPost({
        ports: [
          { name: "api", containerPort: 8080, type: "tcp" },
          { name: "api", containerPort: 9090, type: "tcp" },
        ],
      }),
    ).toBe("portNameDuplicate");
    // tcp and udp are published over one L4 pool, where a number is held by a
    // single protocol — the CRD states this in prose, not in its schema.
    expect(
      await rejectedPost({
        ports: [
          { name: "api", containerPort: 9000, type: "tcp" },
          { name: "metrics", containerPort: 9000, type: "udp" },
        ],
      }),
    ).toBe("portInUse");
  });

  it("drops a port row the user never filled", async () => {
    // The type always holds a value, so an untouched row must be recognised by
    // its name and number alone.
    const spec = await postedSpec({ ports: [{ type: "tcp" }] });
    expect("ports" in spec).toBe(false);
  });

  it("states spec.network only for the half that was asked for, defaulting the fabric to roce", async () => {
    const withRdma = await postedSpec({ rdmaEnabled: true });
    // The RDMA leaf is written only when rdmaEnabled; the fabric defaults to
    // roce, the CRD's default, so a client that only flips the switch still
    // states a valid fabric. Nothing is said about egress either way.
    expect(withRdma.network).toEqual({ rdmaEnabled: true, rdmaType: "roce" });

    const explicit = await postedSpec({ rdmaEnabled: true, rdmaType: "infiniband" });
    expect(explicit.network).toEqual({ rdmaEnabled: true, rdmaType: "infiniband" });

    // Off: the block is absent, not a false flag the operator would have to read.
    const off = await postedSpec({});
    expect("network" in off).toBe(false);
  });

  it("rejects an rdmaType outside the CRD's enum", async () => {
    expect(await rejectedPost({ rdmaEnabled: true, rdmaType: "ethernet" })).toContain("rdmaType");
  });

  it("opens egress on its own, without stating an RDMA flag the user never set", async () => {
    const egress = await postedSpec({ egressUnrestricted: true });
    expect(egress.network).toEqual({ egress: { unrestricted: true } });

    // Both halves, each written as its own leaf rather than one implying the other.
    const both = await postedSpec({ rdmaEnabled: true, egressUnrestricted: true });
    expect(both.network).toEqual({ rdmaEnabled: true, rdmaType: "roce", egress: { unrestricted: true } });

    // Restricted is what the CRD applies to an absent field, so the wizard
    // saying so changes nothing — and writing it would state a policy the user
    // never chose. Absence stays the one spelling of it.
    const restricted = await postedSpec({ egressUnrestricted: false });
    expect("network" in restricted).toBe(false);
  });

  it("pins the pod to the node it names, and to nothing otherwise", async () => {
    const pinned = await postedSpec({ nodeName: "worker-01" });
    // The caller names a node, not a label: the route writes the pin the kubelet
    // already sets for it, so a request cannot select a label no node carries.
    expect(pinned.nodeSelector).toEqual({ "kubernetes.io/hostname": "worker-01" });

    // "Any" is the absence of the field, not an empty selector: a selector with
    // no entries matches nothing, and an environment carrying one would never
    // schedule at all.
    const any = await postedSpec({});
    expect("nodeSelector" in any).toBe(false);
    const blank = await postedSpec({ nodeName: "  " });
    expect("nodeSelector" in blank).toBe(false);
  });

  it("rejects a node name no label value could hold", async () => {
    // The CRD validates neither key nor value, so a name the API server refuses
    // at pod creation would be written, applied, and only then refused — leaving
    // the environment with no condition that names the label.
    expect(await rejectedPost({ nodeName: "Worker_01" })).toBe("nodeNameInvalid");
    expect(await rejectedPost({ nodeName: "a".repeat(64) })).toBe("nodeNameInvalid");
    // The shape of a real node name still passes.
    expect((await postedSpec({ nodeName: "worker-01.example.com" })).nodeSelector).toEqual({
      "kubernetes.io/hostname": "worker-01.example.com",
    });
  });

  it("states spec.ssh only when SSH is on, writing pasted keys to an owned Secret", async () => {
    const withSsh = await postedSpec({ sshEnabled: true });
    // The block is written only when sshEnabled; with no keys pasted the
    // operator mints a keypair for the environment, so no Secret is written.
    expect(withSsh.ssh).toEqual({ enabled: true });
    expect(createNamespacedSecret).not.toHaveBeenCalled();

    const keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAliceKey alice@laptop", "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQBobKey bob@work"];
    const withKeys = await postedSpec({ sshEnabled: true, sshKeys: keys.join("\n") });
    expect(withKeys.ssh).toEqual({
      enabled: true,
      authorizedKeysSecret: { name: "ok-name-ssh-user-keys", key: "authorized_keys" },
    });
    // The keys land in the per-environment Secret the CR points at: the name is
    // derived from the CR's, the data key is the one the operator mounts.
    expect(createNamespacedSecret).toHaveBeenCalledTimes(1);
    expect(createNamespacedSecret.mock.calls[0][0].namespace).toBe("project-a");
    const secret = createNamespacedSecret.mock.calls[0][0].body;
    expect(secret.metadata.name).toBe("ok-name-ssh-user-keys");
    expect(secret.data.authorized_keys).toBe(Buffer.from(keys.join("\n") + "\n").toString("base64"));
    // A create answer without a uid (this helper's fixture) still writes a
    // working Secret: the owner reference is simply left unsaid.
    expect(secret.metadata.ownerReferences).toBeUndefined();

    // Off: the block is absent, not a false flag the operator would have to read.
    const off = await postedSpec({});
    expect("ssh" in off).toBe(false);
  });

  it("owns the keys Secret by the environment when the create answer carries a uid", async () => {
    clearMocks();
    createNamespacedCustomObject.mockResolvedValue({ metadata: { uid: "uid-123" } });
    listClusterCustomObject.mockResolvedValue({ items: [] });
    createNamespacedSecret.mockResolvedValue({});
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "ok-name",
          namespace: "project-a",
          type: "ssh",
          image: "img",
          storageGi: 100,
          sshEnabled: true,
          sshKeys: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAliceKey alice@laptop",
        }),
      }),
      undefined,
    );
    expect(res.status).toBe(201);
    // Owned by the CR, so deleting the environment collects the keys with it.
    expect(createNamespacedSecret.mock.calls[0][0].body.metadata.ownerReferences).toEqual([
      { apiVersion: "ai.cubestack.io/v1alpha1", kind: "DevEnvironment", name: "ok-name", uid: "uid-123", controller: true },
    ]);
  });

  it("deletes the environment when its keys Secret cannot be written", async () => {
    clearMocks();
    createNamespacedCustomObject.mockResolvedValue({ metadata: { uid: "uid-123" } });
    listClusterCustomObject.mockResolvedValue({ items: [] });
    createNamespacedSecret.mockRejectedValue(new Error("boom"));
    const { POST } = await importRoute();
    const res = await POST(
      await authedRequest({
        method: "POST",
        body: JSON.stringify({
          name: "ok-name",
          namespace: "project-a",
          type: "ssh",
          image: "img",
          storageGi: 100,
          sshEnabled: true,
          sshKeys: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAliceKey alice@laptop",
        }),
      }),
      undefined,
    );
    // A left-behind environment would requeue forever on a Secret that never
    // appears, so the CR is unwound and the failure reported.
    expect(res.status).toBe(500);
    expect(deleteNamespacedCustomObject).toHaveBeenCalledWith(
      expect.objectContaining({ namespace: "project-a", name: "ok-name" }),
    );
  });

  it("refuses pasted keys that are not OpenSSH public keys", async () => {
    expect(await rejectedPost({ sshEnabled: true, sshKeys: "not-a-key" })).toBe("sshKeyInvalid");
    // A private half pasted where a public half belongs: it is a secret and it
    // is not an authorized_keys line.
    expect(await rejectedPost({ sshEnabled: true, sshKeys: "-----BEGIN OPENSSH PRIVATE KEY-----" })).toBe("sshKeyInvalid");
    expect(await rejectedPost({ sshEnabled: true, sshKeys: "ssh-ed25519 short" })).toBe("sshKeyInvalid");
  });

  it("refuses a wall of pasted keys and a name too long for its key Secret", async () => {
    expect(await rejectedPost({ sshEnabled: true, sshKeys: Array.from({ length: 51 }, (_, i) => `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAliceKey ${i}`).join("\n") })).toBe(
      "sshKeysTooMany",
    );
    // The Secret's name is the CR's name plus -ssh-user-keys, and a DNS label
    // holds 63: a 50-character name is valid on its own, but not beside the
    // suffix.
    expect(await rejectedPost({ name: "a".repeat(50), sshEnabled: true, sshKeys: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAliceKey alice" })).toBe("nameTooLong");
  });
});

describe("PATCH /api/devenvironments", () => {
  beforeEach(() => {
    vi.resetModules();
    clearMocks();
    stubCluster();
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("toggles spec.running via a JSON-Patch array", async () => {
    patchNamespacedCustomObject.mockResolvedValue({});
    const { PATCH } = await importRoute();
    const res = await PATCH(
      await authedRequest({ method: "PATCH", body: JSON.stringify({ namespace: "project-a", name: "jupyter-nlp-ln", running: false }) }),
      undefined,
    );
    expect(res.status).toBe(200);
    const arg = patchNamespacedCustomObject.mock.calls[0][0];
    // JSON-Patch array: the client pins application/json-patch+json, so an
    // object body would be rejected with a 400 decode error. `add` replaces
    // the value when present and creates it when absent.
    expect(arg.body).toEqual([{ op: "add", path: "/spec/running", value: false }]);
    expect(arg.fieldManager).toBe("cubestack-web");
    // Stopping has no mark to clear, so the read guard is not triggered.
    expect(getNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("patches an existing resource that omits spec.running (add creates the field)", async () => {
    // The clustered fixture includes an env (ssh-dataset-prep) whose spec has
    // no `running` key; JSON-Patch `add` on the existing spec object creates
    // the member, so the same body works for resources that predate the field.
    patchNamespacedCustomObject.mockResolvedValue({});
    // ssh-dataset-prep is not auto-stopped, so the mark is absent and the start
    // sends only the running add — the same request as before the mark existed.
    getNamespacedCustomObject.mockResolvedValue({ metadata: { annotations: {} } });
    const { PATCH } = await importRoute();
    const res = await PATCH(
      await authedRequest({ method: "PATCH", body: JSON.stringify({ namespace: "project-a", name: "ssh-dataset-prep", running: true }) }),
      undefined,
    );
    expect(res.status).toBe(200);
    const arg = patchNamespacedCustomObject.mock.calls[0][0];
    expect(arg.name).toBe("ssh-dataset-prep");
    expect(arg.body).toEqual([{ op: "add", path: "/spec/running", value: true }]);
  });

  it("clears the auto-stopped mark when starting an auto-stopped environment", async () => {
    // Starting an auto-stopped environment requires clearing the mark, which is
    // the whole of the stopped state. The mark is removed in the same request as
    // the running add, so the controller wakes and the environment starts.
    patchNamespacedCustomObject.mockResolvedValue({});
    getNamespacedCustomObject.mockResolvedValue({
      metadata: {
        annotations: {
          "ai.cubestack.io/auto-stopped": "true",
          "ai.cubestack.io/auto-stopped-at": "2026-09-01T06:12:00Z",
        },
      },
    });
    const { PATCH } = await importRoute();
    const res = await PATCH(
      await authedRequest({ method: "PATCH", body: JSON.stringify({ namespace: "project-a", name: "jupyter-nlp-ln", running: true }) }),
      undefined,
    );
    expect(res.status).toBe(200);
    const arg = patchNamespacedCustomObject.mock.calls[0][0];
    expect(arg.name).toBe("jupyter-nlp-ln");
    // The mark is removed in the same request as the running add; the
    // auto-stopped-at record is left untouched (it is the controller's own
    // record of when it stopped the environment, and a floor under the idle clock).
    expect(arg.body).toEqual([
      { op: "add", path: "/spec/running", value: true },
      { op: "remove", path: "/metadata/annotations/ai.cubestack.io~1auto-stopped" },
    ]);
  });

  it("rejects a missing running boolean", async () => {
    patchNamespacedCustomObject.mockResolvedValue({});
    const { PATCH } = await importRoute();
    const res = await PATCH(await authedRequest({ method: "PATCH", body: JSON.stringify({ namespace: "project-a", name: "x" }) }), undefined);
    expect(res.status).toBe(400);
    expect(patchNamespacedCustomObject).not.toHaveBeenCalled();
  });
});

describe("DELETE /api/devenvironments", () => {
  beforeEach(() => {
    vi.resetModules();
    clearMocks();
    stubCluster();
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("deletes the named environment", async () => {
    deleteNamespacedCustomObject.mockResolvedValue({});
    const { DELETE } = await importRoute();
    const res = await DELETE(await authedRequest({ method: "DELETE", body: JSON.stringify({ namespace: "project-a", name: "ssh-dataset-prep" }) }), undefined);
    expect(res.status).toBe(200);
    const arg = deleteNamespacedCustomObject.mock.calls[0][0];
    expect(arg).toMatchObject({ namespace: "project-a", name: "ssh-dataset-prep", plural: "devenvironments" });
  });

  it("rejects a missing name", async () => {
    deleteNamespacedCustomObject.mockResolvedValue({});
    const { DELETE } = await importRoute();
    const res = await DELETE(await authedRequest({ method: "DELETE", body: JSON.stringify({ namespace: "project-a" }) }), undefined);
    expect(res.status).toBe(400);
    expect(deleteNamespacedCustomObject).not.toHaveBeenCalled();
  });

  it("answers with codes the console has a sentence for", async () => {
    // The dictionary is keyed by code and the route's codes are strings, so
    // nothing below TypeScript ties the two together: a code added here without
    // its `dev.err.<code>` entry would reach the user as the bare code. This
    // scan is that tie.
    const source = await readFile(new URL("./route.ts", import.meta.url), "utf8");
    const codes = [...source.matchAll(/(?:ValidationError\(|(?:error|code):\s*)"(\w+)"/g)].map((m) => m[1]);
    expect(codes.length).toBeGreaterThan(25);
    for (const code of new Set(codes)) {
      expect(dictionaries["zh-CN"], `dev.err.${code}`).toHaveProperty(`dev.err.${code}`);
    }
  });

});