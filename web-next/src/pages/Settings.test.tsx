import { describe, expect, it, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import SettingsPage from "./Settings";
import { ThemeProvider } from "@/components/layout/ThemeProvider";
import { AuthProvider } from "@/store/auth";
import { sampleChannel } from "@/test/fixtures/channels";

const STORAGE_KEY = "nv-auth";

function Wrapper({ children, client }: { children: React.ReactNode; client?: QueryClient }) {
  const qc = client ?? new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return (
    <ThemeProvider>
      <QueryClientProvider client={qc}>
        {/* ChangePasswordForm 用了 useAuth，必须包 AuthProvider */}
        <AuthProvider>
          <MemoryRouter>
            {children}
          </MemoryRouter>
        </AuthProvider>
      </QueryClientProvider>
    </ThemeProvider>
  );
}

beforeEach(() => {
  localStorage.setItem(
    STORAGE_KEY,
    JSON.stringify({ isAuthenticated: true, username: "admin", mustChangePassword: false }),
  );
});

function jsonOk(data: unknown) {
  return new Response(JSON.stringify({ code: 200, message: "success", data }), {
    status: 200,
    headers: { "content-type": "application/json" },
  });
}

describe("<SettingsPage /> 对话留存", () => {
  it("各项独立加载，迟到的开关不覆盖天数草稿，重开时显示已保存值", async () => {
    const user = userEvent.setup();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 30_000 } } });
    let finishEnabled!: (response: Response) => void;
    const enabled = new Promise<Response>((resolve) => { finishEnabled = resolve; });
    let finishCap!: (response: Response) => void;
    const cap = new Promise<Response>((resolve) => { finishCap = resolve; });
    const writes: Array<{ key: string; value: string }> = [];
    vi.stubGlobal("fetch", vi.fn((url: string, init?: RequestInit) => {
      if (url.includes("/setting/set")) {
        const body = JSON.parse(String(init?.body));
        writes.push(body);
        return Promise.resolve(jsonOk(body));
      }
      if (url.includes("conversation_log_enabled")) return enabled;
      if (url.includes("conversation_dir_max_gb")) return cap;
      if (url.includes("conversation_retention_days")) {
        return Promise.resolve(jsonOk({ key: "conversation_retention_days", value: "7" }));
      }
      return Promise.resolve(jsonOk(null));
    }));
    render(<Wrapper client={client}><SettingsPage /></Wrapper>);
    const open = () => user.click(screen.getByRole("button", { name: "对话留存" }));
    await open();
    const days = await screen.findByDisplayValue("7");
    const toggle = screen.getByRole("switch", { name: "启用对话留存" });
    const saveSwitch = screen.getByRole("button", { name: "保存 对话留存开关" });
    const savePolicy = screen.getByRole("button", { name: "保存 对话留存策略" });
    expect(toggle).toBeDisabled();
    expect(saveSwitch).toBeDisabled();
    await user.clear(days);
    await user.type(days, "14");
    expect(savePolicy).toBeDisabled();
    finishCap(jsonOk({ key: "conversation_dir_max_gb", value: "9" }));
    await screen.findByDisplayValue("9");
    expect(saveSwitch).toBeDisabled();
    finishEnabled(jsonOk({ key: "conversation_log_enabled", value: "1" }));
    await waitFor(() => expect(toggle).toBeChecked());
    expect(days).toHaveValue(14);
    await user.click(toggle);
    await user.click(saveSwitch);
    await user.click(savePolicy);
    await waitFor(() => expect(writes).toEqual([
      { key: "conversation_log_enabled", value: "0" },
      { key: "conversation_retention_days", value: "14" },
    ]));
    await waitFor(() => expect(savePolicy).toBeDisabled());
    await user.click(screen.getByRole("button", { name: "外观" }));
    await open();
    expect(screen.getByRole("switch", { name: "启用对话留存" })).not.toBeChecked();
    expect(screen.getByLabelText(/归档保留天数/)).toHaveValue(14);
    expect(screen.getByLabelText(/目录硬预算/)).toHaveValue(9);
  });
});

