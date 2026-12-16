import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import AccessControlPage from "./page";

function renderPage() {
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);
  act(() => root.render(createElement(AccessControlPage)));
  return { container, root };
}

function click(container: HTMLElement, label: string) {
  const buttons = [...container.querySelectorAll("button")];
  const button = buttons.find((item) => item.textContent?.trim() === label) ?? buttons.find((item) => item.textContent?.includes(label));
  if (!button) throw new Error(`Could not find button: ${label}`);
  act(() => button.click());
}

/** Simulate the sidebar's hash navigation to a section. */
function go(section: string) {
  act(() => {
    window.history.replaceState(null, "", `#${section}`);
    window.dispatchEvent(new Event("hashchange"));
  });
}

describe("access control RBAC mockup", () => {
  beforeEach(() => {
    (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    window.history.replaceState(null, "", "/");
  });

  afterEach(() => {
    document.body.innerHTML = "";
  });

  it("omits standalone scopes, data-plane, authorization check, and sync sections", () => {
    const { container, root } = renderPage();
    expect(container.textContent).not.toContain("我的权限");
    expect(container.textContent).not.toContain("数据面访问");
    expect(container.textContent).not.toContain("授权检查");
    expect(container.textContent).not.toContain("授权同步");
    expect(container.querySelector('[aria-label="我的权限"]')).toBeNull();
    expect(container.querySelector('[aria-label="数据面访问"]')).toBeNull();
    expect(container.querySelector('[aria-label="授权检查"]')).toBeNull();
    expect(container.querySelector('[aria-label="授权同步"]')).toBeNull();
    act(() => root.unmount());
  });

  it("replaces the overview with a quota management page", () => {
    const { container, root } = renderPage();
    expect(container.textContent).not.toContain("总览");
    expect(container.textContent).not.toContain("最近访问变更");
    go("quota");
    expect(container.textContent).toContain("项目额度分配");
    expect(container.textContent).toContain("CPU 额度");
    expect(container.textContent).toContain("128 cores");
    click(container, "编辑额度");
    expect(container.textContent).toContain("编辑资源配额");
    act(() => root.unmount());
  });

  it("keeps one title level on users, organizations, and projects pages", () => {
    const { container, root } = renderPage();
    for (const section of ["users", "organizations", "projects"]) {
      go(section);
      expect(container.querySelectorAll("h1")).toHaveLength(1);
      expect(container.querySelectorAll("h2")).toHaveLength(0);
      expect(container.querySelector('[class*="innerBreadcrumb"]')).toBeNull();
    }
    act(() => root.unmount());
  });

  it("shows a single create action on users, organizations, and projects pages", () => {
    const { container, root } = renderPage();
    go("users");
    expect([...container.querySelectorAll("button")].filter((button) => button.textContent?.includes("创建用户"))).toHaveLength(1);
    go("organizations");
    expect([...container.querySelectorAll("button")].filter((button) => button.textContent?.includes("创建组织"))).toHaveLength(1);
    go("projects");
    expect([...container.querySelectorAll("button")].filter((button) => button.textContent?.includes("创建项目"))).toHaveLength(1);
    act(() => root.unmount());
  });

  it("navigates to the role matrix", () => {
    const { container, root } = renderPage();
    go("roles");
    expect(container.textContent).toContain("权限矩阵");
    expect(container.textContent).toContain("platform_admin");
    act(() => root.unmount());
  });

  it("opens the Keycloak user sync in a dialog", () => {
    const { container, root } = renderPage();
    go("users");
    click(container, "创建用户");
    expect(container.querySelector('[role="dialog"]')).not.toBeNull();
    expect(container.textContent).toContain("同步 Keycloak 用户");
    expect(container.textContent).toContain("选择一个或多个 Keycloak 用户");
    expect(container.textContent).not.toContain("同步预览");
    act(() => root.unmount());
  });

  it("shows multiple organization and project memberships per user", () => {
    const { container, root } = renderPage();
    go("users");
    const table = container.querySelector("table") as HTMLTableElement;
    expect(table.textContent).toContain("成员关系（组织 / 项目）");
    for (const name of ["Suanova", "LLM 推理", "模型训练", "医疗 RAG", "视觉研究"]) {
      expect(table.textContent).toContain(name);
    }
    expect(table.textContent).not.toContain("未加入组织或项目");
    act(() => root.unmount());
  });

  it("syncs multiple selected Keycloak users", () => {
    const { container, root } = renderPage();
    go("users");
    click(container, "创建用户");
    const checkboxes = [...container.querySelectorAll('input[type="checkbox"]')] as HTMLInputElement[];
    act(() => { checkboxes[0].click(); checkboxes[1].click(); });
    expect(container.textContent).toContain("同步 2 个用户");
    click(container, "同步 2 个用户");
    expect(container.querySelector('[role="dialog"]')).toBeNull();
    expect(container.textContent).toContain("Taylor Lee");
    expect(container.textContent).toContain("Morgan Yu");
    act(() => root.unmount());
  });

  it("edits the role of one membership scope", () => {
    const { container, root } = renderPage();
    go("users");
    click(container, "编辑角色");
    const scope = container.querySelector('select[name="scope"]') as HTMLSelectElement;
    expect(scope).toBeTruthy();
    expect(scope.options.length).toBeGreaterThan(1);
    act(() => { scope.value = "LLM 推理"; scope.dispatchEvent(new Event("change", { bubbles: true })); });
    const form = container.querySelector("form") as HTMLFormElement;
    act(() => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(container.textContent).toContain("的角色已更新");
    act(() => root.unmount());
  });

  it("creates an organization from a dialog", () => {
    const { container, root } = renderPage();
    go("organizations");
    click(container, "创建组织");
    expect(container.querySelector('[role="dialog"]')).not.toBeNull();

    const name = container.querySelector('input[name="name"]') as HTMLInputElement;
    const slug = container.querySelector('input[name="slug"]') as HTMLInputElement;
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set;
    act(() => {
      setter?.call(name, "Suanova Research");
      name.dispatchEvent(new Event("input", { bubbles: true }));
      setter?.call(slug, "suanova-research");
      slug.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const form = container.querySelector("form") as HTMLFormElement;
    act(() => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));

    expect(container.querySelector('[role="dialog"]')).toBeNull();
    expect(container.textContent).toContain("Suanova Research");
    expect(container.textContent).toContain("suanova-research");
    act(() => root.unmount());
  });

  it("sets organization quota while creating it", () => {
    const { container, root } = renderPage();
    go("organizations");
    click(container, "创建组织");
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set;
    const values: Record<string, string> = { name: "Quota Lab", slug: "quota-lab", cpu: "128", memory: "256", storage: "8", gpu: "4" };
    for (const [field, value] of Object.entries(values)) {
      const input = container.querySelector(`input[name="${field}"]`) as HTMLInputElement;
      act(() => {
        setter?.call(input, value);
        input.dispatchEvent(new Event("input", { bubbles: true }));
      });
    }
    const form = container.querySelector("form") as HTMLFormElement;
    act(() => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));

    expect(container.textContent).toContain("Quota Lab");
    expect(container.textContent).toContain("128 cores · 256 GiB · 8 TiB · 4 GPU");
    act(() => root.unmount());
  });

  it("creates a project from a dialog", () => {
    const { container, root } = renderPage();
    go("projects");
    click(container, "创建项目");
    expect(container.querySelector('[role="dialog"]')).not.toBeNull();

    const name = container.querySelector('input[name="name"]') as HTMLInputElement;
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set;
    act(() => {
      setter?.call(name, "batch-inference");
      name.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const form = container.querySelector("form") as HTMLFormElement;
    act(() => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));

    expect(container.querySelector('[role="dialog"]')).toBeNull();
    expect(container.textContent).toContain("batch-inference");
    act(() => root.unmount());
  });

  it("rejects organization quota below total project allocations", () => {
    const { container, root } = renderPage();
    go("organizations");
    click(container, "管理配额");
    expect(container.textContent).toContain("编辑资源配额");
    const cpu = container.querySelector('input[name="cpu"]') as HTMLInputElement;
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set;
    act(() => {
      setter?.call(cpu, "200");
      cpu.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const form = container.querySelector("form") as HTMLFormElement;
    act(() => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(container.textContent).toContain("不能低于已分配总量 256 cores");
    expect(container.textContent).toContain("编辑资源配额");
    act(() => root.unmount());
  });

  it("opens project quota allocation from the project quota tab", () => {
    const { container, root } = renderPage();
    go("projects");
    click(container, "查看");
    click(container, "配额");
    expect(container.textContent).toContain("项目配额 · LLM 推理");
    click(container, "编辑配额");
    expect(container.textContent).toContain("各项目分配总和不可超过组织上限");
    expect((container.querySelector('input[name="gpu"]') as HTMLInputElement).value).toBe("16");
    act(() => root.unmount());
  });

  it("adds a project member and updates the user table", () => {
    const { container, root } = renderPage();
    go("projects");
    click(container, "查看");
    click(container, "成员");
    click(container, "添加成员");

    const name = container.querySelector('input[name="name"]') as HTMLInputElement;
    const email = container.querySelector('input[name="email"]') as HTMLInputElement;
    act(() => {
      name.value = "Taylor Lee";
      name.dispatchEvent(new Event("input", { bubbles: true }));
      email.value = "taylor@example.com";
      email.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const form = container.querySelector("form") as HTMLFormElement;
    act(() => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));

    expect(container.textContent).toContain("Taylor Lee");
    expect(container.textContent).toContain("taylor@example.com");
    act(() => root.unmount());
  });
});
