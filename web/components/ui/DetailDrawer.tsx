"use client";

// Right-side detail drawer, ported from the prototype's showDrawer(): a
// .shade.side backdrop with a .modal panel anchored to the right edge. Both
// workload pages (推理服务 / 开发环境) open their selected item into it, so the
// card grid stays visible behind the blur instead of pushing content down.

import { useEffect, useId, type ReactNode } from "react";

import { Icon } from "@/components/ui/Icon";
import { useI18n } from "@/lib/i18n";

const DRAWER_WIDTH = 568;

export function DetailDrawer({
  title,
  onClose,
  testId,
  children,
  footer,
}: {
  title: string;
  onClose: () => void;
  /** data-od-id on the drawer panel (e.g. svc-detail-<name>). */
  testId?: string;
  children: ReactNode;
  footer?: ReactNode;
}) {
  const { t } = useI18n();
  const titleId = useId();

  useEffect(() => {
    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      // A dialog opened from inside the drawer (delete confirmation, …) owns
      // Escape while it is on screen; closing the drawer underneath it would
      // hide the context of whatever the dialog is asking about.
      if (document.querySelector(".MuiModal-root")) return;
      onClose();
    };
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("keydown", onKey);
      document.body.style.overflow = previousOverflow;
    };
  }, [onClose]);

  return (
    <div
      className="shade side wl-drawer-shade"
      data-od-id="detail-drawer"
      onClick={(event) => {
        if (event.target === event.currentTarget) onClose();
      }}
    >
      <section
        className="modal wl-drawer"
        style={{ width: DRAWER_WIDTH }}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        data-od-id={testId}
        onClick={(event) => event.stopPropagation()}
      >
        <header className="modal-title">
          <h2 id={titleId}>{title}</h2>
          <button type="button" aria-label={t("shell.close")} className="icon-btn" data-od-id="detail-close" onClick={onClose}>
            <Icon name="x" size={19} />
          </button>
        </header>
        <div className="modal-body">{children}</div>
        {footer ? <footer className="modal-foot">{footer}</footer> : null}
      </section>
    </div>
  );
}
