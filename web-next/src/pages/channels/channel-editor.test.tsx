import { StrictMode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { toast } from "sonner";
import { api, APIError } from "@/lib/api";
import type { Channel, ChannelTestResult, FetchedModel } from "@/lib/types";
import { DEFAULT_TEST_MESSAGE } from "@/lib/constants";
import { zhCN } from "@/locales/zh-CN";
import { sampleChannel } from "@/test/fixtures/channels";
import { ChannelEditor } from "./channel-editor";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: Error) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function reply(content: string): ChannelTestResult {
  return { model: "gpt-4o", content, latency_ms: 123, prompt_tokens: 2, completion_tokens: 1 };
}

type EditorTarget = Channel | "new" | null;

function mountEditor(initial: EditorTarget = null) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(["setting", "channel_test_message"], { key: "channel_test_message", value: DEFAULT_TEST_MESSAGE });
  const onClose = vi.fn();
  const onSaved = vi.fn();
  const view = (channel: EditorTarget) => (
    <StrictMode>
      <QueryClientProvider client={client}>
        <ChannelEditor channel={channel} onClose={onClose} onSaved={onSaved} />
      </QueryClientProvider>
    </StrictMode>
  );
  const rendered = render(view(initial));
  return {
    ...rendered,
    client,
    onSaved,
    show: (channel: EditorTarget) => rendered.rerender(view(channel)),
  };
}

async function openModels(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByRole("button", { name: "模型 (2)" }));
}