describe("<SettingsPage /> RetentionField 同步", () => {
  it("query 拉到 5 后，input 显示 5", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url.includes("error_retention_days")) {
          return Promise.resolve(jsonOk({ key: "error_retention_days", value: "5" }));
        }
        if (url.includes("error_retention_max_count")) {
          return Promise.resolve(jsonOk({ key: "error_retention_max_count", value: "100" }));
        }
        return Promise.resolve(jsonOk(null));
      }),
    );
    render(<SettingsPage />, { wrapper: Wrapper });
    await userEvent.click(screen.getByRole("button", { name: "错误日志保留" }));
    await waitFor(() => {
      // happy-dom 的 getByLabelText 无法排除 <label> 内按钮文本，
      // 改用 text → closest label → querySelector 定位 input
      const labelSpan = screen.getByText("错误保留天数");
      const input = labelSpan.closest("label")!.querySelector("input") as HTMLInputElement;
      expect(input.value).toBe("5");
    });
  });
});

describe("<SettingsPage /> TesterSection 分组模型测试", () => {
  const sampleGroup = {
    id: 1,
    name: "default",
    mode: "random",
    active_item_id: 0,
    display_order: 0,
    relay_config: {
      retry_count: 1,
      timeout: 0,
      fallback_on_error: false,
    },
    items: [
      { channel_model_id: 100, ref_group_name: "", priority: 0 },
      { channel_model_id: 101, ref_group_name: "", priority: 1 },
    ],
  };

  function setupGroupFetch() {
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      const method = (init?.method ?? "GET").toUpperCase();
      if (url.includes("/group/list")) {
        return Promise.resolve(jsonOk([sampleGroup]));
      }
      if (url.includes("/group/test") && method === "POST") {
        return Promise.resolve(
          jsonOk([
            { channel_name: "openai-prod", model: "gpt-4o", status: "ok", content: "pong", latency_ms: 230 },
            { channel_name: "openai-prod", model: "gpt-4o-mini", status: "fail", error: "model not supported", latency_ms: 0 },
          ]),
        );
      }
      if (url.includes("/setting/get")) {
        return Promise.resolve(jsonOk({ key: "channel_test_message", value: "" }));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    return fetchMock;
  }

  it("选分组 → 开始测试 → 表格列出每个成员的测试结果", async () => {
    const user = userEvent.setup();
    const fetchMock = setupGroupFetch();
    render(<SettingsPage />, { wrapper: Wrapper });
    await user.click(screen.getByRole("button", { name: "模型测试" }));

    // 等分组列表渲染进 select
    await waitFor(() =>
      expect(screen.getByText(/default/)).toBeInTheDocument(),
    );
    await user.selectOptions(
      screen.getByLabelText("分组"),
      String(sampleGroup.id),
    );

    // 点开始测试
    await user.click(screen.getByRole("button", { name: /开始测试/ }));

    // 结果表格应显示每个成员的渠道名和模型名
    await waitFor(() =>
      expect(screen.getByText("gpt-4o")).toBeInTheDocument(),
    );
    await waitFor(() =>
      expect(screen.getByText("gpt-4o-mini")).toBeInTheDocument(),
    );
    await waitFor(() =>
      expect(screen.getAllByText("openai-prod").length).toBeGreaterThanOrEqual(1),
    );

    // 完成 · 1 / 2 通过
    await waitFor(() => {
      expect(screen.getByText(/完成 · 1 \/ 2 通过/)).toBeInTheDocument();
    });

    // 只发了一次 /group/test
    const testCalls = fetchMock.mock.calls.filter((c) =>
      String(c[0]).includes("/group/test"),
    );
    expect(testCalls).toHaveLength(1);
  });

  it("分组无成员：黄色提示", async () => {
    const user = userEvent.setup();
    const emptyGroup = { ...sampleGroup, items: [] };
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const method = (init?.method ?? "GET").toUpperCase();
        if (url.includes("/group/list")) {
          return Promise.resolve(jsonOk([emptyGroup]));
        }
        if (url.includes("/group/test") && method === "POST") {
          return Promise.resolve(jsonOk([]));
        }
        if (url.includes("/setting/get")) {
          return Promise.resolve(jsonOk({ key: "channel_test_message", value: "" }));
        }
        return Promise.resolve(jsonOk(null));
      }),
    );
    render(<SettingsPage />, { wrapper: Wrapper });
    await user.click(screen.getByRole("button", { name: "模型测试" }));
    await waitFor(() =>
      expect(screen.getByText(/default/)).toBeInTheDocument(),
    );
    await user.selectOptions(
      screen.getByLabelText("分组"),
      String(emptyGroup.id),
    );
    await user.click(screen.getByRole("button", { name: /开始测试/ }));
    await waitFor(() =>
      expect(
        screen.getByText(/该分组没有成员/),
      ).toBeInTheDocument(),
    );
  });
});

