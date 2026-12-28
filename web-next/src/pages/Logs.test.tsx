import { describe, expect, it, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import LogsPage from "./Logs";
import { formatDuration, formatElapsedWithFirst } from "@/lib/utils";
import { ThemeProvider } from "@/components/layout/ThemeProvider";

// jsdom 无真实布局，@tanstack/react-virtual 测不出容器高度、恒渲染 0 行，
// 追踪 Sheet 无法经「行点击」打开。单测把虚拟化器 mock 成全量渲染；
// 行级虚拟化/滚动语义仍由 e2e/axe（真实 Chromium）覆盖。
vi.mock("@tanstack/react-virtual", () => ({
  useVirtualizer: (opts: { count: number; estimateSize?: () => number }) => {
    const rowHeight = opts.estimateSize?.() ?? 44;
    return {
      getTotalSize: () => opts.count * rowHeight,
      getVirtualItems: () =>
        Array.from({ length: opts.count }, (_, index) => ({
          index,
          start: index * rowHeight,
          size: rowHeight,
          key: index,
        })),
      measureElement: () => {},
    };
  },
}));

const STORAGE_KEY = "nv-auth";

function Wrapper({ children }: { children: React.ReactNode }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return (
    <ThemeProvider>
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          {children}
        </MemoryRouter>
      </QueryClientProvider>
    </ThemeProvider>
  );
}

function makeLog(i: number) {
  const base = Date.now() - i * 1000;
  const startedAt = base;
  // 首字耗时固定 100ms：success/failed（已提交）首字已到达，running（首字未到）不设。
  // duration_ms 为定稿总耗时（毫秒），首字耗时须小于总耗时，故 success 取 110ms 总 / 100ms 首字。
  const isRunning = i % 3 === 2;
  const firstElapsedMs = isRunning ? 0 : 100; // running 首字未到 → 0
  const hasFirstToken = !isRunning;
  // first_token_at 须为 ISO 字符串：首字时点 = 起始时刻 + 首字耗时（毫秒）。
  const firstTokenAt = hasFirstToken
    ? new Date(startedAt + firstElapsedMs).toISOString()
    : undefined;
  return {
    id: i,
    status: i % 3 === 0 ? "failed" : i % 3 === 1 ? "success" : "running",
    started_at: new Date(startedAt).toISOString(),
    first_token_at: firstTokenAt,
    duration_ms: 100 + i * 10,
    model: `gpt-4o-${i}`,
    client_ip: `10.0.0.${i}`,
    api_key: `sk-Nv…${i.toString().padStart(4, "0")}`,
    key_name: `key-${i}`,
    usage: {
      prompt_tokens: 100 + i,
      completion_tokens: 50 + i,
      total_tokens: 150 + i * 2,
    },
    usage_estimated: false,
    round: i % 5,
    target_channel: `channel-${i % 4}`,
    target_model: `gpt-4o-real-${i}`,
    client_format: "openai_chat",
    upstream_type: "openai",
    relay_mode: i % 2 === 0 ? "passthrough" : "converted",
    sending: i % 3 === 2,
    attempts: [],
  };
}

function jsonOk(data: unknown) {
  return new Response(JSON.stringify({ code: 200, message: "success", data }), {
    status: 200,
    headers: { "content-type": "application/json" },
  });
}

function httpError(status: number, message: string) {
  return new Response(JSON.stringify({ code: status, message, data: null }), {
    status,
    headers: { "content-type": "application/json" },
  });
}

function stubDownloadCapture() {
  const blobs: Blob[] = [];
  const anchors: HTMLAnchorElement[] = [];
  const origCreate = URL.createObjectURL;
  const origRevoke = URL.revokeObjectURL;
  const origClick = HTMLAnchorElement.prototype.click;
  URL.createObjectURL = (blob: Blob | MediaSource) => {
    blobs.push(blob as Blob);
    return `blob:mock-${blobs.length}`;
  };
  URL.revokeObjectURL = () => undefined;
  HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
    anchors.push(this);
  };
  return {
    blobs,
    anchors,
    restore() {
      URL.createObjectURL = origCreate;
      URL.revokeObjectURL = origRevoke;
      HTMLAnchorElement.prototype.click = origClick;
    },
  };
}

function setupBasicFetch(
  extra?: (url: string) => Response | Promise<Response> | undefined,
) {
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string) => {
      const hit = extra?.(url);
      if (hit !== undefined) return Promise.resolve(hit);
      if (url.includes("/log/overview")) return Promise.resolve(jsonOk([]));
      if (url.includes("/log/failures")) return Promise.resolve(jsonOk([]));
      if (url.includes("/log/errors")) return Promise.resolve(jsonOk([]));
      if (url.includes("/log/stop-all-state")) {
        return Promise.resolve(jsonOk({ is_stopped: false }));
      }
      if (url.includes("/log/client-stats")) return Promise.resolve(jsonOk([]));
      return Promise.resolve(jsonOk(null));
    }),
  );
}

/**
 * FakeEventSource —— 立即 open 并不接收消息（仅建立连接）
 */
function setupEventSource() {
  const sources: FakeEventSource[] = [];
  class FakeEventSource {
    url: string;
    readyState: 0 | 1 | 2 = 0;
    onmessage: ((e: MessageEvent) => void) | null = null;
    onerror: ((e: Event) => void) | null = null;
    onopen: ((e: Event) => void) | null = null;
    listeners: Record<string, Array<(e: Event) => void>> = {};
    constructor(url: string) {
      this.url = url;
      sources.push(this);
      // 立即 open
      queueMicrotask(() => {
        this.readyState = 1;
        this.onopen?.(new Event("open"));
      });
    }
    addEventListener(name: string, fn: (e: Event) => void) {
      const list = this.listeners[name] ?? [];
      list.push(fn);
      this.listeners[name] = list;
    }
    fireEvent(name: string, data: unknown) {
      const event = new MessageEvent(name, {
        data: JSON.stringify(data),
      });
      this.listeners[name]?.forEach((fn) => fn(event));
    }
    close() {
      this.readyState = 2;
    }
  }
  vi.stubGlobal("EventSource", FakeEventSource as unknown as typeof EventSource);
  return sources;
}

