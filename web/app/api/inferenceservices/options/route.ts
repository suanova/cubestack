import type { V1Node } from "@kubernetes/client-node";

import { getCoreClient, getCustomObjectsClient } from "@/lib/kubernetes";
import { withAuth } from "@/lib/auth/guard";
import { defaultNamespaceOf, offeredNamespaces } from "@/lib/namespaces";

// @kubernetes/client-node needs Node APIs (TLS, fs), not the Edge runtime.
export const runtime = "nodejs";

// This handler talks to the live cluster, so it must not be prerendered.
export const dynamic = "force-dynamic";

const GROUP = "ai.cubestack.io";
const VERSION = "v1alpha1";

/**
 * The GPU product label each vendor's device plugin writes. The operator pins
 * the same label when it enforces a role's GPU type (design §3.2,
 * operator/internal/renderer/render.go), so a node matches a selected model
 * exactly when this label carries it. A divergence would offer a node the
 * operator can never schedule onto.
 */
const GPU_MODEL_LABELS: Record<string, string> = {
  metax: "metax-tech.com/gpu.product",
  nvidia: "nvidia.com/gpu.product",
  thead: "board-type",
  amd: "amd.com/gpu.product-name",
};

/** The GPU extended resource each vendor's device plugin advertises. */
const GPU_RESOURCE_NAMES: Record<string, string> = {
  metax: "metax-tech.com/gpu",
  nvidia: "nvidia.com/gpu",
  thead: "alibabacloud.com/ppu",
  amd: "amd.com/gpu",
};

/**
 * The RDMA shared-device resource per fabric. These are the operator's
 * defaults (--rdma-ib-resource / --rdma-roce-resource); the portal cannot read
 * another process's flags, so a site that renames them keeps the wizard's
 * free-text input instead of the fabric picker.
 */
const RDMA_RESOURCE_NAMES = {
  roce: "rdma/roce_shared_devices",
  infiniband: "rdma/ib_shared_devices",
} as const;

const KNOWN_RDMA_RESOURCES: ReadonlySet<string> = new Set(Object.values(RDMA_RESOURCE_NAMES));
const KNOWN_GPU_RESOURCES: ReadonlySet<string> = new Set(Object.values(GPU_RESOURCE_NAMES));

/**
 * Whether a node's allocatable resource is an extended resource the wizard
 * does not recognize as a GPU or a default RDMA fabric. A site that renames
 * --rdma-ib-resource / --rdma-roce-resource (e.g. `example.com/ib`) still
 * advertises an extended resource; there is no naming rule to tell it apart
 * from another device, so the wizard keeps its manual input to avoid hiding
 * RDMA behind a disabled field.
 */
function isUnrecognizedExtendedResource(name: string): boolean {
  if (!name.includes("/")) return false;
  return !KNOWN_RDMA_RESOURCES.has(name) && !KNOWN_GPU_RESOURCES.has(name);
}