/**
 * STA-16: 导入成功后必须失效 channels / groups / keys 等全部受影响查询缓存，
 * 否则用户导入后立即浏览各分区仍看到旧值，基于旧值编辑会把导入覆盖回去。
 */
describe("<SettingsPage /> BackupSection 增量导入", () => {
  it("先预检增量影响，确认后导入并失效受影响查询", async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    // 预置各分区缓存（模拟导入前用户已浏览过这些页面）。
    qc.setQueryData(["channels"], [sampleChannel]);
    qc.setQueryData(["groups"], [{ id: 1, name: "g1" }]);
    qc.setQueryData(["keys"], [{ id: 1, name: "k1" }]);
    qc.setQueryData(["apikeys", "secret", 1], { api_key: "sk-old" });
    qc.setQueryData(["mask-config"], { masks: [] });
    qc.setQueryData(["mask-rules"], { rules: [] });
    qc.setQueryData(["usage-heatmap", 365], []);
    qc.setQueryData(["token-trends", "30d"], []);
    qc.setQueryData(["recent-errors", 5], []);
    qc.setQueryData(["log-errors", "all"], []);
    qc.setQueryData(["log-stop-all-state"], { stopping: false });
    qc.setQueryData(["model-eval", "queue", "list"], []);
    expect(qc.getQueryState(["channels"])?.isInvalidated).toBe(false);

    function Wrapper({ children }: { children: React.ReactNode }) {
      return (
        <ThemeProvider>
          <QueryClientProvider client={qc}>
            <AuthProvider>
              <MemoryRouter>
                {children}
              </MemoryRouter>
            </AuthProvider>
          </QueryClientProvider>
        </ThemeProvider>
      );
    }

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const method = (init?.method ?? "GET").toUpperCase();
        if (url.includes("/setting/import") && method === "POST") {
          const data = url.includes("dry_run=true")
            ? {
                summary: {
                  new: { channels: 1 },
                  skipped: { groups: 2 },
                  updated: { settings: 1 },
                },
                conflicts: [{ table: "groups", id: 2, desc: "分组 id=2 名称冲突，将跳过" }],
                can_import: true,
              }
            : { rows_affected: { channels: 1, groups: 1, api_keys: 1, settings: 2 } };
          return Promise.resolve(
            new Response(
              JSON.stringify({
                code: 200,
                message: "success",
                data,
              }),
              { status: 200, headers: { "content-type": "application/json" } },
            ),
          );
        }
        // 其它端点返回空信封，避免启动探活等干扰。
        return Promise.resolve(jsonOk(null));
      }),
    );

    render(<SettingsPage />, { wrapper: Wrapper });

    // 切到「备份」分区并上传合法 DBDump。
    await user.click(screen.getByRole("button", { name: "备份" }));
    const fileInput = screen.getByLabelText("选择要导入的 JSON 文件");
    const dump = new File(
      ['{"version":4, "channels":[{"id":1,"name":"test","base_url":"https://example.invalid","key":"sk-IMPORT-PLAINTEXT"}],"usage_buckets":[{"id":9007199254740993}]}'],
      "backup.json",
      { type: "application/json" },
    );
    await user.upload(fileInput, dump);

    await waitFor(() => expect(screen.getByTestId("import-preview")).toBeInTheDocument());
    expect(screen.getByText(/现有数据保留，主键或唯一键冲突行跳过，设置按 key 更新/)).toBeInTheDocument();
    expect(screen.getByText("将跳过的冲突（1）")).toBeInTheDocument();
    expect(screen.getByRole("table")).toHaveTextContent(/渠道\s*1\s*0\s*0/);
    const importCalls = () =>
      (fetch as unknown as { mock: { calls: Array<[string, RequestInit?]> } }).mock.calls.filter(
        ([url, init]) =>
          String(url).includes("/setting/import") &&
          !String(url).includes("dry_run=true") &&
          (init?.method ?? "GET").toUpperCase() === "POST",
      );
    const previewCalls = () =>
      (fetch as unknown as { mock: { calls: Array<[string, RequestInit?]> } }).mock.calls.filter(
        ([url, init]) =>
          String(url).includes("/setting/import?dry_run=true") &&
          (init?.method ?? "GET").toUpperCase() === "POST",
      );
    expect(previewCalls()).toHaveLength(1);
    expect(previewCalls()[0][1]?.body).toBe(await dump.text());
    expect(importCalls()).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "确认增量导入" }));
    expect(importCalls()).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "再次点击确认" }));

    // 导入完成后各分区查询应被 invalidated（浏览时立即重新拉取）。
    await waitFor(() => {
      expect(screen.getByTestId("import-summary")).toBeInTheDocument();
    });
    expect(importCalls()[0][1]?.body).toBe(await dump.text());
    const held = qc.getMutationCache().getAll().some((mutation) => {
      const blob = JSON.stringify({
        data: mutation.state.data,
        variables: mutation.state.variables,
      });
      return blob.includes("sk-IMPORT-PLAINTEXT");
    });
    expect(held).toBe(false);
    expect(qc.getQueryState(["channels"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["groups"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["keys"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["apikeys", "secret", 1])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["mask-config"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["mask-rules"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["usage-heatmap", 365])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["token-trends", "30d"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["recent-errors", 5])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["log-errors", "all"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["log-stop-all-state"])?.isInvalidated).toBe(true);
    expect(qc.getQueryState(["model-eval", "queue", "list"])?.isInvalidated).toBe(true);

    vi.unstubAllGlobals();
  });

  it("重新预检期间不允许再次预检或按旧结果提交", async () => {
    const user = userEvent.setup();
    const summary = { new: { groups: 1 }, skipped: {}, updated: {} };
    let finish!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => { finish = resolve; });
    const preview = vi.fn()
      .mockResolvedValueOnce(jsonOk({ summary, can_import: true }))
      .mockReturnValueOnce(pending);
    vi.stubGlobal("fetch", vi.fn((url: string) =>
      url.includes("/setting/import") ? preview() : Promise.resolve(jsonOk(null)),
    ));
    render(<SettingsPage />, { wrapper: Wrapper });
    await user.click(screen.getByRole("button", { name: "备份" }));
    const input = screen.getByLabelText("选择要导入的 JSON 文件");
    await user.upload(input, new File(
      [JSON.stringify({ version: 4, groups: [{ id: 1, name: "test" }] })],
      "recheck.json",
      { type: "application/json" },
    ));
    await user.click(await screen.findByRole("button", { name: "重新预检" }));
    await screen.findByText(/正在预检 recheck.json/);
    expect(input).toBeDisabled();
    expect(screen.queryByRole("button", { name: "重新预检" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "确认增量导入" })).not.toBeInTheDocument();
    finish(jsonOk({ summary, can_import: false, cycles: ["分组引用循环"] }));
    await screen.findByText(/不能提交导入/);
    expect(input).toBeEnabled();
    expect(screen.queryByRole("button", { name: "确认增量导入" })).not.toBeInTheDocument();
    expect(preview).toHaveBeenCalledTimes(2);
    vi.unstubAllGlobals();
  });

  it("预检存在无效引用时不显示提交按钮，也不执行导入", async () => {
    const user = userEvent.setup();
    const fetch = vi.fn((url: string, init?: RequestInit) => {
      if (url.includes("/setting/import") && init?.method === "POST") {
        return Promise.resolve(jsonOk({
          summary: { new: {}, skipped: {}, updated: {} },
          invalid_refs: [{ table: "group_items", id: 7, desc: "成员引用的分组不存在" }],
          can_import: false,
        }));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetch);
    render(<SettingsPage />, { wrapper: Wrapper });
    await user.click(screen.getByRole("button", { name: "备份" }));
    await user.upload(
      screen.getByLabelText("选择要导入的 JSON 文件"),
      new File([JSON.stringify({ version: 4, groups: [], group_items: [{ id: 7, group_id: 8 }] })], "invalid-backup.json", {
        type: "application/json",
      }),
    );

    await waitFor(() => expect(screen.getByTestId("import-preview")).toBeInTheDocument());
    expect(screen.getByText("无效引用（1）")).toBeInTheDocument();
    expect(screen.getByText(/不能提交导入/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "确认增量导入" })).not.toBeInTheDocument();
    const actualImportCalls = fetch.mock.calls.filter(
      ([url, init]) =>
        url.includes("/setting/import") &&
        !url.includes("dry_run=true") &&
        (init?.method ?? "GET").toUpperCase() === "POST",
    );
    expect(actualImportCalls).toHaveLength(0);
    vi.unstubAllGlobals();
  });
});

