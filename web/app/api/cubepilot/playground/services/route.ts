// /api/cubepilot/playground/services — the models served by the AI Gateways,
// from their OpenAI-compatible GET /v1/models endpoints. The model list is
// the union of the public and private catalogs. The copy field uses the
// public address independently of the internal route used by the portal.

import { BlockList, isIP } from "node:net";

import { gatewayCatalog, resolveGatewayBase } from "@/lib/cubepilot/gateway";
import { logger } from "@/lib/log";
import { withAuth } from "@/lib/auth/guard";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

/** The body of an unreadable catalog. Deliberately a fixed phrase: the reason a
 *  catalog is missing (no gateway installed, name not resolvable, upstream down)
 *  is an internal detail the reader can neither act on nor be shown, and the
 *  page treats an empty catalog as "no platform models here" either way. The
 *  cause goes to the log. */
const NO_CATALOG = "model catalog unavailable";

// A copied address must work from the caller's machine. Private VIPs and
// NodePorts are valid on enterprise networks, but host/link-local URLs are not.
const localAddresses = new BlockList();
localAddresses.addAddress("0.0.0.0");
localAddresses.addSubnet("127.0.0.0", 8);
localAddresses.addSubnet("169.254.0.0", 16);
localAddresses.addAddress("::", "ipv6");
localAddresses.addAddress("::1", "ipv6");
localAddresses.addSubnet("fe80::", 10, "ipv6");

function displayEndpoint(): string | null {
  // A transport override can be private even when it looks like a public DNS name.
  const candidate = process.env.CUBESTACK_GATEWAY_PUBLIC_URL?.trim();
  if (!candidate || !URL.canParse(candidate)) return null;
  const url = new URL(candidate);
  // Only expose a public base URL. Credentials, query strings and fragments
  // can carry secrets even when the gateway itself is publicly reachable.
  // Even an empty trailing ? or # would swallow the path appended by ChatPane.
  if (url.username || url.password || /[?#]/.test(url.href)) return null;
  if (!["http:", "https:"].includes(url.protocol)) return null;
  const host = url.hostname.replace(/^\[|\]$|\.$/g, "");
  if (/\.svc(\.|$)/.test(host) || host === "localhost" || host.endsWith(".localhost")) return null;
  const family = isIP(host);
  if (family && localAddresses.check(host, family === 6 ? "ipv6" : "ipv4")) return null;
  return url.href.replace(/\/+$/, "");
}

export const GET = withAuth(async () => {
  const base = await resolveGatewayBase();
  if (!base) {
    logger("gateway").warn("model catalog unavailable: no gateway base resolved", {
      hint: "set CUBESTACK_GATEWAY_URL, or install the gateway in the configured namespace",
    });
    return Response.json({ models: [], endpoint: null, error: NO_CATALOG }, { status: 503 });
  }
  // Memoized and bounded by the gateway module: one wait per window instead of
  // one per read, and the failure is logged there with the URL it was aimed at.
  const models = await gatewayCatalog();
  if (!models) {
    return Response.json({ models: [], endpoint: null, error: NO_CATALOG }, { status: 502 });
  }
  return Response.json({ models, endpoint: displayEndpoint() });
});