/** A node's allocatable count for one resource; 0 when it does not offer it. */
function allocatableCount(node: V1Node, resource: string): number {
  const raw = node.status?.allocatable?.[resource];
  const n = raw === undefined ? NaN : Number(raw);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

/** One node the wizard may pin a service to. */
export interface NodeOption {
  name: string;
  /**
   * The GPU model each vendor advertises on this node, keyed by vendor. The
   * wizard filters the picker by the model selected for the role, so a pin to
   * a node labelled with another model — a Pod that can only stay Pending —
   * is not offered. A vendor whose label the node does not carry is absent.
   */
  gpuModels: Record<string, string>;
  /**
   * What a Pod could still request on this node, which the wizard turns into
   * an extendedResources count. GPU entries are keyed by vendor; an absent or
   * zero entry means the node does not advertise that resource.
   */
  allocatable: {
    gpu: Record<string, number>;
    rdma: {
      roce: number;
      infiniband: number;
      /**
       * Extended resources the node advertises that the portal does not
       * recognize as a GPU or a default RDMA fabric — a site that renamed the
       * operator's RDMA resource flags. The wizard cannot derive their
       * counts, so any entry here keeps the field's manual input.
       */
      other: string[];
    };
  };
}

/**
 * Catalog the create-wizard needs, read from the live cluster in one snapshot:
 * the namespaces you can deploy into, the runtimes (InferenceRuntimeProfile),
 * and the model versions (ModelVersion) you can serve. The profile projection
 * carries its declared overrides so the wizard can render the right inputs
 * (number with min/max, select from enum, default) and pre-flight compatibility.
 */
export interface CreateOptionsResponse {
  namespaces: Array<{ name: string }>;
  /**
   * The namespace the wizard opens on: the platform's configured one, else
   * `default`, else the first offered. Answered here rather than guessed by the
   * wizard — it used to prefer `project-a` by name and otherwise take whatever
   * sorted first, which is a platform namespace on a real install.
   */
  defaultNamespace: string | null;
  /**
   * The nodes the service may be pinned to, in name order, each carrying the
   * GPU model its vendor's product label advertises. Empty when the cluster
   * has nothing schedulable and when the best-effort node read fails; the
   * wizard then keeps its free-text node selector rather than pretending the
   * cluster offers no nodes.
   */
  nodes: NodeOption[];
  /**
   * The concrete GPU product types the schedulable nodes advertise, one entry
   * per (vendor, model) product label, sorted by model. The wizard offers these
   * as the per-role `spec.gpuTypes` values: the candidate list is an
   * environment fact, never a profile declaration or a catalog pattern.
   */
  gpuTypes: Array<{ vendor: string; model: string }>;
  /**
   * Whether the best-effort node read failed. An empty `gpuTypes` alone cannot
   * tell the wizard between "discovery was forbidden" and "the cluster has no
   * schedulable GPU nodes": only the former lets the user enter a concrete
   * model, because there is nothing for the wizard to discover from.
   */
  nodeDiscoveryFailed: boolean;
  profiles: Array<{
    name: string;
    engine: string | null;
    engineVersion: string | null;
    architectures: string[];
    quantizations: string[];
    /** Profile label inference.ai.cubestack.io/serving-mode: "pd-separation" | "standard" (or null when unlabeled). */
    servingMode: string | null;
    roles: Array<{
      name: string;
      // A role requests GPUs when its pod template sets gpuPerPod (design
      // §4.2); the value may be an override template, so it is int-or-string.
      gpu: boolean;
      gpuPerPod: number | string | null;
      // Profile pod-template env names, for the wizard's "will override a
      // profile variable" warning.
      envNames: string[];
    }>;
    overrides: Array<{
      name: string;
      type: "integer" | "string" | "stringList" | "boolean";
      min: number | null;
      max: number | null;
      enum: Array<number | string> | null;
      default: number | string | string[] | boolean | null;
      description: string | null;
    }>;
  }>;
  modelversions: Array<{
    name: string;
    model: string | null;
    version: string | null;
    architecture: string | null;
    quantization: string | null;
  }>;
}

interface ProfileOverride {
  name?: string;
  type?: "integer" | "string" | "stringList" | "boolean";
  min?: number;
  max?: number;
  enum?: Array<number | string>;
  default?: number | string | string[] | boolean;
  description?: string;
}
interface ProfileRole {
  name?: string;
  podTemplate?: { resources?: { gpuPerPod?: number | string }; env?: Array<{ name?: string }> };
}
interface ProfileSpec {
  engine?: { name?: string; version?: string };
  modelRequirements?: { architectures?: string[]; quantization?: string[] };
  overrides?: ProfileOverride[];
  roles?: ProfileRole[];
}
interface Profile {
  metadata?: { name?: string; labels?: Record<string, string> };
  spec?: ProfileSpec;
}

// Label declaring the profile's serving topology (see the deploy wizard):
// "pd-separation" (separate prefill/decode roles) or "standard" (single role).
const SERVING_MODE_LABEL = "inference.ai.cubestack.io/serving-mode";
interface ModelVersion {
  metadata?: { name?: string };
  spec?: {
    model?: string;
    version?: string;
    architecture?: string;
    quantization?: string;
  };
}

function num(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}

/**
 * Whether the scheduler could use the node, matching the dev-environment
 * wizard's own rule: a cordoned node or one with a hard taint is not somewhere
 * a service should be pinned to, and a node that is not Ready cannot run it.
 */
function schedulable(node: V1Node): boolean {
  if (node.spec?.unschedulable) return false;
  if ((node.spec?.taints ?? []).some((t) => t.effect === "NoSchedule" || t.effect === "NoExecute")) return false;
  return (node.status?.conditions ?? []).some((c) => c.type === "Ready" && c.status === "True");
}

/** The schedulable nodes with their advertised GPU models, in name order. */
function offeredNodes(nodes: V1Node[]): NodeOption[] {
  return nodes
    .filter(schedulable)
    .map((node) => {
      const labels = node.metadata?.labels ?? {};
      const gpuModels: Record<string, string> = {};
      for (const [vendor, label] of Object.entries(GPU_MODEL_LABELS)) {
        const model = labels[label];
        if (model) gpuModels[vendor] = model;
      }
      const gpu: Record<string, number> = {};
      for (const [vendor, resource] of Object.entries(GPU_RESOURCE_NAMES)) {
        const count = allocatableCount(node, resource);
        if (count > 0) gpu[vendor] = count;
      }
      return {
        name: node.metadata?.name ?? "",
        gpuModels,
        allocatable: {
          gpu,
          rdma: {
            roce: allocatableCount(node, RDMA_RESOURCE_NAMES.roce),
            infiniband: allocatableCount(node, RDMA_RESOURCE_NAMES.infiniband),
            other: Object.keys(node.status?.allocatable ?? {})
              .filter((name) => isUnrecognizedExtendedResource(name) && allocatableCount(node, name) > 0)
              .sort(),
          },
        },
      };
    })
    .filter((node) => node.name)
    .sort((a, b) => a.name.localeCompare(b.name));
}

/**
 * The distinct concrete GPU product types carried by the offered nodes, one
 * entry per (vendor, model). The wizard writes the model into
 * `spec.gpuTypes`; the vendor only labels the choice for the user.
 */
function offeredGpuTypes(nodes: NodeOption[]): Array<{ vendor: string; model: string }> {
  const seen = new Set<string>();
  const types: Array<{ vendor: string; model: string }> = [];
  for (const node of nodes) {
    for (const [vendor, model] of Object.entries(node.gpuModels)) {
      const key = `${vendor}\u0000${model}`;
      if (seen.has(key)) continue;
      seen.add(key);
      types.push({ vendor, model });
    }
  }
  return types.sort((a, b) => a.model.localeCompare(b.model) || a.vendor.localeCompare(b.vendor));
}

export const GET = withAuth(async () => {
  try {
    const core = getCoreClient();
    const co = getCustomObjectsClient();

    const [nsRes, profileRes, mvRes] = await Promise.all([
      core.listNamespace(),
      co.listClusterCustomObject({ group: GROUP, version: VERSION, plural: "inferenceruntimeprofiles" }),
      co.listClusterCustomObject({ group: GROUP, version: VERSION, plural: "modelversions" }),
    ]);

    // The node list only feeds the wizard's optional node picker, so it is
    // best-effort: a principal without `list nodes` can still create a service
    // that lets the scheduler choose.
    let nodes: V1Node[] = [];
    let nodeDiscoveryFailed = false;
    try {
      nodes = (await core.listNode()).items ?? [];
    } catch (err) {
      nodeDiscoveryFailed = true;
      // Logged rather than swallowed: an empty picker is otherwise
      // indistinguishable from a cluster with no schedulable nodes.
      console.warn("Failed to read the cluster's nodes:", err);
    }

    const profiles: Profile[] = profileRes.items ?? [];
    const modelversions: ModelVersion[] = mvRes.items ?? [];

    // Filtered by the rule shared with the dev-environment wizard: this wizard
    // used to offer every namespace in the cluster, the platform's own included.
    const names = offeredNamespaces(
      (nsRes.items ?? [])
        .map((ns) => ns.metadata?.name)
        .filter((n): n is string => Boolean(n)),
    );

    const nodeOptions = offeredNodes(nodes);
    const response: CreateOptionsResponse = {
      namespaces: names.map((name) => ({ name })),
      defaultNamespace: defaultNamespaceOf(names),
      nodes: nodeOptions,
      gpuTypes: offeredGpuTypes(nodeOptions),
      nodeDiscoveryFailed,
      profiles: profiles.map((p) => {
        const spec = p.spec ?? {};
        return {
          name: p.metadata?.name ?? "?",
          engine: spec.engine?.name ?? null,
          engineVersion: spec.engine?.version ?? null,
          architectures: spec.modelRequirements?.architectures ?? [],
          quantizations: spec.modelRequirements?.quantization ?? [],
          servingMode: p.metadata?.labels?.[SERVING_MODE_LABEL] ?? null,
          roles: (spec.roles ?? []).map((r) => {
            // Presence, not the rendered value, marks a GPU role (design
            // §4.2): the count may be an override template.
            const gpuPerPod = r.podTemplate?.resources?.gpuPerPod;
            return {
              name: r.name ?? "",
              gpu: gpuPerPod !== undefined,
              gpuPerPod: gpuPerPod ?? null,
              envNames: (r.podTemplate?.env ?? []).map((e) => e.name).filter((n): n is string => Boolean(n)),
            };
          }),
          overrides: (spec.overrides ?? []).map((o) => ({
            name: o.name ?? "",
            type: o.type ?? "integer",
            min: num(o.min),
            max: num(o.max),
            enum: o.enum ?? null,
            default:
              o.default !== undefined
                ? (o.default as number | string | string[] | boolean)
                : null,
            description: o.description ?? null,
          })),
        };
      }),
      modelversions: modelversions.map((mv) => ({
        name: mv.metadata?.name ?? "?",
        model: mv.spec?.model ?? null,
        version: mv.spec?.version ?? null,
        architecture: mv.spec?.architecture ?? null,
        quantization: mv.spec?.quantization ?? null,
      })),
    };

    return Response.json(response);
  } catch (err) {
    console.error("Failed to load inference-service create options:", err);
    return Response.json({ error: "Failed to load create options" }, { status: 500 });
  }
});