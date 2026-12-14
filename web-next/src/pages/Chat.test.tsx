import { beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import ChatPage from "./Chat";
import { zhCN } from "@/locales/zh-CN";

const CHAT_SESSION_KEY = "novaveil:chat:current";

function Wrapper({ children }: { children: React.ReactNode }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return (
    <QueryClientProvider client={qc}>
      <MemoryRouter>{children}</MemoryRouter>
    </QueryClientProvider>
  );
}

function jsonOk(data: unknown) {
  return new Response(JSON.stringify({ code: 200, message: "success", data }), {
    status: 200,
    headers: { "content-type": "application/json" },
  });
}

function setScrollMetrics(el: HTMLElement, scrollHeight = 1000, clientHeight = 400) {
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: scrollHeight });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: clientHeight });
}

function seedSession() {
  localStorage.setItem(
    CHAT_SESSION_KEY,
    JSON.stringify({
      groupName: "g1",
      messages: [
        { role: "user", content: "旧消息" },
        { role: "assistant", content: "旧回复" },
      ],
    }),
  );
}

function setupGroupsFetch(stream?: ReadableStream<Uint8Array>) {
  vi.stubGlobal(
    "fetch",
    vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/group/list")) return Promise.resolve(jsonOk([{ id: 1, name: "g1" }]));
      if (stream && url.includes("/chat/completions")) {
        return Promise.resolve(
          new Response(stream, { headers: { "content-type": "text/event-stream" } }),
        );
      }
      return Promise.resolve(jsonOk(null));
    }),
  );
}

function setupChatStream() {
  let streamController!: ReadableStreamDefaultController<Uint8Array>;
  setupGroupsFetch(
    new ReadableStream<Uint8Array>({
      start(controller) {
        streamController = controller;
      },
    }),
  );
  return streamController;
}