beforeEach(() => {
  vi.spyOn(api, "getSetting").mockResolvedValue({ key: "channel_test_message", value: DEFAULT_TEST_MESSAGE });
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe("渠道编辑器测试结果", () => {
  it.each(["success", "failure"])("从关闭态打开及重开后显示 %s", async (outcome) => {
    const test = vi.spyOn(api, "testChannel");
    if (outcome === "success") test.mockResolvedValue(reply("当前模型回复"));
    else test.mockRejectedValue(new Error("上游拒绝了此密钥"));
    const user = userEvent.setup();
    const editor = mountEditor();
    for (let round = 0; round < 2; round += 1) {
      editor.show(sampleChannel);
      await openModels(user);
      await user.click(screen.getByRole("button", { name: "测试 gpt-4o" }));
      expect(await screen.findByText(outcome === "success" ? "当前模型回复" : "上游拒绝了此密钥")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "测试 gpt-4o" })).toBeEnabled();
      editor.show(null);
    }
    expect(test).toHaveBeenCalledTimes(2);
    expect(test).toHaveBeenLastCalledWith(sampleChannel.id, "gpt-4o", DEFAULT_TEST_MESSAGE, undefined);
  });

  it.each(["reopen", "switch"])("%s 后旧请求不能覆盖结果或清掉新请求的加载状态", async (action) => {
    const old = deferred<ChannelTestResult>();
    const current = deferred<ChannelTestResult>();
    vi.spyOn(api, "testChannel").mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise);
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "测试 gpt-4o" }));
    if (action === "reopen") editor.show(null);
    editor.show(action === "switch" ? { ...sampleChannel, id: 2, name: "second-channel" } : sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "测试 gpt-4o" }));
    await act(async () => { old.resolve(reply("过期结果")); });
    expect(screen.queryByText("过期结果")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "测试 gpt-4o" })).toBeDisabled();
    await act(async () => { current.resolve(reply("本轮结果")); });
    expect(await screen.findByText("本轮结果")).toBeInTheDocument();
  });

  it("切换密钥后丢弃旧密钥的失败结果", async () => {
    const old = deferred<ChannelTestResult>();
    const current = deferred<ChannelTestResult>();
    const test = vi.spyOn(api, "testChannel").mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise);
    const user = userEvent.setup();
    mountEditor({ ...sampleChannel, keys: [...sampleChannel.keys, { id: "k2", key: "", key_masked: "...EFGH", remark: "备用" }] });
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "测试 gpt-4o" }));
    await user.selectOptions(screen.getByRole("combobox", { name: "按模型测试使用的密钥" }), "k2");
    await user.click(screen.getByRole("button", { name: "测试 gpt-4o" }));
    await act(async () => { old.reject(new Error("旧密钥的错误")); });
    expect(screen.queryByText("旧密钥的错误")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "测试 gpt-4o" })).toBeDisabled();
    expect(test).toHaveBeenLastCalledWith(sampleChannel.id, "gpt-4o", DEFAULT_TEST_MESSAGE, "k2");
    await act(async () => { current.resolve(reply("备用密钥结果")); });
    expect(await screen.findByText("备用密钥结果")).toBeInTheDocument();
  });

  it("旧批次结束不会继续派发或清掉新批次状态", async () => {
    const old = Array.from({ length: 4 }, () => deferred<ChannelTestResult>());
    const current = Array.from({ length: 2 }, () => deferred<ChannelTestResult>());
    const test = vi.spyOn(api, "testChannel");
    for (const task of [...old, ...current]) test.mockReturnValueOnce(task.promise);
    const user = userEvent.setup();
    const channel = {
      ...sampleChannel,
      models: Array.from({ length: 5 }, (_, index) => ({ ...sampleChannel.models[0], id: 200 + index, name: `m${index}` })),
    };
    const editor = mountEditor(channel);
    await user.click(screen.getByRole("button", { name: "模型 (5)" }));
    await user.click(screen.getByRole("button", { name: "全部测试" }));
    expect(test).toHaveBeenCalledTimes(4);
    editor.show(null);
    editor.show(sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "全部测试" }));
    await act(async () => { for (const task of old) task.resolve(reply("旧批次")); });
    expect(test).toHaveBeenCalledTimes(6);
    expect(screen.getByRole("button", { name: "全部测试" })).toBeDisabled();
    expect(screen.queryByText("旧批次")).not.toBeInTheDocument();
    await act(async () => { for (const task of current) task.resolve(reply("新批次")); });
    await waitFor(() => expect(screen.getByRole("button", { name: "全部测试" })).toBeEnabled());
  });

  it("成功但没有文本时显示说明", async () => {
    vi.spyOn(api, "testChannel").mockResolvedValue(reply(""));
    const user = userEvent.setup();
    mountEditor(sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "测试 gpt-4o" }));
    expect(await screen.findByText(zhCN.channelTest.emptyContent)).toBeInTheDocument();
  });

  it("逐密钥测试使用自定义消息且重开后允许立即开始新测试", async () => {
    const old = deferred<Awaited<ReturnType<typeof api.testChannelKeys>>>();
    const test = vi.spyOn(api, "testChannelKeys").mockReturnValueOnce(old.promise).mockResolvedValueOnce([
      { key_id: "k1", label: "#1", ok: true, content: "新密钥结果", elapsed_ms: 10 },
    ]);
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);
    editor.client.setQueryData(["setting", "channel_test_message"], { key: "channel_test_message", value: "自定义问题" });
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "按密钥测试 (1)" }));
    editor.show(null);
    editor.show(sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "按密钥测试 (1)" }));
    expect(await screen.findByText("新密钥结果")).toBeInTheDocument();
    await act(async () => {
      old.resolve([{ key_id: "k1", label: "#1", ok: false, error: "旧密钥批次错误", elapsed_ms: 20 }]);
    });
    expect(screen.queryByText("旧密钥批次错误")).not.toBeInTheDocument();
    expect(test).toHaveBeenLastCalledWith(sampleChannel.id, "gpt-4o", "自定义问题");
  });
});