describe("<SettingsPage /> 调用客户端统计", () => {
  it("显示全部条目而非截断 20 条", async () => {
    const user = userEvent.setup();
    // 生成 25 条客户端统计
    const stats = Array.from({ length: 25 }, (_, i) => ({
      client_ip: `10.0.0.${i + 1}`,
      requests: 100 - i,
      first_seen: "2024-01-01T00:00:00Z",
      last_seen: "2024-01-15T00:00:00Z",
    }));
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url.includes("/log/client-stats")) return Promise.resolve(jsonOk(stats));
        if (url.includes("client_stat_max_count"))
          return Promise.resolve(jsonOk({ key: "client_stat_max_count", value: "10000" }));
        return Promise.resolve(jsonOk(null));
      }),
    );
    render(<SettingsPage />, { wrapper: Wrapper });
    await user.click(screen.getByRole("button", { name: "关于" }));

    // 25 个 IP 全部显示（之前截断为 20）
    await waitFor(() => {
      expect(screen.getByText("10.0.0.1")).toBeInTheDocument();
    });
    expect(screen.getByText("10.0.0.25")).toBeInTheDocument();
    expect(screen.getByText(/共 25 个 IP/)).toBeInTheDocument();
  });

  it("保留条数设置控件存在且可保存", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url.includes("/log/client-stats")) return Promise.resolve(jsonOk([]));
      if (url.includes("/setting/get") && url.includes("client_stat_max_count"))
        return Promise.resolve(jsonOk({ key: "client_stat_max_count", value: "5000" }));
      if (url.includes("/setting/set") && init?.body) {
        const body = JSON.parse(init.body as string);
        return Promise.resolve(jsonOk({ key: body.key, value: body.value }));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<SettingsPage />, { wrapper: Wrapper });
    await user.click(screen.getByRole("button", { name: "关于" }));

    // 设置控件存在
    const input = await screen.findByLabelText("客户端统计最大保留条数") as HTMLInputElement;
    await waitFor(() => expect(input.value).toBe("5000"));

    // 修改并保存
    await user.clear(input);
    await user.type(input, "8000");
    await user.click(screen.getByRole("button", { name: "保存 客户端统计保留条数" }));
    await waitFor(() => {
      const setCalls = fetchMock.mock.calls.filter(([u, init]) =>
        String(u).includes("/setting/set") && init?.body,
      );
      expect(setCalls.length).toBeGreaterThanOrEqual(1);
      const body = JSON.parse(setCalls[setCalls.length - 1][1]?.body as string);
      expect(body.key).toBe("client_stat_max_count");
      expect(body.value).toBe("8000");
      expect(fetchMock.mock.calls.filter(([url]) => url.includes("/log/client-stats"))).toHaveLength(2);
    });
  });
});

