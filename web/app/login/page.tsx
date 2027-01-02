"use client";

// Login page, mirroring the interactive-design prototype's sign-in gate
// (.acct-gate): a full-viewport dark navy canvas — brand header, cluster
// illustration behind lead copy on the left, the real credential form, and a
// footer with the stage note and appearance control. Submits credentials to
// /api/auth/login and, on success, redirects to the `next` query param (the
// page the visitor originally asked for, preserved by the auth redirect) or
// / by default.

import { FormEvent, useEffect, useState, useSyncExternalStore } from "react";

import {
  DEFAULT_BRAND,
  ensureBrandingLoaded,
  getBrandingSnapshot,
  getServerBrandingSnapshot,
  subscribeBranding,
} from "@/components/shell/brandingStore";
import { Icon } from "@/components/ui/Icon";
import { apiFetch, withBasePath } from "@/lib/base-path";
import { useI18n } from "@/lib/i18n";
import { PLATFORM_THEME_STORAGE_KEY } from "@/lib/perses/theme-storage";

/** Safe same-origin path from the `next` query param, else "/". */
function readNextPath(): string {
  const raw = new URLSearchParams(window.location.search).get("next");
  if (!raw) return "/";
  // Resolve against the current origin and keep only same-origin paths. The
  // backslash check stops encoded cross-origin redirects such as
  // `next=/%5Cevil.example` (browsers treat `\` as `/` on navigation).
  if (raw.includes("\\")) return "/";
  let url: URL;
  try {
    url = new URL(raw, window.location.origin);
  } catch {
    return "/";
  }
  if (url.origin !== window.location.origin) return "/";
  return url.pathname + url.search + url.hash;
}