describe("渠道编辑器拉取与保存", () => {
  async function fillNewChannel(user: ReturnType<typeof userEvent.setup>, name: string) {
    await user.type(screen.getByPlaceholderText("例如：OpenAI-Production"), name);
    await user.type(screen.getByPlaceholderText("https://api.example.com/v1"), "https://example.com");
  }

  it.each(["成功", "失败"])("取消后重开新建渠道，旧自动拉取%s都不创建渠道", async (outcome) => {
    const old = deferred<FetchedModel[]>();
    const fetchModels = vi.spyOn(api, "fetchModels").mockReturnValueOnce(old.promise);
    const create = vi.spyOn(api, "createChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    const editor = mountEditor("new");
    await fillNewChannel(user, "first");
    await user.click(screen.getByRole("button", { name: "保存" }));
    expect(fetchModels).toHaveBeenCalledTimes(1);
    await user.click(screen.getByRole("button", { name: "取消" }));
    editor.show(null);
    editor.show("new");
    await fillNewChannel(user, "second");
    expect(screen.getByRole("button", { name: "保存" })).toBeEnabled();
    await act(async () => {
      if (outcome === "成功") old.resolve([{ name: "old-model" }]);
      else old.reject(new Error("上游超时"));
    });
    expect(create).not.toHaveBeenCalled();
    expect(screen.getByDisplayValue("second")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "模型 (0)" })).toBeInTheDocument();
  });

  it.each(["成功", "失败"])("自动拉取%s时草稿已变更，保留手动新增的模型并等待重新保存", async (outcome) => {
    const pending = deferred<FetchedModel[]>();
    const fetchModels = vi.spyOn(api, "fetchModels").mockReturnValueOnce(pending.promise);
    const create = vi.spyOn(api, "createChannel").mockResolvedValue(sampleChannel);
    const warning = vi.spyOn(toast, "warning");
    const user = userEvent.setup();
    mountEditor("new");
    await fillNewChannel(user, "draft");
    await user.click(screen.getByRole("button", { name: "保存" }));
    await user.click(screen.getByRole("button", { name: "模型 (0)" }));
    expect(screen.getByRole("button", { name: "拉取" })).toBeDisabled();
    await user.type(screen.getByPlaceholderText(/手动添加模型名/), "manual-model{Enter}");
    await act(async () => {
      if (outcome === "成功") pending.resolve([{ name: "auto-model" }]);
      else pending.reject(new Error("上游不可用"));
    });
    expect(create).not.toHaveBeenCalled();
    expect(warning).toHaveBeenCalledWith(zhCN.channelEditor.draftChanged("auto"));
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));
    expect(fetchModels).toHaveBeenCalledTimes(1);
    expect(create.mock.calls[0][0].models).toEqual([
      { name: "manual-model", id: 0, channel_id: 0, source: "manual" },
    ]);
  });

  it.each(["成功", "空列表", "失败"])("未修改草稿时按自动拉取结果创建一次渠道，拉取%s", async (outcome) => {
    const fetchModels = vi.spyOn(api, "fetchModels");
    if (outcome === "失败") fetchModels.mockRejectedValueOnce(new Error("上游不可用"));
    else fetchModels.mockResolvedValueOnce(outcome === "成功" ? [{ name: "a" }, { name: "a" }] : []);
    const create = vi.spyOn(api, "createChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    const editor = mountEditor("new");
    await fillNewChannel(user, "draft");
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(editor.onSaved).toHaveBeenCalledTimes(1));
    expect(create).toHaveBeenCalledTimes(1);
    expect(create.mock.calls[0][0].models.map((m) => m.name)).toEqual(outcome === "成功" ? ["a"] : []);
  });

  it("切换渠道后旧手动拉取不能打开选择器或结束新请求", async () => {
    const old = deferred<FetchedModel[]>();
    const current = deferred<FetchedModel[]>();
    vi.spyOn(api, "fetchModels").mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise);
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "拉取" }));
    const second = { ...sampleChannel, id: 2, name: "second" };
    editor.show(second);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "拉取" }));
    editor.show({ ...second, enabled: false });
    await act(async () => { old.resolve([{ name: "old-model" }]); });
    expect(screen.queryByText("old-model")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "拉取" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "保存" })).toBeDisabled();
    await act(async () => { current.resolve([{ name: "new-model" }]); });
    expect(await screen.findByText("new-model")).toBeInTheDocument();
  });

  it("手动拉取中修改地址，旧地址返回的模型不能进入选择器", async () => {
    const pending = deferred<FetchedModel[]>();
    vi.spyOn(api, "fetchModels").mockReturnValueOnce(pending.promise);
    const warning = vi.spyOn(toast, "warning");
    const user = userEvent.setup();
    mountEditor(sampleChannel);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "拉取" }));
    await user.click(screen.getByRole("button", { name: "凭据" }));
    await user.type(screen.getByDisplayValue(sampleChannel.base_url), "/v1");
    await act(async () => { pending.resolve([{ name: "old-model" }]); });
    expect(warning).toHaveBeenCalledWith(zhCN.channelEditor.draftChanged("manual"));
    expect(screen.getByDisplayValue(`${sampleChannel.base_url}/v1`)).toBeInTheDocument();
    expect(screen.queryByText("old-model")).not.toBeInTheDocument();
  });

  it("旧保存成功只刷新列表，不关闭重开的同一渠道", async () => {
    const old = deferred<Channel>();
    const update = vi.spyOn(api, "updateChannel").mockReturnValueOnce(old.promise);
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);
    editor.client.setQueryData(["channels"], [sampleChannel]);
    await user.type(screen.getByDisplayValue(sampleChannel.name), "-first");
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    editor.show(null);
    editor.show(sampleChannel);
    await user.type(screen.getByDisplayValue(sampleChannel.name), "-second");
    await act(async () => { old.resolve({ ...sampleChannel, name: "first" }); });
    await waitFor(() => expect(editor.client.getQueryState(["channels"])?.isInvalidated).toBe(true));
    expect(editor.onSaved).not.toHaveBeenCalled();
    expect(screen.getByDisplayValue(`${sampleChannel.name}-second`)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "保存" })).toBeEnabled();
  });
});