describe("<ChatPage /> 滚动跟随与流式消息", () => {
  const scrollTo = vi.fn();

  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem(
      "nv-auth",
      JSON.stringify({ isAuthenticated: true, username: "admin", mustChangePassword: false }),
    );
    seedSession();
    scrollTo.mockReset();
    Object.defineProperty(HTMLElement.prototype, "scrollTo", {
      configurable: true,
      value: scrollTo,
    });
  });

  it("上翻后显示回到底部按钮，点击后立即滚底", async () => {
    setupGroupsFetch();
    const { container } = render(<ChatPage />, { wrapper: Wrapper });
    expect(await screen.findByText("旧回复")).toBeInTheDocument();
    await screen.findByRole("option", { name: "g1" });

    const scroller = container.querySelector("div.overflow-y-auto") as HTMLElement;
    setScrollMetrics(scroller);
    scroller.scrollTop = 200;
    fireEvent.scroll(scroller);

    const jump = await screen.findByRole("button", { name: "回到底部" });
    scrollTo.mockClear();
    fireEvent.click(jump);

    expect(scrollTo).toHaveBeenCalledWith({ top: 1000, behavior: "auto" });
  });

  it("流式增量到达时不把上翻的读者拉回底部", async () => {
    const streamController = setupChatStream();

    const user = userEvent.setup();
    const { container } = render(<ChatPage />, { wrapper: Wrapper });
    expect(await screen.findByText("旧回复")).toBeInTheDocument();
    await screen.findByRole("option", { name: "g1" });

    const scroller = container.querySelector("div.overflow-y-auto") as HTMLElement;
    setScrollMetrics(scroller);

    await user.type(screen.getByRole("textbox", { name: "消息输入" }), "新问题");
    await user.click(screen.getByRole("button", { name: "发送" }));
    expect(await screen.findByRole("button", { name: "停止" })).toBeInTheDocument();

    scroller.scrollTop = 0;
    fireEvent.scroll(scroller);
    await screen.findByRole("button", { name: "回到底部" });
    scrollTo.mockClear();

    await act(async () => {
      streamController.enqueue(
        new TextEncoder().encode(
          'data: {"choices":[{"delta":{"content":"流式回复"}}]}\n\n',
        ),
      );
    });
    expect(await screen.findByText(/流式回复/)).toBeInTheDocument();
    expect(scrollTo).not.toHaveBeenCalled();

    await act(async () => {
      streamController.enqueue(new TextEncoder().encode("data: [DONE]\n\n"));
      streamController.close();
    });
    expect(await screen.findByRole("button", { name: "发送" })).toBeInTheDocument();
    expect(screen.queryByText(zhCN.chat.streamIncomplete)).not.toBeInTheDocument();
  });

  it.each([
    { name: "未换行的内容末帧需保留并报告截断", ending: [], incomplete: true, keepOpen: false },
    { name: "跨分片且未换行的完成标记正常结束", ending: ["\n\ndata: [DO", "NE]"], incomplete: false, keepOpen: false },
    { name: "截断的 JSON 帧不能被完成标记掩盖", ending: ["\n\ndata: {\n\ndata: [DONE]\n\n"], incomplete: true, keepOpen: false },
    { name: "服务端不关流时收到完成标记就中止读取", ending: ["\n\ndata: [DONE]\n\n"], incomplete: false, keepOpen: true },
    { name: "服务端不关流时遇到损坏帧就中止读取", ending: ["\n\ndata: {\n\n"], incomplete: true, keepOpen: true },
  ])("$name", async ({ ending, incomplete, keepOpen }) => {
    const streamController = setupChatStream();
    const user = userEvent.setup();
    render(<ChatPage />, { wrapper: Wrapper });
    await screen.findByRole("option", { name: "g1" });
    await user.type(screen.getByRole("textbox", { name: "消息输入" }), "新问题");
    await user.click(screen.getByRole("button", { name: "发送" }));

    await act(async () => {
      const encoder = new TextEncoder();
      streamController.enqueue(encoder.encode('data: {"choices":[{"delta":{"content":"末帧回复"}}]}'));
      for (const chunk of ending) streamController.enqueue(encoder.encode(chunk));
      if (!keepOpen) streamController.close();
    });

    expect(await screen.findByText("末帧回复")).toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "发送" })).toBeInTheDocument();
    if (keepOpen) {
      const call = vi.mocked(fetch).mock.calls.find(([url]) => String(url).includes("/chat/completions"));
      expect(call?.[1]?.signal?.aborted).toBe(true);
      streamController.close();
    }
    if (incomplete) expect(screen.getByText(zhCN.chat.streamIncomplete)).toBeInTheDocument();
    else expect(screen.queryByText(zhCN.chat.streamIncomplete)).not.toBeInTheDocument();
  });

  it.each([true, false])("新会话忽略旧流的迟到内容和结束状态，旧流完整 %s", async (complete) => {
    const user = userEvent.setup();
    const first = setupChatStream();
    render(<ChatPage />, { wrapper: Wrapper });
    await screen.findByRole("option", { name: "g1" });
    const input = screen.getByRole("textbox", { name: "消息输入" });
    await user.type(input, "第一个问题");
    await user.click(screen.getByRole("button", { name: "发送" }));
    const firstCall = vi.mocked(fetch).mock.calls.find(([url]) => String(url).includes("/chat/completions"));
    await user.click(screen.getByRole("button", { name: "新会话" }));
    expect(firstCall?.[1]?.signal?.aborted).toBe(true);
    expect(input).toBeEnabled();
    const second = setupChatStream();
    await user.type(input, "新问题");
    await user.click(screen.getByRole("button", { name: "发送" }));
    const encoder = new TextEncoder();
    await act(async () => {
      first.enqueue(encoder.encode('data: {"choices":[{"delta":{"content":"迟到的回答"}}]}\n\n'));
      if (complete) first.enqueue(encoder.encode("data: [DONE]\n\n"));
      first.close();
    });
    expect(screen.queryByText(/迟到的回答/)).not.toBeInTheDocument();
    expect(screen.queryByText(zhCN.chat.streamIncomplete)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "停止" })).toBeInTheDocument();
    await act(async () => {
      second.enqueue(encoder.encode('data: {"choices":[{"delta":{"content":[{"type":"text","text":"新"},{"type":"text","text":"回答"}]}}]}\n\ndata: [DONE]\n\n'));
      second.close();
    });
    expect(await screen.findByText("新回答")).toBeInTheDocument();
    expect(input).toBeEnabled();
  });

  it("取消后才读完的旧错误响应不会清空新会话", async () => {
    const user = userEvent.setup();
    setupGroupsFetch();
    render(<ChatPage />, { wrapper: Wrapper });
    await screen.findByRole("option", { name: "g1" });
    let finishError!: (body: string) => void;
    const response = new Response(null, { status: 401 });
    vi.spyOn(response, "text").mockReturnValue(new Promise<string>((resolve) => {
      finishError = resolve;
    }));
    vi.mocked(fetch).mockResolvedValueOnce(response);
    const input = screen.getByRole("textbox", { name: "消息输入" });
    await user.type(input, "旧问题");
    await user.click(screen.getByRole("button", { name: "发送" }));
    expect(response.text).toHaveBeenCalledOnce();
    await user.click(screen.getByRole("button", { name: "新会话" }));
    const current = setupChatStream();
    await user.type(input, "新问题");
    await user.click(screen.getByRole("button", { name: "发送" }));
    await act(async () => { finishError('{"message":"旧错误"}'); });
    expect(screen.getByRole("button", { name: "停止" })).toBeInTheDocument();
    expect(screen.getByText("新问题")).toBeInTheDocument();
    await act(async () => {
      current.enqueue(new TextEncoder().encode("data: [DONE]\n\n"));
      current.close();
    });
  });

  it("断流后继续提问时只发送对话内容", async () => {
    const user = userEvent.setup();
    const first = setupChatStream();
    render(<ChatPage />, { wrapper: Wrapper });
    await screen.findByRole("option", { name: "g1" });
    const input = screen.getByRole("textbox", { name: "消息输入" });
    await user.type(input, "新问题");
    await user.click(screen.getByRole("button", { name: "发送" }));
    await act(async () => {
      first.enqueue(new TextEncoder().encode('data: {"choices":[{"delta":{"content":"部分回答"}}]}\n\n'));
      first.close();
    });
    expect(await screen.findByText(zhCN.chat.streamIncomplete)).toBeInTheDocument();

    const second = setupChatStream();
    await user.type(input, "继续");
    await user.click(screen.getByRole("button", { name: "发送" }));
    const call = vi.mocked(fetch).mock.calls.find(([url]) => String(url).includes("/chat/completions"));
    expect(JSON.parse(String(call?.[1]?.body)).messages).toEqual([
      { role: "user", content: "旧消息" },
      { role: "assistant", content: "旧回复" },
      { role: "user", content: "新问题" },
      { role: "assistant", content: "部分回答" },
      { role: "user", content: "继续" },
    ]);
    await act(async () => {
      second.enqueue(new TextEncoder().encode("data: [DONE]\n\n"));
      second.close();
    });
  });
});