describe("<SettingsPage /> SyncSection 自动同步间隔", () => {
  it("显示后端同步间隔并支持保存", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url.includes("/channel/last-sync-time")) {
        return Promise.resolve(jsonOk({ last_sync_at: "2026-09-19T00:00:00Z" }));
      }
      if (url.includes("/setting/get") && url.includes("sync_llm_interval")) {
        return Promise.resolve(jsonOk({ key: "sync_llm_interval", value: "12" }));
      }
      if (url.includes("/setting/set") && init?.body) {
        const body = JSON.parse(init.body as string);
        return Promise.resolve(jsonOk({ key: body.key, value: body.value }));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<SettingsPage />, { wrapper: Wrapper });

    await user.click(screen.getByRole("button", { name: "上游模型同步" }));
    const input = (await screen.findByLabelText("自动同步间隔")) as HTMLInputElement;
    await waitFor(() => expect(input.value).toBe("12"));

    await user.clear(input);
    await user.type(input, "6");
    await user.click(screen.getByRole("button", { name: "保存 自动同步间隔" }));

    await waitFor(() => {
      const setCalls = fetchMock.mock.calls.filter(([u, init]) =>
        String(u).includes("/setting/set") && init?.body,
      );
      expect(setCalls.length).toBeGreaterThanOrEqual(1);
      const body = JSON.parse(setCalls[setCalls.length - 1][1]?.body as string);
      expect(body.key).toBe("sync_llm_interval");
      expect(body.value).toBe("6");
    });
  });
});