describe("渠道模型集合更新", () => {
  it.each(["手动", "拉取"])("%s重加旧模型沿用原顺序，只能在新增模型间调序", async (method) => {
    const channel = {
      ...sampleChannel,
      models: [{ ...sampleChannel.models[0], context_window: 12345 }, sampleChannel.models[1]],
      model_limits: { "gpt-4o": { context_window: 8192, max_output: 2048 } },
    };
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue(channel);
    vi.spyOn(api, "fetchModels").mockResolvedValue([{ name: " gpt-4o " }]);
    const user = userEvent.setup();
    mountEditor(channel);
    await openModels(user);
    if (method === "手动") {
      await user.click(screen.getByRole("button", { name: "移除 gpt-4o" }));
    } else {
      await user.click(screen.getByRole("checkbox", { name: "选中 gpt-4o" }));
      await user.click(screen.getByRole("button", { name: "删除所选 (1)" }));
    }
    await user.type(screen.getByPlaceholderText(/手动添加模型名/), "first{Enter}second{Enter}");
    if (method === "手动") {
      await user.type(screen.getByPlaceholderText(/手动添加模型名/), "gpt-4o{Enter}");
    } else {
      await user.click(screen.getByRole("button", { name: "拉取" }));
      await user.click(await screen.findByRole("button", { name: /确认添加 \(1\)/ }));
    }
    expect(screen.getByRole("button", { name: "下移 gpt-4o" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "下移 gpt-4o-mini" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "上移 first" })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: "上移 second" }));
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    expect(update.mock.calls[0][0]).not.toHaveProperty("model_limits");
    expect(update.mock.calls[0][0].models).toEqual([
      ...channel.models,
      { id: 0, channel_id: channel.id, name: "second", source: "manual" },
      { id: 0, channel_id: channel.id, name: "first", source: "manual" },
    ]);
  });

  it("未修改模型时不提交 models 全量替换", async () => {
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);
    const name = screen.getByDisplayValue(sampleChannel.name);
    await user.clear(name);
    await user.type(name, "renamed-channel");
    editor.show({
      ...sampleChannel,
      enabled: false,
      sort: 9,
      proxy: true,
      keys: [],
      model_limits: { "gpt-4o": { max_output: 2048 } },
      models: sampleChannel.models.slice(0, 1),
    });
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    const request = update.mock.calls[0][0];
    expect(request).toEqual({ id: sampleChannel.id, name: "renamed-channel" });
  });

  it.each([
    { channel: { ...sampleChannel, key_masked: undefined }, patch: { keys: [] } },
    { channel: { ...sampleChannel, keys: [] }, patch: { key: "" } },
    { channel: sampleChannel, patch: { key: "", keys: [] } },
  ])("删除最后一行显式清空相应密钥字段 $patch", async ({ channel, patch }) => {
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    mountEditor(channel);
    await user.click(screen.getByRole("button", { name: "删除 Key" }));
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(update).toHaveBeenCalledWith({ id: sampleChannel.id, ...patch }));
  });

  it("模型有改动时提交打开时的基线，避免旧草稿覆盖同步结果", async () => {
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);

    await openModels(user);
    await user.click(screen.getByRole("button", { name: "移除 gpt-4o-mini" }));
    editor.show({
      ...sampleChannel,
      models: [
        ...sampleChannel.models,
        { id: 102, channel_id: sampleChannel.id, name: "gpt-4.1", source: "auto" },
      ],
    });
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    const request = update.mock.calls[0][0];
    expect(request.models?.map((model) => model.name)).toEqual(["gpt-4o"]);
    expect(request.models_baseline).toEqual(sampleChannel.models);
  });

  it("模型冲突后刷新渠道列表并保留待核对的草稿", async () => {
    vi.spyOn(api, "updateChannel").mockRejectedValue(new APIError(409, "模型列表已变更", null));
    const user = userEvent.setup();
    const editor = mountEditor(sampleChannel);
    editor.client.setQueryData(["channels"], [sampleChannel]);
    await openModels(user);
    await user.click(screen.getByRole("button", { name: "移除 gpt-4o-mini" }));
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() => expect(editor.client.getQueryState(["channels"])?.isInvalidated).toBe(true));
    expect(screen.getByRole("button", { name: "模型 (1)" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "移除 gpt-4o-mini" })).not.toBeInTheDocument();
  });

  it("清空模型时提交空数组并仅清除已移除模型的限制", async () => {
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue({ ...sampleChannel, models: [] });
    const user = userEvent.setup();
    const editor = mountEditor({
      ...sampleChannel,
      model_limits: { "gpt-4o": { max_output: 2048 }, other: { context_window: 4096 } },
    });
    const affected = [["groups"], ["model-eval", "rank", "list"], ["token-densities"]];
    for (const key of affected) editor.client.setQueryData(key, []);
    await openModels(user);
    for (const model of sampleChannel.models) {
      await user.click(screen.getByRole("button", { name: `移除 ${model.name}` }));
    }
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() => expect(editor.onSaved).toHaveBeenCalledTimes(1));
    for (const key of affected) expect(editor.client.getQueryState(key)?.isInvalidated).toBe(true);
    expect(update.mock.calls[0][0]).toMatchObject({
      models: [],
      models_baseline: sampleChannel.models,
      model_limits: { other: { context_window: 4096 } },
    });
  });
});

