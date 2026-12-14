import { afterEach, describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { toast } from "sonner";

import MaskPage from "./Mask";
import { ThemeProvider } from "@/components/layout/ThemeProvider";
import type { MaskConfig, MaskRuleMeta } from "@/lib/types";
import { zhCN } from "@/locales/zh-CN";

// mock 掉 toast，便于断言报错行为
vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn() },
}));

function Wrapper({ children }: { children: React.ReactNode }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return (
    <ThemeProvider>
      <QueryClientProvider client={qc}>
        <MemoryRouter>{children}</MemoryRouter>
      </QueryClientProvider>
    </ThemeProvider>
  );
}

function jsonOk(data: unknown) {
  return new Response(JSON.stringify({ code: 200, message: "success", data }), {
    status: 200,
    headers: { "content-type": "application/json" },
  });
}

const rules: MaskRuleMeta[] = [
  { label: "phone", description: "手机号", default_enabled: true },
  { label: "email", description: "邮箱", default_enabled: false },
];

function maskConfig(over: Partial<MaskConfig> = {}): MaskConfig {
  return {
    revision: "initial",
    enabled: false,
    builtin_rule_switch: {},
    custom_terms: [],
    ...over,
  };
}

interface RecordedCall {
  method: string;
  url: string;
  body?: unknown;
}

/** 脱敏接口 mock：GET 每次读当前快照 */
function setupMaskFetch(getConfig: () => MaskConfig): RecordedCall[] {
  const calls: RecordedCall[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      const method = (init?.method ?? "GET").toUpperCase();
      const body =
        typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
      calls.push({ method, url, body });
      if (url.includes("/mask/rules")) {
        return Promise.resolve(jsonOk(rules));
      }
      if (url.includes("/mask/config")) {
        return Promise.resolve(jsonOk(getConfig()));
      }
      return Promise.resolve(jsonOk(null));
    }),
  );
  return calls;
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

describe("<MaskPage /> 写前重取", () => {
  it("切开关前先重取最新配置，PUT 合并别处新增的规则开关与拦截词", async () => {
    const user = userEvent.setup();
    let remote = maskConfig();
    const calls = setupMaskFetch(() => remote);
    render(<MaskPage />, { wrapper: Wrapper });
    await waitFor(() => screen.getByText("全局总开关"));

    // 模拟别处（另一标签页/接口）更新了配置
    remote = maskConfig({
      revision: "external-change",
      builtin_rule_switch: { phone: true },
      custom_terms: [{ value: "张三", category: "人名" }],
    });

    // 页面第一个 switch 是全局总开关
    await user.click(screen.getAllByRole("switch")[0]);

    await waitFor(() => {
      expect(
        calls.some((c) => c.method === "PUT" && c.url.includes("/mask/config")),
      ).toBe(true);
    });

    const maskCalls = calls.filter((c) => c.url.includes("/mask/config"));
    const putIdx = maskCalls.findIndex((c) => c.method === "PUT");
    // PUT 前必须是写前重取的 GET
    expect(maskCalls[putIdx - 1]?.method).toBe("GET");
    const putBody = maskCalls[putIdx].body as MaskConfig;
    expect(putBody.revision).toBe("external-change");
    expect(putBody.enabled).toBe(true);
    expect(putBody.builtin_rule_switch).toEqual({ phone: true });
    expect(putBody.custom_terms).toEqual([
      { value: "张三", category: "人名" },
    ]);
  });

  it("最新配置缺少版本时提示并停止保存", async () => {
    const user = userEvent.setup();
    let remote = maskConfig();
    const calls = setupMaskFetch(() => remote);
    render(<MaskPage />, { wrapper: Wrapper });
    const toggle = await screen.findByRole("switch", { name: "全局脱敏总开关" });
    remote = maskConfig({ revision: "" });
    await user.click(toggle);
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(zhCN.mask.missingRevision));
    expect(calls.some((call) => call.method === "PUT")).toBe(false);
  });

  it("版本冲突时只提示一次并刷新，后续操作只提交自己的改动", async () => {
    const user = userEvent.setup();
    const message = "脱敏配置已被其他页面修改，请重新操作";
    let remote = maskConfig();
    const writes: MaskConfig[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.includes("/mask/rules")) return jsonOk(rules);
        if (!url.includes("/mask/config")) return jsonOk(null);
        if (init?.method !== "PUT") return jsonOk(remote);
        const config = JSON.parse(String(init.body)) as MaskConfig;
        writes.push(config);
        if (writes.length === 1) {
          remote = maskConfig({
            revision: "conflicting-change",
            custom_terms: [{ value: "外部新增词", category: "" }],
          });
          return new Response(JSON.stringify({ code: 409, message }), {
            status: 409,
            headers: { "content-type": "application/json" },
          });
        }
        remote = { ...config, revision: "saved" };
        return jsonOk(remote);
      }),
    );
    render(<MaskPage />, { wrapper: Wrapper });
    await user.click(await screen.findByRole("switch", { name: "全局脱敏总开关" }));
    expect(await screen.findByText("外部新增词")).toBeInTheDocument();
    expect(toast.error).toHaveBeenCalledTimes(1);
    expect(toast.error).toHaveBeenCalledWith(message);
    expect(writes).toEqual([maskConfig({ enabled: true })]);

    await user.click(screen.getByRole("switch", { name: "启用内置规则 email" }));
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(writes[1]).toEqual(maskConfig({
      revision: "conflicting-change",
      builtin_rule_switch: { email: true },
      custom_terms: [{ value: "外部新增词", category: "" }],
    }));
  });

  it("写前重取失败：toast 报错且不发 PUT", async () => {
    const user = userEvent.setup();
    let configCalls = 0;
    const calls: RecordedCall[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const method = (init?.method ?? "GET").toUpperCase();
        calls.push({ method, url });
        if (url.includes("/mask/rules")) {
          return Promise.resolve(jsonOk(rules));
        }
        if (url.includes("/mask/config")) {
          configCalls += 1;
          if (configCalls === 1) return Promise.resolve(jsonOk(maskConfig()));
          return Promise.resolve(
            new Response(JSON.stringify({ code: 500, message: "db down" }), {
              status: 500,
              headers: { "content-type": "application/json" },
            }),
          );
        }
        return Promise.resolve(jsonOk(null));
      }),
    );
    render(<MaskPage />, { wrapper: Wrapper });
    await waitFor(() => screen.getByText("全局总开关"));

    await user.click(screen.getAllByRole("switch")[0]);

    await waitFor(() => {
      expect(toast.error).toHaveBeenCalledWith("db down");
    });
    expect(calls.some((c) => c.method === "PUT")).toBe(false);
  });

  it.each([false, true])("两个开关依次合并最新配置，首次写入失败=%s", async (failFirst) => {
    const user = userEvent.setup();
    let remote = maskConfig();
    let configGets = 0;
    let releaseFirstGet!: () => void;
    const firstGet = new Promise<void>((resolve) => { releaseFirstGet = resolve; });
    const writes: MaskConfig[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        const method = (init?.method ?? "GET").toUpperCase();
        if (url.includes("/mask/rules")) return jsonOk(rules);
        if (!url.includes("/mask/config")) return jsonOk(null);
        if (method === "PUT") {
          const config = JSON.parse(String(init?.body)) as MaskConfig;
          writes.push(config);
          if (failFirst && writes.length === 1) {
            return new Response(JSON.stringify({ code: 400, message: "写入失败" }), {
              status: 400,
              headers: { "content-type": "application/json" },
            });
          }
          remote = { ...config, revision: `saved-${writes.length}` };
          return jsonOk(remote);
        }
        configGets += 1;
        if (configGets === 2) await firstGet;
        return jsonOk(remote);
      }),
    );

    render(<MaskPage />, { wrapper: Wrapper });
    await screen.findByRole("switch", { name: "启用内置规则 phone" });
    await user.click(screen.getByRole("switch", { name: "启用内置规则 phone" }));
    await user.click(screen.getByRole("switch", { name: "启用内置规则 email" }));

    expect(configGets).toBe(2);
    expect(writes).toHaveLength(0);
    remote = maskConfig({ revision: "external", builtin_rule_switch: { address: true } });
    await act(async () => { releaseFirstGet(); });
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(writes.map((write) => write.revision)).toEqual([
      "external",
      failFirst ? "external" : "saved-1",
    ]);
    expect(writes[0].builtin_rule_switch).toEqual({ address: true, phone: true });
    if (failFirst) expect(toast.error).toHaveBeenCalledWith("写入失败");
    expect(remote.builtin_rule_switch).toEqual(
      failFirst
        ? { address: true, email: true }
        : { address: true, phone: true, email: true },
    );
  });
});