describe("<SettingsPage /> 上下文密度", () => {
  it("列出密度并可清除单条记录", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn((url: string, _init?: RequestInit) => {
      if (url.includes("/setting/token-density/list")) {
        return Promise.resolve(
          jsonOk([
            {
              channel_id: 7,
              channel_name: "opencode-free",
              model: "deepseek-v4.1-flash-free",
              density: 0.87,
              fixed_tokens: 12345,
              sample_count: 2,
              updated_at: "2026-11-19T03:00:00Z",
            },
          ]),
        );
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<SettingsPage />, { wrapper: Wrapper });

    await user.click(screen.getByRole("button", { name: "上下文密度" }));
    expect(
      await screen.findByText("deepseek-v4.1-flash-free"),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("columnheader", { name: "固定开销" }),
    ).toBeInTheDocument();
    expect(screen.getByText("0.8700")).toBeInTheDocument();
    expect(screen.getByText("12,345")).toBeInTheDocument();
    expect(
      screen.getByText(/最多 24 条样本做重复中位数稳健回归/),
    ).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "清除" }));
    await user.click(screen.getByRole("button", { name: "再次点击确认" }));

    await waitFor(() => {
      expect(
        fetchMock.mock.calls.some(
          ([url, init]) =>
            String(url).includes("/setting/token-density/delete") &&
            init?.method === "POST",
        ),
      ).toBe(true);
    });
  });
});

describe("<SettingsPage /> 开关可访问名", () => {
  it("对话留存与转换追踪开关有可读名称", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(jsonOk(null))));
    render(<SettingsPage />, { wrapper: Wrapper });

    await user.click(screen.getByRole("button", { name: "对话留存" }));
    expect(
      await screen.findByRole("switch", { name: "启用对话留存" }),
    ).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "转换追踪" }));
    expect(
      await screen.findByRole("switch", { name: "启用转换追踪" }),
    ).toBeInTheDocument();
  });
});