beforeEach(() => {
  localStorage.setItem(
    STORAGE_KEY,
    JSON.stringify({ isAuthenticated: true, username: "admin", mustChangePassword: false }),
  );
});

describe("<LogsPage /> 虚拟化结构", () => {
  it("空数据：grid 容器存在，aria-rowcount=1（表头）", async () => {
    setupBasicFetch();
    setupEventSource();
    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    const grid = await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });
    // grid 含表头行 + 0 条数据行
    expect(grid.getAttribute("aria-rowcount")).toBe("1");
    // 滚动容器存在（高度 min(480px, 60vh) 由真实浏览器渲染；jsdom 的
    // cssstyle 不接受 min()，无法断言 style 属性）
    expect(grid.querySelector(".overflow-auto")).not.toBeNull();
    // 表头与虚拟表体共用同一个横向滚动容器，避免列错位
    const scroller = grid.querySelector(".overflow-auto");
    const headerRow = grid.querySelector('[role="row"][aria-rowindex="1"]');
    expect(scroller?.contains(headerRow)).toBe(true);
    // 表头具备 columnheader 语义（审计 4.18）
    expect(
      grid.querySelectorAll('[role="row"][aria-rowindex="1"] > [role="columnheader"]'),
    ).toHaveLength(9);
  });

  it("SSE 推送 N 条后 grid aria-rowcount 同步（表头 + N 数据行）", async () => {
    setupBasicFetch();
    const sources = setupEventSource();

    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    const grid = await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });

    // SSE onopen 触发后再发消息
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);

    // 模拟 SSE 推送 5 条（用 act 包住 setState 更新避免 React 告警）
    const es = sources[0]!;
    await act(async () => {
      for (let i = 1; i <= 5; i++) {
        es.fireEvent("log", makeLog(i));
      }
    });

    // 等 React 批处理；aria-rowcount 含表头行（1 + 5）。
    // 数据行的 aria-rowindex 依赖虚拟化器真实测量容器高度，jsdom 恒为 0
    // 不渲染行 —— 行级语义由 e2e/axe（真实 Chromium）覆盖。
    await waitFor(() => {
      expect(grid.getAttribute("aria-rowcount")).toBe("6");
    });
  });

  it("阅读位置不在顶部时，新请求顶插保持阅读位置并提示条数", async () => {
    setupBasicFetch();
    const sources = setupEventSource();
    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    const grid = await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);
    const es = sources[0]!;
    await act(async () => {
      for (let i = 1; i <= 5; i++) es.fireEvent("log", makeLog(i));
    });
    await waitFor(() => expect(grid.getAttribute("aria-rowcount")).toBe("6"));

    const scroller = grid.querySelector(".overflow-auto") as HTMLElement;
    scroller.scrollTop = 88;
    fireEvent.scroll(scroller);

    await act(async () => {
      es.fireEvent("log", makeLog(6));
    });

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "有 1 条新请求" })).toBeInTheDocument();
    });
    // 顶插一行后补偿 44px，锚点行仍在原视口位置。
    expect(scroller.scrollTop).toBe(132);
  });
});

describe("<LogsPage /> 实时列表顺序（运行中置顶 + 最新在顶）", () => {
  it("后端快照按 ID 倒序到达时，运行中的请求置顶，其余仍保持最新(大 ID)在顶、旧序向下", async () => {
    setupBasicFetch();
    const sources = setupEventSource();

    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);

    const es = sources[0]!;
    // 模拟后端 OpenRequestStream 快照：按请求 ID 倒序逐条下发（5 → 4 → … → 1）。
    // 回归标：此前前端对新消息直接前插，会把这段倒序快照重排成旧在上新在下。
    await act(async () => {
      for (let i = 5; i >= 1; i--) {
        es.fireEvent("log", makeLog(i));
      }
    });

    const ids = await waitFor(() => {
      const rows = Array.from(
        container.querySelectorAll('[aria-label^="查看请求 #"]'),
      );
      if (rows.length !== 5) throw new Error("rows not yet rendered");
      return rows.map((r) => r.getAttribute("aria-label"));
    });

    // 快照 5→1 中 #5/#2 为 running，应先置顶（ID 倒序：#5 在 #2 前），
    // 其余终态请求紧随其后，仍按 ID 倒序：#4、#3、#1。
    expect(ids).toEqual([
      "查看请求 #5 追踪",
      "查看请求 #2 追踪",
      "查看请求 #4 追踪",
      "查看请求 #3 追踪",
      "查看请求 #1 追踪",
    ]);
  });

  it("命中已有记录时原地更新，行不移动、不重复", async () => {
    setupBasicFetch();
    const sources = setupEventSource();

    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);

    const es = sources[0]!;
    // 先推送最新一条，再推送同 ID 状态更新
    await act(async () => {
      es.fireEvent("log", makeLog(3));
    });
    await act(async () => {
      es.fireEvent("log", makeLog(3)); // 同 ID 更新，行数不变
    });

    const labels = await waitFor(() => {
      const rows = Array.from(container.querySelectorAll('[aria-label^="查看请求 #"]'));
      if (rows.length !== 1) throw new Error("row not yet rendered");
      return rows.map((r) => r.getAttribute("aria-label"));
    });
    expect(labels.length).toBe(1);
    expect(labels[0]).toBe("查看请求 #3 追踪");
  });

  it("代理列：有 proxy_addr 显示「代理」标签，无则显示「直连」", async () => {
    setupBasicFetch();
    const sources = setupEventSource();

    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);

    const es = sources[0]!;
    // 推送两条：一条有代理、一条无代理
    await act(async () => {
      es.fireEvent("log", { ...makeLog(1), proxy_addr: "socks5://***@10.0.0.9:1080" });
      es.fireEvent("log", makeLog(2)); // 无 proxy_addr
    });

    const rows = await waitFor(() => {
      const r = Array.from(container.querySelectorAll('[aria-label^="查看请求 #"]'));
      if (r.length !== 2) throw new Error("rows not yet rendered");
      return r;
    });

    // 行按 ID 降序排列：#2（无代理）在前，#1（有代理）在后
    const row1 = rows[1] as HTMLElement; // #1 有代理
    const row2 = rows[0] as HTMLElement; // #2 无代理

    // 有代理的行应包含「代理」Pill
    expect(within(row1).getByText("代理")).toBeTruthy();
    // 无代理的行应包含「直连」文本
    expect(within(row2).getByText("直连")).toBeTruthy();
  });

  it("实时列表 Tokens 列展示终态输出速度 tok/s", async () => {
    setupBasicFetch();
    const sources = setupEventSource();

    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
      return g;
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);

    const base = makeLog(1);
    await act(async () => {
      sources[0]!.fireEvent("log", {
        ...base,
        first_token_at: new Date(
          Date.parse(base.started_at) + 1000,
        ).toISOString(),
        duration_ms: 2000,
        usage: {
          prompt_tokens: 100,
          completion_tokens: 87,
          total_tokens: 187,
        },
      });
    });

    const row = await waitFor(() => {
      const el = screen.getByLabelText("查看请求 #1 追踪");
      if (!el) throw new Error("row not yet");
      return el;
    });
    expect(within(row).getByText("输出 87.0 tok/s")).toBeTruthy();
  });
});