export default function LoginPage() {
  const { t } = useI18n();
  // The two fields are deliberately uncontrolled and the submit reads them off
  // the form (see onSubmit): the browser's autofill — the saved credential, a
  // password manager — writes into the input without ever firing React's
  // onChange, so a copy in state would call a box the user can see filled
  // "empty" and then write that emptiness back over it on the next render.
  const [fieldError, setFieldError] = useState<string | null>(null);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // A custom logo + wordmark replace the built-in brand here too; the login
  // page has no shell, so it subscribes to the same store directly. The GET is
  // public (see /api/settings/branding) because nobody is signed in yet.
  const { logo, title, subtitle } = useSyncExternalStore(
    subscribeBranding,
    getBrandingSnapshot,
    getServerBrandingSnapshot,
  );
  useEffect(() => {
    ensureBrandingLoaded();
  }, []);

  async function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (busy) return;
    setSubmitError(null);

    // Read what the fields actually hold — what the user typed, or what the
    // browser filled in for them — rather than a React copy that autofill
    // never told us about.
    const data = new FormData(e.currentTarget);
    const user = String(data.get("username") ?? "").trim();
    const pass = String(data.get("password") ?? "");
    if (!user) {
      setFieldError("auth.userRequired");
      return;
    }
    if (!pass) {
      setFieldError("auth.passRequired");
      return;
    }
    setFieldError(null);
    setBusy(true);

    try {
      const res = await apiFetch("/api/auth/login", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ username: user, password: pass }),
      });
      if (res.ok) {
        window.location.assign(withBasePath(readNextPath()));
        return;
      }
      if (res.status === 401) {
        setSubmitError(t("auth.failed"));
      } else {
        setSubmitError(t("auth.failed"));
        // The backend reports configuration problems (e.g. missing htpasswd
        // Secret) with a generic message; surface it verbatim for operators.
        const body = (await res.json().catch(() => ({}))) as { error?: string };
        if (body.error && res.status === 500) setSubmitError(body.error);
      }
    } catch {
      setSubmitError(t("auth.failed"));
    } finally {
      setBusy(false);
    }
  }

  const brandName = title || DEFAULT_BRAND;
  const tagline = subtitle || t("brand.sub");

  return (
    <div className="acct-gate" data-od-id="auth-gate">
      {/* Header: wordmark on the left, environment label on the right. */}
      <header className="acct-bound" data-od-id="auth-top">
        <span className="wordmark" data-od-id="login-brand">
          <img
            src={logo || withBasePath("/logo.svg")}
            alt=""
            data-od-id={logo ? "login-brand-logo" : undefined}
          />
          <span className="wordmark-text">
            <b>{brandName}</b>
            <small className="wordmark-sub">{tagline}</small>
          </span>
        </span>
        <span className="acct-label">
          <i></i>
          {t("auth.gateTag")}
        </span>
      </header>

      {/* Lead: cluster illustration behind copy + sign-in form. */}
      <div className="acct-lead acct-bound" data-od-id="auth-stage">
        <div className="acct-scene" aria-hidden="true">
          <img src={withBasePath("/cluster-board.svg")} alt="" />
        </div>
        <section className="acct-copy">
          <p className="acct-eyebrow">{tagline}</p>
          <h1>{t("auth.title", { brand: brandName })}</h1>
          <p>{t("auth.sub")}</p>
          <form className="acct-auth" data-od-id="login-card" method="post" onSubmit={onSubmit} noValidate>
            <label className="field" data-od-id="login-username">
              <span>{t("auth.username")}</span>
              <input
                className="input"
                autoFocus
                name="username"
                type="text"
                autoComplete="username"
                placeholder={t("auth.username")}
                aria-label={t("auth.username")}
                aria-invalid={fieldError === "auth.userRequired"}
              />
            </label>
            <label className="field" data-od-id="login-password">
              <span>{t("auth.password")}</span>
              <input
                className="input"
                name="password"
                type="password"
                autoComplete="current-password"
                placeholder={t("auth.password")}
                aria-label={t("auth.password")}
                aria-invalid={fieldError === "auth.passRequired"}
              />
            </label>
            {fieldError ? (
              <span className="acct-err" role="alert">
                {t(fieldError as "auth.userRequired" | "auth.passRequired")}
              </span>
            ) : null}
            {submitError ? (
              <span className="acct-err" data-od-id="login-error" role="alert">
                {submitError}
              </span>
            ) : null}
            <button type="submit" className="acct-submit" data-od-id="login-submit" disabled={busy}>
              {busy ? t("auth.loggingIn") : t("auth.login")}
              <Icon name="arrow-right" size={19} />
            </button>
          </form>
        </section>
      </div>

      {/* Footer: stage note + appearance toggle. */}
      <footer className="acct-bound">
        <span>
          <Icon name="shield-check" size={16} />
          {t("auth.stageNote")}
        </span>
        <div className="acct-appearance row">
          <span>{t("settings.studio.appearanceTitle")}</span>
          <ThemeToggleStandalone />
        </div>
      </footer>
    </div>
  );
}

// Standalone appearance control for the gate footer (prototype .acct-modes).
// Keeps the dark flag in React state so the icon and label update as soon as
// the theme flips; persists to the same storage key as the rest of the shell.
function ThemeToggleStandalone() {
  const [dark, setDark] = useState(
    () => typeof document !== "undefined" && document.documentElement.dataset.theme === "dark",
  );
  const { t } = useI18n();
  const label = dark ? t("theme.toLight") : t("theme.toDark");
  function toggle() {
    const next = dark ? "light" : "dark";
    document.documentElement.dataset.theme = next;
    setDark(next === "dark");
    try {
      localStorage.setItem(PLATFORM_THEME_STORAGE_KEY, next);
    } catch {
      // ignore
    }
  }
  return (
    <div className="acct-modes" role="group" aria-label={t("theme.toggleTitle")}>
      <button
        type="button"
        data-od-id="theme-toggle"
        aria-pressed={dark}
        aria-label={label}
        title={t("theme.toggleTitle")}
        onClick={toggle}
      >
        <Icon name={dark ? "sun" : "moon"} size={15} />
        {dark ? t("settings.studio.light") : t("settings.studio.dark")}
      </button>
    </div>
  );
}
