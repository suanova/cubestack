"use client";

// 平台设置 — the entry is the avatar menu in the topbar (shown to admins only).
// Branding is cluster-wide: it lives in the branding ConfigMap and the top
// navigation and login page render it for everyone. The logo, brand name and
// subtitle can each be customized; restoring the default clears all three.
// Structured after the prototype's identity editor (.acct-studio): a banner
// previewing the current brand, then sections for the icon, the name and the
// workspace appearance.

import { ChangeEvent, DragEvent, useEffect, useRef, useState } from "react";

import { DEFAULT_BRAND, setBranding } from "@/components/shell/brandingStore";
import { Icon } from "@/components/ui/Icon";
import { apiFetch, withBasePath } from "@/lib/base-path";
import { useI18n } from "@/lib/i18n";
import { PLATFORM_THEME_STORAGE_KEY } from "@/lib/perses/theme-storage";
import {
  LOGO_ACCEPT,
  LOGO_MIME_TYPES,
  MAX_LOGO_BYTES,
  MAX_LOGO_EDGE,
  MAX_UPLOAD_BYTES,
  fitWithin,
  isValidLogo,
  logoBytes,
} from "@/lib/settings/logo";

type BrandingResponse = {
  logo?: unknown;
  title?: unknown;
  subtitle?: unknown;
  canEdit?: unknown;
};

type BrandingPayload = { logo: string | null; title: string | null; subtitle: string | null };
type ThemeMode = "light" | "dark";

const TEXT_MAX = 64;

function readFile(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result));
    reader.onerror = () => reject(reader.error ?? new Error("read failed"));
    reader.readAsDataURL(file);
  });
}

/** SVG scales without rasterising, and a GIF may be animated. */
const KEEP_ORIGINAL = new Set(["image/svg+xml", "image/gif"]);

/**
 * The data URL to store for a picked file. Large images are downscaled so a
 * phone photo does not end up as a multi-megabyte brand; a logo is never shown
 * wider than the navigation header, so 512px on the longest edge is plenty.
 * Decoding is best-effort: when the browser cannot (or will not) decode the
 * file, the original is returned and the caller's size check decides.
 */
async function prepareLogo(file: File): Promise<string> {
  const original = await readFile(file);
  if (KEEP_ORIGINAL.has(file.type)) return original;

  try {
    const bitmap = await createImageBitmap(file);
    try {
      const { width, height } = fitWithin(bitmap.width, bitmap.height);
      if (width === bitmap.width && height === bitmap.height && file.size <= MAX_LOGO_BYTES) {
        return original;
      }

      const type = file.type === "image/jpeg" ? "image/jpeg" : file.type === "image/webp" ? "image/webp" : "image/png";
      let last = original;
      // Retry a little smaller if a photo still exceeds the stored size cap.
      for (const edge of [MAX_LOGO_EDGE, MAX_LOGO_EDGE / 2, MAX_LOGO_EDGE / 4]) {
        const size = fitWithin(bitmap.width, bitmap.height, edge);
        const canvas = document.createElement("canvas");
        canvas.width = size.width;
        canvas.height = size.height;
        const ctx = canvas.getContext("2d");
        if (!ctx) return original;
        ctx.drawImage(bitmap, 0, 0, size.width, size.height);
        last = canvas.toDataURL(type, 0.9);
        if (isValidLogo(last)) return last;
      }
      return last;
    } finally {
      bitmap.close?.();
    }
  } catch {
    return original;
  }
}