describe("<MaskPage /> 开关可访问名与新增校验", () => {
  it("全局与内置规则开关有可读名称", async () => {
    setupMaskFetch(() => maskConfig());
    render(<MaskPage />, { wrapper: Wrapper });

    expect(
      await screen.findByRole("switch", { name: "全局脱敏总开关" }),
    ).toBeInTheDocument();
    expect(
      await screen.findByRole("switch", { name: "启用内置规则 phone" }),
    ).toBeInTheDocument();
  });

  it("新增弹窗打开时不报错，输入后清空并失焦才提示", async () => {
    const user = userEvent.setup();
    setupMaskFetch(() => maskConfig());
    render(<MaskPage />, { wrapper: Wrapper });
    await waitFor(() => screen.getByText("全局总开关"));

    await user.click(screen.getByRole("button", { name: "新增" }));
    await waitFor(() => screen.getByRole("dialog"));
    expect(screen.queryByText("敏感词不能为空")).not.toBeInTheDocument();

    const input = screen.getByLabelText(/^敏感词/);
    await user.type(input, "张");
    await user.clear(input);
    await user.tab();

    expect(screen.getByText("敏感词不能为空")).toBeInTheDocument();
    expect(input).toHaveAttribute("aria-invalid", "true");
  });
});

describe("<MaskPage /> 删除拦截词", () => {
  it("删除按词匹配新快照，不误删别处新增的条目", async () => {
    const user = userEvent.setup();
    let remote = maskConfig({
      custom_terms: [
        { value: "词甲", category: "" },
        { value: "词乙", category: "" },
      ],
    });
    const calls = setupMaskFetch(() => remote);
    render(<MaskPage />, { wrapper: Wrapper });
    await waitFor(() => screen.getByText("词甲"));

    // 别处新增词丙后旧下标已错位
    remote = maskConfig({
      custom_terms: [
        { value: "词丙", category: "" },
        { value: "词甲", category: "" },
        { value: "词乙", category: "" },
      ],
    });

    await user.click(
      screen.getByRole("button", { name: "删除自定义拦截词 词乙" }),
    );
    await waitFor(() => screen.getByRole("dialog"));
    await user.click(screen.getByRole("button", { name: "删除" }));

    await waitFor(() => {
      expect(calls.some((c) => c.method === "PUT")).toBe(true);
    });
    const putBody = calls.find((c) => c.method === "PUT")!.body as MaskConfig;
    expect(putBody.custom_terms.map((t) => t.value)).toEqual([
      "词丙",
      "词甲",
    ]);
  });
});