describe("<SettingsPage /> Codex 版本检测", () => {
  it("展示版本状态并支持应用最新版本、立即检测与自动同步开关", async () => {
    const user = userEvent.setup();
    const posts: string[] = [];
    let status = {
      current_version: "0.180.0",
      builtin_version: "0.180.0",
      latest_version: "0.181.0",
      applied_version: "",
      checked_at: 1_800_000_000_000,
      last_error: "",
      auto_sync: false,
      update_available: true,
    };
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      const path = String(url);
      if (path.endsWith("/setting/codex-version/apply") && init?.method === "POST") {
        posts.push("apply");
        status = {
          ...status,
          current_version: "0.181.0",
          applied_version: "0.181.0",
          update_available: false,
        };
        return Promise.resolve(jsonOk(status));
      }
      if (path.endsWith("/setting/codex-version/check") && init?.method === "POST") {
        posts.push("check");
        return Promise.resolve(jsonOk(status));
      }
      if (path.endsWith("/setting/codex-version/auto-sync") && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as { enabled: boolean };
        posts.push(`auto-sync:${body.enabled}`);
        status = { ...status, auto_sync: body.enabled };
        return Promise.resolve(jsonOk(status));
      }
      if (path.endsWith("/setting/codex-version")) {
        return Promise.resolve(jsonOk(status));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<SettingsPage />, { wrapper: Wrapper });

    await user.click(screen.getByRole("button", { name: "Codex 版本" }));
    expect(await screen.findByText("发现新版本 0.181.0")).toBeInTheDocument();
    const applyButton = screen.getByRole("button", { name: "应用最新版本" });
    expect(applyButton).toBeEnabled();

    await user.click(applyButton);
    await waitFor(() => expect(posts).toContain("apply"));
    await waitFor(() => expect(applyButton).toBeDisabled());

    await user.click(screen.getByRole("button", { name: "立即检测" }));
    await waitFor(() => expect(posts).toContain("check"));

    const toggle = screen.getByRole("switch", { name: "自动同步 Codex 模板版本" });
    expect(toggle).not.toBeChecked();
    await user.click(toggle);
    await waitFor(() => expect(posts).toContain("auto-sync:true"));
    await waitFor(() => expect(toggle).toBeChecked());
  });

  it("立即检测成功后失效设置列表，返回 Header 模板可见新版本", async () => {
    const user = userEvent.setup();
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 30_000 } },
    });
    let renderedVersion = "0.180.0";
    let listCalls = 0;
    const initialStatus = {
      current_version: "0.180.0",
      builtin_version: "0.180.0",
      latest_version: "0.180.0",
      applied_version: "",
      checked_at: 1_800_000_000_000,
      last_error: "",
      auto_sync: true,
      update_available: false,
    };
    const checkedStatus = {
      ...initialStatus,
      current_version: "0.181.0",
      latest_version: "0.181.0",
      applied_version: "0.181.0",
    };
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      const path = String(url);
      if (
        path.endsWith("/setting/header-templates/secret") &&
        init?.method === "POST"
      ) {
        return Promise.resolve(
          jsonOk({
            value: JSON.stringify([
              {
                name: "codex",
                headers: [
                  {
                    header_key: "user-agent",
                    header_value: `codex-tui/${renderedVersion}`,
                  },
                ],
              },
            ]),
          }),
        );
      }
      if (
        path.endsWith("/setting/list") &&
        (!init?.method || init.method === "GET")
      ) {
        listCalls += 1;
        return Promise.resolve(
          jsonOk([
            {
              key: "header_templates",
              value: JSON.stringify([
                {
                  name: "codex",
                  headers: [
                    {
                      header_key: "user-agent",
                      header_value: "****",
                    },
                  ],
                },
              ]),
            },
          ]),
        );
      }
      if (
        path.endsWith("/setting/codex-version/check") &&
        init?.method === "POST"
      ) {
        renderedVersion = "0.181.0";
        return Promise.resolve(jsonOk(checkedStatus));
      }
      if (path.endsWith("/setting/codex-version")) {
        return Promise.resolve(
          jsonOk(renderedVersion === "0.180.0" ? initialStatus : checkedStatus),
        );
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(
      <Wrapper client={client}>
        <SettingsPage />
      </Wrapper>,
    );

    await user.click(screen.getByRole("button", { name: "Header 模板" }));
    expect(
      await screen.findByDisplayValue("codex-tui/0.180.0"),
    ).toBeInTheDocument();
    expect(listCalls).toBe(1);

    await user.click(screen.getByRole("button", { name: "Codex 版本" }));
    const checkButton = await screen.findByRole("button", {
      name: "立即检测",
    });
    await user.click(checkButton);
    await waitFor(() => expect(renderedVersion).toBe("0.181.0"));
    await waitFor(() => expect(checkButton).not.toBeDisabled());

    await user.click(screen.getByRole("button", { name: "Header 模板" }));
    expect(
      await screen.findByDisplayValue("codex-tui/0.181.0"),
    ).toBeInTheDocument();
    expect(listCalls).toBe(2);
  });

  it("应用、检测与自动同步共用忙碌态，任一提交挂起时其余控件禁用", async () => {
    const user = userEvent.setup();
    let status = {
      current_version: "0.180.0",
      builtin_version: "0.180.0",
      latest_version: "0.181.0",
      applied_version: "",
      checked_at: 1_800_000_000_000,
      last_error: "",
      auto_sync: false,
      update_available: true,
    };
    const pending: Record<string, (response: Response) => void> = {};
    const defer = (name: string) =>
      new Promise<Response>((resolve) => {
        pending[name] = resolve;
      });
    const autoSyncPending = defer("auto");
    const checkPending = defer("check");
    const applyPending = defer("apply");
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      const path = String(url);
      if (
        path.endsWith("/setting/codex-version/auto-sync") &&
        init?.method === "POST"
      ) {
        return autoSyncPending;
      }
      if (
        path.endsWith("/setting/codex-version/check") &&
        init?.method === "POST"
      ) {
        return checkPending;
      }
      if (
        path.endsWith("/setting/codex-version/apply") &&
        init?.method === "POST"
      ) {
        return applyPending;
      }
      if (path.endsWith("/setting/codex-version")) {
        return Promise.resolve(jsonOk(status));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<SettingsPage />, { wrapper: Wrapper });

    await user.click(screen.getByRole("button", { name: "Codex 版本" }));
    expect(await screen.findByText("发现新版本 0.181.0")).toBeInTheDocument();
    const checkButton = screen.getByRole("button", { name: "立即检测" });
    const applyButton = screen.getByRole("button", { name: "应用最新版本" });
    const toggle = screen.getByRole("switch", { name: "自动同步 Codex 模板版本" });

    await user.click(toggle);
    await waitFor(() => expect(toggle).toBeDisabled());
    expect(checkButton).toBeDisabled();
    expect(applyButton).toBeDisabled();
    status = { ...status, auto_sync: true };
    pending.auto!(jsonOk(status));
    await waitFor(() => expect(toggle).toBeChecked());
    await waitFor(() => expect(toggle).not.toBeDisabled());
    expect(checkButton).toBeEnabled();
    expect(applyButton).toBeEnabled();

    await user.click(checkButton);
    await waitFor(() => expect(checkButton).toBeDisabled());
    expect(applyButton).toBeDisabled();
    expect(toggle).toBeDisabled();
    pending.check!(jsonOk(status));
    await waitFor(() => expect(checkButton).not.toBeDisabled());
    expect(applyButton).toBeEnabled();
    expect(toggle).toBeEnabled();

    await user.click(applyButton);
    await waitFor(() => expect(applyButton).toBeDisabled());
    expect(checkButton).toBeDisabled();
    expect(toggle).toBeDisabled();
    status = {
      ...status,
      current_version: "0.181.0",
      applied_version: "0.181.0",
      update_available: false,
    };
    pending.apply!(jsonOk(status));
    await waitFor(() => expect(checkButton).not.toBeDisabled());
    await waitFor(() => expect(toggle).not.toBeDisabled());
    expect(applyButton).toBeDisabled();
  });
});