describe("渠道请求头模板", () => {
  function templateValue(value: string) {
    return JSON.stringify([
      { name: "codex", headers: [{ header_key: "X-Api-Key", header_value: value }] },
    ]);
  }

  function mountTemplateEditor(channel = sampleChannel) {
    const editor = mountEditor(channel);
    editor.client.setQueryData(["settings", "list"], [
      { key: "header_templates", value: templateValue("****") },
    ]);
    return editor;
  }

  async function applyTemplate(user: ReturnType<typeof userEvent.setup>) {
    await user.click(screen.getByRole("button", { name: "高级" }));
    await user.selectOptions(
      screen.getByRole("combobox", { name: "选择 Header 模板" }),
      "codex",
    );
    await user.click(screen.getByRole("button", { name: "一键填充" }));
  }

  it("模板头值已掩码时按需取回明文再填充", async () => {
    mountTemplateEditor();
    const reveal = vi.spyOn(api, "getHeaderTemplateSecret").mockResolvedValue(templateValue("real-secret"));
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    await applyTemplate(user);

    expect(await screen.findByDisplayValue("real-secret")).toBeInTheDocument();
    expect(reveal).toHaveBeenCalledTimes(1);
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    expect(update.mock.calls[0][0].custom_header).toEqual([
      { header_key: "X-Api-Key", header_value: "real-secret" },
    ]);
  });

  it("取回明文期间编辑不重名的请求头，保留手动编辑并丢弃模板结果", async () => {
    const pending = deferred<string>();
    const reveal = vi.spyOn(api, "getHeaderTemplateSecret").mockReturnValueOnce(pending.promise);
    const update = vi.spyOn(api, "updateChannel").mockResolvedValue(sampleChannel);
    const user = userEvent.setup();
    mountTemplateEditor({
      ...sampleChannel,
      custom_header: [{ header_key: "X-Manual", header_value: "before" }],
    });
    await applyTemplate(user);
    expect(reveal).toHaveBeenCalledTimes(1);
    await user.type(screen.getByDisplayValue("before"), "-edited");
    await act(async () => { pending.resolve(templateValue("stale-secret")); });

    expect(screen.getByDisplayValue("before-edited")).toBeInTheDocument();
    expect(screen.queryByDisplayValue("stale-secret")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    expect(update.mock.calls[0][0].custom_header).toEqual([
      { header_key: "X-Manual", header_value: "before-edited" },
    ]);
  });

  it("重复点击一键填充，仅最新一次应用可以回填", async () => {
    const old = deferred<string>();
    const current = deferred<string>();
    const reveal = vi.spyOn(api, "getHeaderTemplateSecret")
      .mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise);
    const user = userEvent.setup();
    mountTemplateEditor();
    await applyTemplate(user);
    await user.click(screen.getByRole("button", { name: "一键填充" }));
    expect(reveal).toHaveBeenCalledTimes(2);

    await act(async () => { old.resolve(templateValue("stale-secret")); });
    expect(screen.queryByDisplayValue("stale-secret")).not.toBeInTheDocument();
    await act(async () => { current.resolve(templateValue("current-secret")); });
    expect(screen.getByDisplayValue("current-secret")).toBeInTheDocument();
  });

  it.each(["成功", "失败"])("关闭后重开渠道，旧明文请求%s都不会提示结果", async (outcome) => {
    const old = deferred<string>();
    vi.spyOn(api, "getHeaderTemplateSecret").mockReturnValueOnce(old.promise);
    const success = vi.spyOn(toast, "success");
    const error = vi.spyOn(toast, "error");
    const user = userEvent.setup();
    const editor = mountTemplateEditor();
    await applyTemplate(user);
    await user.click(screen.getByRole("button", { name: "取消" }));
    editor.show(null);
    editor.show(sampleChannel);
    await user.click(screen.getByRole("button", { name: "高级" }));
    await act(async () => {
      if (outcome === "成功") old.resolve(templateValue("stale-secret"));
      else old.reject(new Error("旧请求失败"));
    });

    expect(screen.queryByDisplayValue("stale-secret")).not.toBeInTheDocument();
    expect(success).not.toHaveBeenCalled();
    expect(error).not.toHaveBeenCalled();
  });
});