describe("<LogsPage /> 清空错误日志的范围告知", () => {
  it("确认对话框必须声明清空「全部」（与筛选无关），不得按筛选子集计数表述", async () => {
    setupBasicFetch();
    setupEventSource();
    const { container } = render(<LogsPage />, { wrapper: Wrapper });

    // 切到「错误日志」Tab（Radix Dialog 走 portal，需在 document 上查）
    const errTab = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "错误日志",
    );
    expect(errTab).toBeTruthy();
    fireEvent.click(errTab!);

    const clearBtn = await waitFor(() => {
      const b = Array.from(container.querySelectorAll("button")).find((btn) =>
        btn.textContent?.includes("清空错误日志"),
      );
      if (!b) throw new Error("clear button not yet");
      return b;
    });
    fireEvent.click(clearBtn);

    await waitFor(() => {
      const dialog = document.querySelector('[role="dialog"]');
      if (!dialog) throw new Error("dialog not yet");
      const text = dialog.textContent ?? "";
      // 后端 DELETE /log/errors 无条件清全库（ErrorLogDeleteAll）：
      // 文案必须如实告知「全部 + 与筛选无关」，禁止「当前筛选结果有 N 条」误导
      expect(text).toContain("全部错误日志");
      expect(text).toContain("与当前筛选无关");
      expect(text).not.toContain("当前筛选结果有");
    });
  });
});

describe("formatDuration", () => {
  it("运行中请求按 started_at 派生 elapsed", () => {
    const now = Date.parse("2024-01-01T00:01:30Z");
    const running = {
      status: "running",
      started_at: "2024-01-01T00:00:00Z",
      duration: 0,
      duration_ms: 0,
    } as const;
    expect(formatDuration(running, now)).toBe("正在请求 · 1m30s");
  });

  it("终态请求优先使用 duration_ms", () => {
    const now = Date.parse("2024-01-01T00:01:30Z");
    const finished = {
      status: "success",
      started_at: "2024-01-01T00:00:00Z",
      duration: 1_500_000,
      duration_ms: 1500,
    } as const;
    expect(formatDuration(finished, now)).toBe("1500ms");
  });

  it("started_at 非法时运行中请求仍显示正在请求", () => {
    const running = {
      status: "committed",
      started_at: "not-a-date",
      duration: 0,
      duration_ms: 0,
    } as const;
    expect(formatDuration(running, Date.now())).toBe("正在请求");
  });
});

describe("formatElapsedWithFirst", () => {
  it("运行中请求回退为总耗时展示（与旧 formatDuration 一致，向后兼容）", () => {
    const now = Date.parse("2024-01-01T00:01:30Z");
    const running = {
      status: "running",
      started_at: "2024-01-01T00:00:00Z",
      duration_ms: 0,
    } as const;
    expect(formatElapsedWithFirst(running, now)).toBe("正在请求 · 1m30s");
  });

  it("终态请求展示「首字 · 总耗时」，首字耗时为 0 时回退纯总耗时", () => {
    const now = Date.parse("2024-01-01T00:01:30Z");
    const finished = {
      status: "success",
      started_at: "2024-01-01T00:00:00Z",
      first_token_at: new Date("2024-01-01T00:00:00.100Z").toISOString(),
      duration_ms: 110,
    } as const;
    expect(formatElapsedWithFirst(finished, now)).toBe("首字 100ms · 总耗时 110ms");

    // 旧数据无 first_token_at（首字未到），回退为纯总耗时展示。
    const legacy = {
      status: "failed",
      started_at: "2024-01-01T00:00:00Z",
      duration_ms: 110,
    } as const;
    expect(formatElapsedWithFirst(legacy, now)).toBe("110ms");
  });

  it("committed 未定稿时总耗时从请求到达开始计算，首字耗时仍为 first_token_at - started_at", () => {
    const now = Date.parse("2024-01-01T00:00:01Z"); // 距起始 1s（1000ms）
    const committed = {
      status: "committed",
      started_at: "2024-01-01T00:00:00Z",
      first_token_at: new Date("2024-01-01T00:00:00.100Z").toISOString(),
    } as const;
    // committed：总耗时 = 请求到达 → 当前 = 1000ms；首字耗时 = 100ms。
    expect(formatElapsedWithFirst(committed, now)).toBe("首字 100ms · 总耗时 1s");
  });
});