export default function SettingsPage() {
  const { t } = useI18n();
  const [logo, setLogo] = useState<string | null>(null);
  const [title, setTitle] = useState("");
  const [subtitle, setSubtitle] = useState("");
  // What the cluster holds, so Save can tell whether there is anything to do.
  const [savedTitle, setSavedTitle] = useState("");
  const [savedSubtitle, setSavedSubtitle] = useState("");
  // The image picked but not saved yet.
  const [draft, setDraft] = useState<string | null>(null);
  const [canEdit, setCanEdit] = useState(false);
  const [loading, setLoading] = useState(true);
  // Kept as a flag (not a translated string) so the effect does not depend on
  // the per-render `t` and refetch on every render.
  const [loadFailed, setLoadFailed] = useState(false);
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [drag, setDrag] = useState(false);
  const [previewOpen, setPreviewOpen] = useState(false);
  const [mode, setMode] = useState<ThemeMode>(() =>
    typeof document !== "undefined" && document.documentElement.dataset.theme === "dark" ? "dark" : "light",
  );
  const fileRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    let cancelled = false;
    apiFetch("/api/settings/branding")
      .then((res) => (res.ok ? res.json() : Promise.reject(new Error(String(res.status)))))
      .then((body: BrandingResponse) => {
        if (cancelled) return;
        const nextTitle = typeof body.title === "string" ? body.title : "";
        const nextSubtitle = typeof body.subtitle === "string" ? body.subtitle : "";
        setLogo(typeof body.logo === "string" ? body.logo : null);
        setTitle(nextTitle);
        setSubtitle(nextSubtitle);
        setSavedTitle(nextTitle);
        setSavedSubtitle(nextSubtitle);
        setCanEdit(body.canEdit === true);
      })
      .catch(() => {
        if (!cancelled) setLoadFailed(true);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  // Escape closes the login-page preview.
  useEffect(() => {
    if (!previewOpen) return;
    function onKey(e: KeyboardEvent) {
      if (e.key === "Escape") setPreviewOpen(false);
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [previewOpen]);

  async function processFile(file: File) {
    setMessage(null);
    setError(null);

    if (!LOGO_MIME_TYPES.includes(file.type as (typeof LOGO_MIME_TYPES)[number])) {
      setError(t("settings.logo.invalidType"));
      return;
    }
    if (file.size > MAX_UPLOAD_BYTES) {
      setError(t("settings.logo.uploadTooLarge"));
      return;
    }
    try {
      const dataUrl = await prepareLogo(file);
      if (!isValidLogo(dataUrl)) {
        setError(logoBytes(dataUrl) > MAX_LOGO_BYTES ? t("settings.logo.tooLarge") : t("settings.logo.invalidType"));
        return;
      }
      setDraft(dataUrl);
    } catch {
      setError(t("settings.logo.invalidType"));
    }
  }

  async function onPickFile(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    // Let the same file be picked again after an error.
    event.target.value = "";
    if (!file) return;
    await processFile(file);
  }

  function onDrop(event: DragEvent<HTMLDivElement>) {
    event.preventDefault();
    setDrag(false);
    if (saving) return;
    const file = event.dataTransfer.files?.[0];
    if (file) void processFile(file);
  }

  async function save(next: BrandingPayload) {
    if (saving) return;
    setSaving(true);
    setMessage(null);
    setError(null);
    try {
      const res = await apiFetch("/api/settings/branding", {
        method: "PUT",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(next),
      });
      const body = (await res.json().catch(() => ({}))) as BrandingResponse & { error?: string };
      if (!res.ok) {
        if (res.status === 403) setError(t("settings.logo.forbidden"));
        else if (body.error === "brandingInvalid") setError(t("settings.text.invalid"));
        else setError(t("settings.logo.saveError"));
        return;
      }

      const nextLogo = typeof body.logo === "string" ? body.logo : null;
      const nextTitle = typeof body.title === "string" ? body.title : "";
      const nextSubtitle = typeof body.subtitle === "string" ? body.subtitle : "";
      setLogo(nextLogo);
      setTitle(nextTitle);
      setSubtitle(nextSubtitle);
      setSavedTitle(nextTitle);
      setSavedSubtitle(nextSubtitle);
      setDraft(null);
      setBranding({ logo: nextLogo, title: nextTitle || null, subtitle: nextSubtitle || null });
      setMessage(t("settings.logo.saved"));
    } catch {
      setError(t("settings.logo.saveError"));
    } finally {
      setSaving(false);
    }
  }

  function applyMode(next: ThemeMode) {
    document.documentElement.dataset.theme = next;
    try {
      localStorage.setItem(PLATFORM_THEME_STORAGE_KEY, next);
    } catch {
      // ignore — the choice still applies for this page
    }
    setMode(next);
  }

  const preview = draft ?? logo;
  const dirty = draft !== null || title !== savedTitle || subtitle !== savedSubtitle;
  const hasBranding = logo !== null || savedTitle !== "" || savedSubtitle !== "";
  const brandName = title || DEFAULT_BRAND;
  const tagline = subtitle || t("brand.sub");

  return (
    <>
      <div className="page-head" data-od-id="page-head">
        <div>
          <h1>{t("nav.settings")}</h1>
          <p>{t("settings.sub")}</p>
        </div>
        {canEdit ? (
          <div className="row wrap">
            <button
              type="button"
              className="btn"
              disabled={!hasBranding || saving}
              onClick={() => void save({ logo: null, title: null, subtitle: null })}
              data-od-id="logo-reset"
            >
              <Icon name="rotate-ccw" size={15} />
              {t("settings.logo.reset")}
            </button>
            <button
              type="button"
              className="btn primary"
              disabled={!dirty || saving}
              onClick={() => void save({ logo: draft ?? logo, title: title.trim() || null, subtitle: subtitle.trim() || null })}
              data-od-id="logo-save"
            >
              <Icon name="check" size={16} />
              {saving ? t("settings.studio.saving") : t("settings.studio.save")}
            </button>
          </div>
        ) : null}
      </div>

      <div className="acct-studio" data-od-id="settings-branding">
        {/* Dark masthead sample showing the current brand over the cluster art. */}
        <div className="acct-banner">
          <img className="acct-backdrop" src={withBasePath("/cluster-board.svg")} alt="" />
          <div className="acct-sample">
            <img
              id="acct-sample-logo"
              data-od-id="brand-sample-logo"
              src={preview || withBasePath("/logo.svg")}
              alt=""
            />
            <div>
              <h2 data-od-id="brand-sample-title">{brandName}</h2>
              <p data-od-id="brand-sample-subtitle">{tagline}</p>
            </div>
          </div>
          <button type="button" className="acct-expand" onClick={() => setPreviewOpen(true)}>
            <Icon name="expand" size={15} />
            {t("settings.studio.preview")}
          </button>
        </div>

        {loading || message || error || loadFailed ? (
          <div className="settings-status">
            {dirty && canEdit ? (
              <span className="settings-pending" data-od-id="settings-dirty">
                {t("settings.studio.pending")}
              </span>
            ) : null}
            {message ? (
              <span className="settings-msg" data-od-id="settings-message">
                {message}
              </span>
            ) : null}
            {error || loadFailed ? (
              <span className="settings-err" data-od-id="settings-error">
                {error ?? t("settings.logo.loadError")}
              </span>
            ) : null}
            {loading && !message && !error && !loadFailed && !dirty ? (
              <span className="settings-pending">{t("ov.loading")}</span>
            ) : null}
          </div>
        ) : null}

        {!loading && !canEdit && !loadFailed ? (
          <div className="settings-readonly" data-od-id="settings-readonly">
            <Icon name="lock" size={16} />
            {t("settings.logo.readOnly")}
          </div>
        ) : null}

        {canEdit ? (
          <form
            id="acct-form"
            onSubmit={(e) => {
              e.preventDefault();
              void save({ logo: draft ?? logo, title: title.trim() || null, subtitle: subtitle.trim() || null });
            }}
          >
            <section>
              <div className="acct-intro">
                <h2>{t("settings.studio.iconTitle")}</h2>
                <p>{t("settings.studio.iconHint")}</p>
              </div>
              <div
                className={`acct-upload${drag ? " drag" : ""}`}
                onDragOver={(e) => {
                  e.preventDefault();
                  setDrag(true);
                }}
                onDragLeave={() => setDrag(false)}
                onDrop={onDrop}
              >
                <button
                  type="button"
                  className="acct-square"
                  title={t("settings.studio.iconTitle")}
                  data-od-id="logo-preview"
                  disabled={saving}
                  onClick={() => fileRef.current?.click()}
                >
                  {preview ? (
                    <img src={preview} alt={t("settings.logo.alt")} />
                  ) : (
                    <Icon name="boxes" size={34} />
                  )}
                </button>
                <div>
                  <div className="row wrap">
                    <button
                      type="button"
                      className="btn sm"
                      disabled={saving}
                      onClick={() => fileRef.current?.click()}
                    >
                      <Icon name="upload" size={14} />
                      {t("settings.logo.choose")}
                    </button>
                    {draft ? (
                      <button
                        type="button"
                        className="link"
                        data-od-id="logo-default"
                        onClick={() => setDraft(null)}
                      >
                        {t("settings.studio.useDefault")}
                      </button>
                    ) : null}
                    <span id="acct-upload-note" aria-live="polite">
                      {draft ? t("settings.logo.pending") : t("settings.studio.dropHint")}
                    </span>
                  </div>
                  <p>{t("settings.studio.formats")}</p>
                </div>
                <input
                  ref={fileRef}
                  type="file"
                  accept={LOGO_ACCEPT}
                  hidden
                  data-od-id="logo-file"
                  aria-label={t("settings.studio.iconTitle")}
                  onChange={onPickFile}
                />
              </div>
            </section>

            <section>
              <div className="acct-intro">
                <h2>{t("settings.studio.nameTitle")}</h2>
                <p>{t("settings.studio.nameHint")}</p>
              </div>
              <div className="grid2">
                <label className="field" data-od-id="brand-title">
                  <span className="row between">
                    {t("settings.text.title")}
                    <small className="muted">
                      {title.length}/{TEXT_MAX}
                    </small>
                  </span>
                  <input
                    className="input"
                    name="title"
                    maxLength={TEXT_MAX}
                    value={title}
                    disabled={saving}
                    onChange={(event) => setTitle(event.target.value)}
                  />
                </label>
                <label className="field" data-od-id="brand-subtitle">
                  <span className="row between">
                    {t("settings.text.subtitle")}
                    <small className="muted">
                      {subtitle.length}/{TEXT_MAX}
                    </small>
                  </span>
                  <input
                    className="input"
                    name="subtitle"
                    maxLength={TEXT_MAX}
                    value={subtitle}
                    disabled={saving}
                    onChange={(event) => setSubtitle(event.target.value)}
                  />
                </label>
              </div>
            </section>

            <section>
              <div className="acct-intro">
                <h2>{t("settings.studio.appearanceTitle")}</h2>
                <p>{t("settings.studio.appearanceHint")}</p>
              </div>
              <div className="acct-appearance row">
                <span>{t("settings.studio.appearanceTitle")}</span>
                <div
                  className="acct-modes"
                  role="group"
                  aria-label={t("settings.studio.appearanceTitle")}
                >
                  <button
                    type="button"
                    aria-pressed={mode === "light"}
                    data-od-id="appearance-light"
                    onClick={() => applyMode("light")}
                  >
                    <Icon name="sun" size={15} />
                    {t("settings.studio.light")}
                  </button>
                  <button
                    type="button"
                    aria-pressed={mode === "dark"}
                    data-od-id="appearance-dark"
                    onClick={() => applyMode("dark")}
                  >
                    <Icon name="moon" size={15} />
                    {t("settings.studio.dark")}
                  </button>
                </div>
              </div>
            </section>
          </form>
        ) : null}
      </div>

      {previewOpen ? (
        <div
          className="shade"
          data-od-id="settings-preview"
          onMouseDown={(e) => {
            if (e.target === e.currentTarget) setPreviewOpen(false);
          }}
        >
          <div className="modal" style={{ width: "min(860px, 100%)" }}>
            <div className="modal-title">
              <h2>{t("settings.studio.previewTitle")}</h2>
              <button
                type="button"
                className="icon-btn"
                aria-label={t("shell.close")}
                onClick={() => setPreviewOpen(false)}
              >
                <Icon name="x" size={18} />
              </button>
            </div>
            <div className="modal-body">
              <div className="acct-mini">
                <div className="wordmark">
                  <img src={preview || withBasePath("/logo.svg")} alt="" />
                  <b>{brandName}</b>
                </div>
                <div>
                  <p className="acct-eyebrow">{tagline}</p>
                  <h2>{t("auth.title", { brand: brandName })}</h2>
                  <p>{t("auth.sub")}</p>
                  <span>
                    {t("auth.login")}
                    <Icon name="arrow-right" size={14} />
                  </span>
                </div>
                <img className="acct-backdrop" src={withBasePath("/cluster-board.svg")} alt="" />
              </div>
            </div>
            <div className="modal-foot">
              <button type="button" className="btn primary" onClick={() => setPreviewOpen(false)}>
                {t("settings.studio.back")}
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </>
  );
}