describe("<SettingsPage /> Header 模板", () => {
  it("列表掩码时从按需接口加载明文，保存提交新明文", async () => {
    const user = userEvent.setup();
    const writes: Array<{ key: string; value: string }> = [];
    const masked = JSON.stringify([
      {
        name: "codex",
        headers: [{ header_key: "x-api-key", header_value: "****" }],
      },
    ]);
    const plain = JSON.stringify([
      {
        name: "codex",
        headers: [{ header_key: "x-api-key", header_value: "real-secret" }],
      },
    ]);
    const secret = vi.fn(() => Promise.resolve(jsonOk({ value: plain })));
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      const path = String(url);
      if (
        path.endsWith("/setting/header-templates/secret") &&
        init?.method === "POST"
      ) {
        return secret();
      }
      if (
        path.endsWith("/setting/list") &&
        (!init?.method || init.method === "GET")
      ) {
        return Promise.resolve(
          jsonOk([{ key: "header_templates", value: masked }]),
        );
      }
      if (path.endsWith("/setting/set") && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as {
          key: string;
          value: string;
        };
        writes.push(body);
        return Promise.resolve(jsonOk({ key: body.key, value: "****" }));
      }
      return Promise.resolve(jsonOk(null));
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<SettingsPage />, { wrapper: Wrapper });

    await user.click(screen.getByRole("button", { name: "Header 模板" }));
    const valueInput = await screen.findByDisplayValue("real-secret");
    expect(secret).toHaveBeenCalledTimes(1);

    await user.clear(valueInput);
    await user.type(valueInput, "new-secret");
    const save = screen.getByRole("button", { name: "保存 Header 模板" });
    await waitFor(() => expect(save).toBeEnabled());
    await user.click(save);

    await waitFor(() => expect(writes).toHaveLength(1));
    expect(writes[0].key).toBe("header_templates");
    expect(writes[0].value).toContain("new-secret");
    expect(writes[0].value).not.toContain("****");
    await waitFor(() => expect(save).toBeDisabled());
  });
});