describe("<LogsPage /> 追踪 Sheet 诊断区块与时间线", () => {
  /** 推送一条实时请求并经行点击打开追踪 Sheet，返回 dialog 元素 */
  async function openTrace(
    log: Record<string, unknown>,
    extra?: (url: string) => Response | Promise<Response> | undefined,
  ) {
    setupBasicFetch(extra);
    const sources = setupEventSource();
    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);
    const es = sources[0]!;
    await act(async () => {
      es.fireEvent("log", log);
    });
    const row = await waitFor(() => {
      const el = screen.getByLabelText(`查看请求 #${(log as { id: number }).id} 追踪`);
      if (!el) throw new Error("row not yet");
      return el;
    });
    fireEvent.click(row);
    return (await waitFor(() => {
      const d = document.querySelector('[role="dialog"]');
      if (!d) throw new Error("dialog not yet");
      return d as HTMLElement;
    })) as HTMLElement;
  }

  it("诊断区块：出口代理、协议链路、透传模式、估算标记一眼可读", async () => {
    const dialog = await openTrace({
      ...makeLog(1),
      relay_mode: "passthrough",
      proxy_addr: "http://10.0.0.9:7897",
      usage_estimated: true,
    });
    expect(within(dialog).getByText("成功")).toBeTruthy();
    // success 终态：首字 100ms · 总耗时 110ms（makeLog 首字固定 100ms，duration_ms=110）
    expect(within(dialog).getByText(/首字 100ms · 总耗时 110ms/)).toBeTruthy();
    expect(within(dialog).getByText(/tokens 101 \/ 51/)).toBeTruthy();
    expect(within(dialog).getByText(/（估算）/)).toBeTruthy();
    expect(within(dialog).getByText("出口代理 http://10.0.0.9:7897")).toBeTruthy();
    expect(within(dialog).getByText("openai_chat → openai")).toBeTruthy();
    expect(within(dialog).getByText("协议透传")).toBeTruthy();
    expect(within(dialog).queryByText("直连（未走代理）")).toBeNull();
  });

  it("诊断区块：无代理显示直连，转换模式且无估算标记", async () => {
    const dialog = await openTrace(makeLog(1));
    expect(within(dialog).getByText("直连（未走代理）")).toBeTruthy();
    expect(within(dialog).getByText("协议转换")).toBeTruthy();
    expect(within(dialog).queryByText("（估算）")).toBeNull();
  });

  it("令牌汇总展示缓存命中量，不展示百分比", async () => {
    const dialog = await openTrace({
      ...makeLog(1),
      usage: {
        prompt_tokens: 101,
        completion_tokens: 51,
        total_tokens: 152,
        prompt_tokens_details: { cached_tokens: 30 },
      },
    });
    expect(within(dialog).getByText(/\/ 缓存 30/)).toBeTruthy();
    expect(within(dialog).queryByText(/\(29\.7%\)/)).toBeNull();
  });

  it("无缓存命中时不展示缓存标记（CacheSuffix 返回 null）", async () => {
    const dialog = await openTrace(makeLog(1));
    expect(within(dialog).getByText(/tokens 101 \/ 51/)).toBeTruthy();
    expect(within(dialog).queryByText(/\/ 缓存/)).toBeNull();
    expect(within(dialog).queryByText(/\(\d+(\.\d+)?%\)/)).toBeNull();
  });

  it("流式进行中详情展示实时输出速度 c/s，非 tok/s", async () => {
    // committed：首字已到、未定稿，按「累计输出字符 / 首字以来耗时」实时折算 c/s。
    const dialog = await openTrace({
      ...makeLog(1),
      status: "committed",
      output_chars: 9000,
    });
    fireEvent.click(within(dialog).getByText("详情"));
    await waitFor(() => {
      expect(within(dialog).getByText(/输出 \d+(\.\d+)? c\/s/)).toBeTruthy();
    });
    expect(within(dialog).queryByText(/tok\/s/)).toBeNull();
  });

  it("终态详情展示 tok/s 而非 c/s", async () => {
    const dialog = await openTrace(makeLog(1));
    fireEvent.click(within(dialog).getByText("详情"));
    await waitFor(() => {
      expect(within(dialog).getByText(/tok\/s/)).toBeTruthy();
    });
    expect(within(dialog).queryByText(/c\/s/)).toBeNull();
  });

  it("时间线：成功尝试三行布局(渠道+模型+密钥/代理/首字+耗时)，失败尝试保持单行", async () => {
    const dialog = await openTrace({
      ...makeLog(1),
      attempts: [
        {
          seq: 1,
          channel_id: 1,
          channel_name: "openai-prod",
          member_id: 1,
          model: "gpt-4o",
          key_label: "#1(主)",
          proxy_addr: "socks5://***@10.0.0.9:1080",
          first_token_ms: 200,
          latency_ms: 1500,
          outcome: "success",
        },
        {
          seq: 2,
          channel_id: 1,
          channel_name: "openai-prod",
          member_id: 2,
          model: "gpt-4o",
          latency_ms: 0,
          outcome: "failed",
          err_class: "timeout",
          err_brief: "上游超时",
        },
      ],
    });
    const ol = dialog.querySelector("ol");
    expect(ol).toBeTruthy();
    const timeline = within(ol as HTMLElement);
    // 成功尝试第一行：渠道 + 模型 + 密钥标签
    expect(timeline.getAllByText("openai-prod").length).toBeGreaterThanOrEqual(1);
    expect(timeline.getAllByText("gpt-4o").length).toBeGreaterThanOrEqual(1);
    expect(timeline.getByText("#1(主)")).toBeTruthy();
    // 成功尝试第二行：代理详情
    expect(timeline.getByText(/代理 socks5:\/\/\*\*\*@10\.0\.0\.9:1080/)).toBeTruthy();
    // 成功尝试第三行：首字 + 总耗时
    expect(timeline.getByText(/首字 200ms · 总耗时 1500ms/)).toBeTruthy();
    // 失败尝试保持单行：0 显示「—」，失败分类与摘要可见
    expect(timeline.getByText("—")).toBeTruthy();
    expect(timeline.getByText("timeout")).toBeTruthy();
    expect(timeline.getByText("上游超时")).toBeTruthy();
  });

  it("时间线：失败尝试展示空完成结构诊断与截断标记", async () => {
    const dialog = await openTrace({
      ...makeLog(3),
      attempts: [
        {
          seq: 1,
          channel_id: 1,
          channel_name: "openai-prod",
          member_id: 1,
          model: "gpt-4o",
          latency_ms: 1200,
          outcome: "failed",
          err_class: "empty_completion",
          err_brief: "upstream completed the response without any output",
          stream_diagnostics: {
            event_types: [
              "response.created",
              "response.output_item.added",
              "response.output_text.done",
              "response.completed",
            ],
            event_types_truncated: true,
            output_item_types: ["message", "function_call"],
            output_item_types_truncated: true,
            output_count: 2,
            usage: { input_tokens: 12, output_tokens: 34, total_tokens: 46 },
          },
        },
      ],
    });
    const diagnostic = within(dialog).getByTestId("attempt-stream-diagnostics");
    expect(
      within(diagnostic).getByText(
        /流事件 response\.created → response\.output_item\.added → response\.output_text\.done → … → response\.completed/,
      ),
    ).toBeTruthy();
    expect(
      within(diagnostic).getByText(
        /输出项类型 message、function_call（类型已截断） · 完成快照输出 2 项 · 用量 输入 12 \/ 输出 34 \/ 合计 46/,
      ),
    ).toBeTruthy();
  });

  it("失败终态在详情直出最后一次失败详情（err_class + err_brief）", async () => {
    const dialog = await openTrace({
      ...makeLog(3),
      attempts: [
        {
          seq: 1,
          channel_id: 1,
          channel_name: "openai-prod",
          member_id: 1,
          model: "gpt-4o",
          latency_ms: 1200,
          outcome: "failed",
          err_class: "upstream_5xx",
          err_brief: "上游返回 502",
        },
        {
          seq: 2,
          channel_id: 1,
          channel_name: "openai-prod",
          member_id: 2,
          model: "gpt-4o",
          latency_ms: 0,
          outcome: "failed",
          err_class: "timeout",
          err_brief: "上游超时",
        },
      ],
    });
    fireEvent.click(within(dialog).getByText("详情"));
    await waitFor(() => {
      const block = within(dialog).getByTestId("failed-detail");
      expect(block).toBeTruthy();
      // 只取最后一次失败（seq 2）的 timeout/上游超时，而非 seq 1 的 upstream_5xx。
      expect(within(block).getByText("timeout")).toBeTruthy();
      expect(within(block).getByText("上游超时")).toBeTruthy();
      expect(within(block).getByText("（第 2 次尝试）")).toBeTruthy();
      expect(within(block).queryByText("上游返回 502")).toBeNull();
    });
  });

  it("时间线：成功尝试无首字时回退纯总耗时，无代理时显示直连", async () => {
    const dialog = await openTrace({
      ...makeLog(1),
      attempts: [
        {
          seq: 1,
          channel_id: 1,
          channel_name: "direct-ch",
          member_id: 1,
          model: "gpt-4o",
          latency_ms: 800,
          outcome: "success",
        },
      ],
    });
    const ol = dialog.querySelector("ol");
    expect(ol).toBeTruthy();
    const timeline = within(ol as HTMLElement);
    // 无 first_token_ms 时回退纯总耗时
    expect(timeline.getByText(/总耗时 800ms/)).toBeTruthy();
    expect(timeline.queryByText(/首字/)).toBeNull();
    // 无代理时显示直连
    expect(timeline.getByText("直连（未走代理）")).toBeTruthy();
  });

  it("终止请求需二次确认后才调用停止接口", async () => {
    const dialog = await openTrace({ ...makeLog(2), sending: true });
    fireEvent.click(within(dialog).getByRole("button", { name: "终止请求" }));

    expect(within(dialog).getByRole("button", { name: "确认终止请求" })).toBeTruthy();
    const fetchMock = vi.mocked(fetch);
    expect(
      fetchMock.mock.calls.some(([url]) => String(url).includes("/stop-request")),
    ).toBe(false);

    fireEvent.click(within(dialog).getByRole("button", { name: "确认终止请求" }));
    await waitFor(() => {
      expect(
        fetchMock.mock.calls.some(([url]) =>
          String(url).includes("/log/2/stop-request"),
        ),
      ).toBe(true);
    });
  });

  it("失败请求错误面板：复制完整诊断 JSON（含 fixed_tokens 与请求/响应体）", async () => {
    const writeTextSpy = vi
      .spyOn(navigator.clipboard, "writeText")
      .mockResolvedValue(undefined);
    try {
      const dialog = await openTrace(
        {
          ...makeLog(3),
          status: "failed",
          error: "upstream 400 context length exceeded",
          class: "upstream_4xx",
          estimated_tokens: 273_100,
          context_window_max: 210_000,
          context_skipped: 0,
          context_fit_state: "disabled",
          attempts: [
            {
              seq: 1,
              channel_id: 7,
              channel_name: "OpenCode Free V2",
              member_id: 11,
              model: "deepseek-v4.1-flash-free",
              latency_ms: 6183,
              outcome: "failed",
              err_class: "upstream_4xx",
              err_brief: "status 400 maximum context length",
              estimated_tokens: 291_708,
              effective_window: 210_000,
              density: 1.068,
              fixed_tokens: 1234,
              density_source: "learned",
              density_samples: 40,
            },
          ],
        },
        (url) => {
          if (url.includes("/log/3/request-body")) {
            return jsonOk(
              '{"model":"deepseek-v4.1-flash-free","messages":[{"role":"user","content":"hi"}]}',
            );
          }
          if (url.includes("/log/3/response-body")) {
            return jsonOk('{"error":{"message":"maximum context length"}}');
          }
          return undefined;
        },
      );
      expect(within(dialog).getByText(/固定 1,234/)).toBeTruthy();
      await waitFor(() => {
        expect(within(dialog).getByText(/"content": "hi"/)).toBeTruthy();
        expect(
          within(dialog).getByText(/"message": "maximum context length"/),
        ).toBeTruthy();
      });

      const fetchMock = vi.mocked(fetch);
      const callsBeforeCopy = fetchMock.mock.calls.length;
      fireEvent.click(
        within(dialog).getByRole("button", { name: "复制请求日志" }),
      );
      await waitFor(() => expect(writeTextSpy).toHaveBeenCalledTimes(1));
      expect(fetchMock.mock.calls.length).toBe(callsBeforeCopy);
      const payload = JSON.parse(String(writeTextSpy.mock.calls[0]?.[0]));
      expect(payload.schema).toBe("novaveil.request-trace.v1");
      expect(typeof payload.exported_at).toBe("string");
      expect(payload.request).toMatchObject({
        id: 3,
        status: "failed",
        error: "upstream 400 context length exceeded",
        class: "upstream_4xx",
        context_fit_state: "disabled",
      });
      expect(payload.request.attempts[0]).toMatchObject({
        channel_name: "OpenCode Free V2",
        estimated_tokens: 291_708,
        effective_window: 210_000,
        density: 1.068,
        fixed_tokens: 1234,
        density_source: "learned",
        density_samples: 40,
      });
      expect(payload.request_body).toContain(
        '"model":"deepseek-v4.1-flash-free"',
      );
      expect(payload.response_body).toContain("maximum context length");
    } finally {
      writeTextSpy.mockRestore();
    }
  });

  it("失败请求导出：占位文案不进入诊断 JSON", async () => {
    const capture = stubDownloadCapture();
    try {
      const dialog = await openTrace(
        {
          ...makeLog(3),
          status: "failed",
          error: "upstream failed",
          class: "upstream_5xx",
        },
        (url) => {
          if (
            url.includes("/log/3/request-body") ||
            url.includes("/log/3/response-body")
          ) {
            return httpError(500, "body unavailable");
          }
          return undefined;
        },
      );
      await waitFor(() => {
        expect(
          within(dialog).getByText("（拉取失败或请求体已截断）"),
        ).toBeTruthy();
        expect(
          within(dialog).getByText("（拉取失败或响应体已截断）"),
        ).toBeTruthy();
      });

      fireEvent.click(
        within(dialog).getByRole("button", { name: "下载请求日志" }),
      );
      await waitFor(() => expect(capture.anchors).toHaveLength(1));
      const payload = JSON.parse(await capture.blobs[0]!.text());
      expect(payload.request_body).toBeNull();
      expect(payload.response_body).toBeNull();
      expect(JSON.stringify(payload)).not.toContain("拉取失败");
    } finally {
      capture.restore();
    }
  });

  it("失败请求导出：刷新得到空串时保留已加载的真实预览", async () => {
    const capture = stubDownloadCapture();
    let requestBodyCalls = 0;
    let responseBodyCalls = 0;
    try {
      const dialog = await openTrace(
        {
          ...makeLog(3),
          status: "failed",
          error: "upstream failed",
          class: "upstream_5xx",
        },
        (url) => {
          if (url.includes("/log/3/request-body")) {
            requestBodyCalls += 1;
            return jsonOk(
              requestBodyCalls === 1 ? '{"model":"loaded"}' : "",
            );
          }
          if (url.includes("/log/3/response-body")) {
            responseBodyCalls += 1;
            return jsonOk(
              responseBodyCalls === 1 ? '{"ok":true}' : "",
            );
          }
          return undefined;
        },
      );
      await waitFor(() => {
        expect(within(dialog).getByText(/"model": "loaded"/)).toBeTruthy();
        expect(within(dialog).getByText(/"ok": true/)).toBeTruthy();
      });

      fireEvent.click(
        within(dialog).getByRole("button", { name: "下载请求日志" }),
      );
      await waitFor(() => expect(capture.anchors).toHaveLength(1));
      const payload = JSON.parse(await capture.blobs[0]!.text());
      expect(requestBodyCalls).toBe(2);
      expect(responseBodyCalls).toBe(2);
      expect(payload.request_body).toBe('{"model":"loaded"}');
      expect(payload.response_body).toBe('{"ok":true}');
    } finally {
      capture.restore();
    }
  });

  it("剪贴板回退：textarea 挂载在当前对话框内并在结束后清理", async () => {
    const writeTextSpy = vi
      .spyOn(navigator.clipboard, "writeText")
      .mockRejectedValue(new Error("clipboard denied"));
    const origExecCommand = document.execCommand;
    let fallbackValue = "";
    let fallbackInsideDialog = false;
    const execCommand = vi.fn(() => {
      const textarea = document.querySelector("textarea");
      fallbackValue = textarea?.value ?? "";
      fallbackInsideDialog =
        textarea?.parentElement?.getAttribute("role") === "dialog";
      return true;
    });
    document.execCommand = execCommand;
    try {
      const dialog = await openTrace(
        {
          ...makeLog(3),
          status: "failed",
          error: "upstream failed",
          class: "upstream_5xx",
        },
        (url) => {
          if (url.includes("/log/3/request-body")) {
            return jsonOk('{"model":"fallback"}');
          }
          if (url.includes("/log/3/response-body")) {
            return jsonOk('{"ok":true}');
          }
          return undefined;
        },
      );
      await waitFor(() => {
        expect(within(dialog).getByText(/"model": "fallback"/)).toBeTruthy();
        expect(within(dialog).getByText(/"ok": true/)).toBeTruthy();
      });

      const copyButton = within(dialog).getByRole("button", {
        name: "复制请求日志",
      });
      copyButton.focus();
      fireEvent.click(copyButton);
      await waitFor(() => expect(execCommand).toHaveBeenCalledOnce());
      await waitFor(() => expect(document.activeElement).toBe(copyButton));
      expect(fallbackInsideDialog).toBe(true);
      expect(dialog.querySelector("textarea")).toBeNull();
      const payload = JSON.parse(fallbackValue);
      expect(payload.request_body).toBe('{"model":"fallback"}');
      expect(payload.request.id).toBe(3);
    } finally {
      document.execCommand = origExecCommand;
      writeTextSpy.mockRestore();
    }
  });

  it("下载导出：切换请求后旧结果不下载也不清除新导出状态", async () => {
    let resolveOldRequest!: (response: Response) => void;
    const oldRequestBody = new Promise<Response>((resolve) => {
      resolveOldRequest = resolve;
    });
    let resolveNewRequest!: (response: Response) => void;
    const newRequestBody = new Promise<Response>((resolve) => {
      resolveNewRequest = resolve;
    });
    let oldBodyCalls = 0;
    let newBodyCalls = 0;
    setupBasicFetch((url) => {
      if (url.includes("/log/3/request-body")) {
        oldBodyCalls += 1;
        return oldBodyCalls === 1
          ? jsonOk('{"content":"old"}')
          : oldRequestBody;
      }
      if (url.includes("/log/3/response-body")) {
        return jsonOk('{"ok":"old"}');
      }
      if (url.includes("/log/6/request-body")) {
        newBodyCalls += 1;
        return newBodyCalls === 1
          ? jsonOk('{"content":"new"}')
          : newRequestBody;
      }
      if (url.includes("/log/6/response-body")) {
        return jsonOk('{"ok":"new"}');
      }
      return undefined;
    });
    const sources = setupEventSource();
    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    await waitFor(() => {
      const g = container.querySelector('[role="grid"]');
      if (!g) throw new Error("grid not yet");
    });
    await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);
    const es = sources[0]!;
    await act(async () => {
      es.fireEvent("log", makeLog(3));
      es.fireEvent("log", makeLog(6));
    });
    const capture = stubDownloadCapture();
    try {
      fireEvent.click(
        await screen.findByLabelText("查看请求 #3 追踪"),
      );
      const oldDialog = await waitFor(() => {
        const d = document.querySelector('[role="dialog"]');
        if (!d) throw new Error("dialog not yet");
        return d as HTMLElement;
      });
      await waitFor(() => {
        expect(within(oldDialog).getByText(/"content": "old"/)).toBeTruthy();
        expect(within(oldDialog).getByText(/"ok": "old"/)).toBeTruthy();
      });
      fireEvent.click(
        within(oldDialog).getByRole("button", { name: "下载请求日志" }),
      );
      await waitFor(() => expect(oldBodyCalls).toBe(2));

      const closeButton = within(oldDialog).getByText("关闭", {
        selector: "button",
      });
      fireEvent.click(closeButton);
      await waitFor(() =>
        expect(screen.queryByRole("dialog")).toBeNull(),
      );

      fireEvent.click(
        screen.getByLabelText("查看请求 #6 追踪"),
      );
      const newDialog = await waitFor(() => {
        const d = document.querySelector('[role="dialog"]');
        if (!d) throw new Error("dialog not yet");
        return d as HTMLElement;
      });
      await waitFor(() => {
        expect(within(newDialog).getByText(/"content": "new"/)).toBeTruthy();
        expect(within(newDialog).getByText(/"ok": "new"/)).toBeTruthy();
      });
      fireEvent.click(
        within(newDialog).getByRole("button", { name: "下载请求日志" }),
      );
      await waitFor(() => expect(newBodyCalls).toBe(2));
      const newDownloadButton = within(newDialog).getByRole("button", {
        name: "下载请求日志",
      });
      expect(newDownloadButton).toBeDisabled();

      await act(async () => {
        resolveOldRequest(jsonOk('{"content":"old-export"}'));
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
      expect(capture.anchors).toHaveLength(0);
      expect(newDownloadButton).toBeDisabled();

      await act(async () => {
        resolveNewRequest(jsonOk('{"content":"new-export"}'));
      });
      await waitFor(() => expect(capture.anchors).toHaveLength(1));
      expect(capture.anchors[0]?.download).toBe("novaveil-request-6.json");
      const payload = JSON.parse(await capture.blobs[0]!.text());
      expect(payload.request.id).toBe(6);
      expect(payload.request_body).toBe('{"content":"new-export"}');
      await waitFor(() => expect(newDownloadButton).toBeEnabled());
    } finally {
      capture.restore();
    }
  });

  it("复制导出：切换请求后旧剪贴板结果不提示也不清除新导出状态", async () => {
    let resolveOldCopy!: () => void;
    const oldCopy = new Promise<void>((resolve) => {
      resolveOldCopy = resolve;
    });
    let resolveNewCopy!: () => void;
    const newCopy = new Promise<void>((resolve) => {
      resolveNewCopy = resolve;
    });
    const writeTextSpy = vi
      .spyOn(navigator.clipboard, "writeText")
      .mockImplementationOnce(() => oldCopy)
      .mockImplementationOnce(() => newCopy);
    const { toast } = await import("sonner");
    const successSpy = vi.spyOn(toast, "success");
    try {
      setupBasicFetch((url) => {
        if (url.includes("/log/3/request-body")) {
          return jsonOk('{"content":"copy-old"}');
        }
        if (url.includes("/log/3/response-body")) {
          return jsonOk('{"ok":"old"}');
        }
        if (url.includes("/log/6/request-body")) {
          return jsonOk('{"content":"copy-new"}');
        }
        if (url.includes("/log/6/response-body")) {
          return jsonOk('{"ok":"new"}');
        }
        return undefined;
      });
      const sources = setupEventSource();
      const { container } = render(<LogsPage />, { wrapper: Wrapper });
      await waitFor(() => {
        const g = container.querySelector('[role="grid"]');
        if (!g) throw new Error("grid not yet");
      });
      await waitFor(() => sources.length > 0 && sources[0]!.readyState !== 0);
      const es = sources[0]!;
      await act(async () => {
        es.fireEvent("log", makeLog(3));
        es.fireEvent("log", makeLog(6));
      });

      fireEvent.click(
        await screen.findByLabelText("查看请求 #3 追踪"),
      );
      const oldDialog = await waitFor(() => {
        const d = document.querySelector('[role="dialog"]');
        if (!d) throw new Error("dialog not yet");
        return d as HTMLElement;
      });
      await waitFor(() => {
        expect(within(oldDialog).getByText(/"content": "copy-old"/)).toBeTruthy();
        expect(within(oldDialog).getByText(/"ok": "old"/)).toBeTruthy();
      });
      fireEvent.click(
        within(oldDialog).getByRole("button", { name: "复制请求日志" }),
      );
      await waitFor(() => expect(writeTextSpy).toHaveBeenCalledTimes(1));

      fireEvent.click(
        within(oldDialog).getByText("关闭", { selector: "button" }),
      );
      await waitFor(() =>
        expect(screen.queryByRole("dialog")).toBeNull(),
      );
      fireEvent.click(
        screen.getByLabelText("查看请求 #6 追踪"),
      );
      const newDialog = await waitFor(() => {
        const d = document.querySelector('[role="dialog"]');
        if (!d) throw new Error("dialog not yet");
        return d as HTMLElement;
      });
      await waitFor(() => {
        expect(within(newDialog).getByText(/"content": "copy-new"/)).toBeTruthy();
        expect(within(newDialog).getByText(/"ok": "new"/)).toBeTruthy();
      });
      const newCopyButton = within(newDialog).getByRole("button", {
        name: "复制请求日志",
      });
      fireEvent.click(newCopyButton);
      await waitFor(() => expect(writeTextSpy).toHaveBeenCalledTimes(2));
      expect(newCopyButton).toBeDisabled();

      await act(async () => {
        resolveOldCopy();
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
      expect(successSpy).not.toHaveBeenCalled();
      expect(newCopyButton).toBeDisabled();

      await act(async () => {
        resolveNewCopy();
      });
      await waitFor(() => expect(successSpy).toHaveBeenCalledTimes(1));
      await waitFor(() => expect(newCopyButton).toBeEnabled());
      const newPayload = JSON.parse(String(writeTextSpy.mock.calls[1]?.[0]));
      expect(newPayload.request.id).toBe(6);
      expect(newPayload.request_body).toBe('{"content":"copy-new"}');
    } finally {
      writeTextSpy.mockRestore();
      successSpy.mockRestore();
    }
  });
});

describe("<LogsPage /> 持久化错误日志导出", () => {
  const sampleError = {
    id: 9,
    created_at: "2026-12-26T14:54:37.000Z",
    model: "gpt-4o",
    channel_name: "OpenCode Free V2 备用1",
    target_model: "deepseek-v4.1-flash-free",
    client_ip: "127.0.0.1",
    err_class: "upstream_4xx",
    err_brief: "status 400 maximum context length",
    err_detail: '{"error":{"message":"maximum context length"}}',
    request_body: '{"model":"gpt-4o","messages":[]}',
  };

  function setupErrorLogFetch() {
    setupEventSource();
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url.includes("/log/errors")) {
          return Promise.resolve(jsonOk([sampleError]));
        }
        if (url.includes("/log/stop-all-state")) {
          return Promise.resolve(jsonOk({ is_stopped: false }));
        }
        return Promise.resolve(jsonOk([]));
      }),
    );
  }

  async function openErrorTab() {
    const { container } = render(<LogsPage />, { wrapper: Wrapper });
    const errTab = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "错误日志",
    );
    expect(errTab).toBeTruthy();
    fireEvent.click(errTab!);
    return screen.findByRole("button", { name: "复制错误日志" });
  }

  it("复制错误日志导出完整 JSON", async () => {
    setupErrorLogFetch();
    const writeTextSpy = vi
      .spyOn(navigator.clipboard, "writeText")
      .mockResolvedValue(undefined);
    try {
      const copyBtn = await openErrorTab();
      fireEvent.click(copyBtn);
      await waitFor(() => expect(writeTextSpy).toHaveBeenCalledTimes(1));
      const payload = JSON.parse(String(writeTextSpy.mock.calls[0]?.[0]));
      expect(payload.schema).toBe("novaveil.error-log.v1");
      expect(payload.error_log).toMatchObject({
        id: 9,
        err_class: "upstream_4xx",
        err_brief: "status 400 maximum context length",
        err_detail: '{"error":{"message":"maximum context length"}}',
        request_body: '{"model":"gpt-4o","messages":[]}',
      });
    } finally {
      writeTextSpy.mockRestore();
    }
  });

  it("下载错误日志使用独立 JSON 文件名并触发浏览器下载", async () => {
    setupErrorLogFetch();
    const origCreate = URL.createObjectURL;
    const origRevoke = URL.revokeObjectURL;
    URL.createObjectURL = () => "blob:mock";
    URL.revokeObjectURL = () => undefined;
    const clicked = { count: 0, anchor: null as HTMLAnchorElement | null };
    const origClick = HTMLAnchorElement.prototype.click;
    HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
      clicked.count += 1;
      clicked.anchor = this;
    };
    try {
      await openErrorTab();
      fireEvent.click(
        screen.getByRole("button", { name: "下载错误日志" }),
      );
      await waitFor(() => expect(clicked.count).toBe(1));
      expect(clicked.anchor?.download).toBe("novaveil-error-9.json");
    } finally {
      URL.createObjectURL = origCreate;
      URL.revokeObjectURL = origRevoke;
      HTMLAnchorElement.prototype.click = origClick;
    }
  });
});
