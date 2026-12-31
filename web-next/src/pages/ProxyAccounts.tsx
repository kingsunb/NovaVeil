/**
 * OpenCode 账号体检页：下拉选择免费档渠道（Free 与 Old 分开记账），展示所选渠道的
 * 体检控制与账号台账。生成即落账长期保存，台账随体检与转发流量实时更新，支持三态
 * 筛选、逐账号删除与一键测试台账（默认只测今日未测试账号）。自动体检按所选渠道单独开关。
 */
import { useEffect, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { UsersRound } from "lucide-react";

import { api } from "@/lib/api";
import type { Channel, ChannelKey } from "@/lib/types";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { ConfirmButton } from "@/components/ui/confirm-button";
import { EmptyState } from "@/components/ui/empty-state";
import { Field } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Pill } from "@/components/ui/pill";
import { QueryErrorBanner } from "@/components/ui/query-error";
import { TableSkeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { zhCN } from "@/locales/zh-CN";

/** 与后端 ocProbe* 常量对齐。 */
const MAX_ACCOUNTS = 30000;
const MAX_CONCURRENCY = 100;
const DEFAULT_COUNT = 1000;
const DEFAULT_CONCURRENCY = 50;
const DEFAULT_MODEL = "deepseek-v4.1-flash-free";
/** 台账分页: 默认每页 100, 可选最大 5000。 */
const LEDGER_PAGE_SIZE_DEFAULT = 100;
const LEDGER_PAGE_SIZE_OPTIONS = [100, 200, 500, 1000, 5000];
/** 轮询后台体检作业的间隔。 */
const PROBE_POLL_INTERVAL_MS = 2000;

interface AccountProbeResult {
  account: string;
  outcome: string;
  status: number;
  detail: string;
  latency_ms: number;
}

interface AccountProbeReport {
  channel_id: number;
  model: string;
  results: AccountProbeResult[];
  summary: { total: number; healthy: number; rejected: number; failed: number };
}

/** 后台体检作业状态。 */
interface AccountProbeJob {
  job_id: string;
  channel_id: number;
  key_id: string;
  model: string;
  state: string;
  total: number;
  probed: number;
  healthy: number;
  rejected: number;
  failed: number;
  message?: string;
  results: AccountProbeResult[];
  summary: { total: number; healthy: number; rejected: number; failed: number };
}

type LedgerFilter = "all" | "usable" | "untested" | "unusable" | "error" | "historic";

function fmtTime(value: string): string {
  if (!value || value.startsWith("0001-")) return "-";
  return new Date(value).toLocaleString();
}

function keyOptionLabel(key: ChannelKey, index: number): string {
  return `#${index + 1}(${key.remark || key.key_masked || key.id})`;
}

function defaultProbeModel(models: Channel["models"] | undefined): string {
  const list = models ?? [];
  if (list.some((model) => model.name === DEFAULT_MODEL)) return DEFAULT_MODEL;
  const chat = list.find(
    (model) => !model.upstream_protocol || model.upstream_protocol === "chat",
  );
  return (chat ?? list[0])?.name ?? "";
}

function outcomeTone(outcome: string): "success" | "danger" | "warning" | "neutral" {
  if (outcome === "healthy") return "success";
  if (outcome === "rejected") return "danger";
  if (outcome === "error") return "warning";
  return "neutral";
}

function outcomeLabel(outcome: string): string {
  if (outcome === "healthy") return zhCN.proxyAccounts.outcomeHealthy;
  if (outcome === "rejected") return zhCN.proxyAccounts.outcomeRejected;
  if (outcome === "error") return zhCN.proxyAccounts.outcomeFailed;
  return outcome;
}

function ledgerStateLabel(state: string): string {
  if (state === "usable") return zhCN.proxyAccounts.stateUsable;
  if (state === "unusable") return zhCN.proxyAccounts.stateUnusable;
  if (state === "error") return zhCN.proxyAccounts.stateError;
  return zhCN.proxyAccounts.stateUntested;
}

function ledgerStateTone(state: string): "success" | "danger" | "warning" | "info" {
  if (state === "usable") return "success";
  if (state === "unusable") return "danger";
  if (state === "error") return "warning";
  return "info";
}

/** 单渠道视图: 生成/体检控制、结果与台账, Free 与 Old 互不混账。 */
function ChannelSection({ channel }: { channel: Channel }) {
  const queryClient = useQueryClient();
  const [count, setCount] = useState(String(DEFAULT_COUNT));
  const [concurrency, setConcurrency] = useState(String(DEFAULT_CONCURRENCY));
  const [modelName, setModelName] = useState(defaultProbeModel(channel.models));
  const [running, setRunning] = useState(false);
  const [report, setReport] = useState<AccountProbeReport | null>(null);
  const [ledgerFilter, setLedgerFilter] = useState<LedgerFilter>("all");
  const [selectedAccounts, setSelectedAccounts] = useState<Set<string>>(new Set());
  const [bulk, setBulk] = useState<{ done: number; total: number } | null>(null);
  const [pageSize, setPageSize] = useState(LEDGER_PAGE_SIZE_DEFAULT);
  const [pageIndex, setPageIndex] = useState(1);
  const channelKeys = Array.isArray(channel.keys) ? channel.keys : [];
  const showKeySelect = !!channel.keyed && channelKeys.length > 0;
  const showCount = !channel.keyed;
  const [keyId, setKeyId] = useState(showKeySelect ? channelKeys[0].id : "");

  const ledgerQuery = useQuery({
    queryKey: ["proxy-accounts", channel.id, keyId, ledgerFilter],
    queryFn: () => api.listProxyAccounts(channel.id, ledgerFilter, keyId || undefined),
  });
  const ledgerItems = ledgerQuery.data?.items ?? [];
  const ledgerTotalPages = Math.max(1, Math.ceil(ledgerItems.length / pageSize));
  const ledgerPage = Math.min(pageIndex, ledgerTotalPages);
  const ledgerPageItems = useMemo(
    () => ledgerItems.slice((ledgerPage - 1) * pageSize, ledgerPage * pageSize),
    [ledgerItems, ledgerPage, pageSize],
  );
  const visibleSelected = ledgerPageItems.filter((item) => selectedAccounts.has(item.account)).length;

  // 数据收缩(删除/筛选变更)时把页码拉回有效范围。
  useEffect(() => {
    if (pageIndex > ledgerTotalPages) setPageIndex(ledgerTotalPages);
  }, [ledgerTotalPages, pageIndex]);

  function changeKey(nextKeyId: string) {
    setKeyId(nextKeyId);
    setReport(null);
    setSelectedAccounts(new Set());
    setPageIndex(1);
  }

  function parseInputs(): { count: number; concurrency: number } | null {
    let parsedCount = 0;
    if (!channel.keyed) {
      parsedCount = Math.floor(Number(count));
      if (!Number.isFinite(parsedCount) || parsedCount < 1 || parsedCount > MAX_ACCOUNTS) {
        toast.error(zhCN.proxyAccounts.countInvalid(MAX_ACCOUNTS));
        return null;
      }
    }
    const parsedConcurrency = Math.floor(Number(concurrency));
    if (
      !Number.isFinite(parsedConcurrency) ||
      parsedConcurrency < 1 ||
      parsedConcurrency > MAX_CONCURRENCY
    ) {
      toast.error(zhCN.proxyAccounts.concurrencyInvalid(MAX_CONCURRENCY));
      return null;
    }
    return { count: parsedCount, concurrency: parsedConcurrency };
  }

  /** 轮询后台体检作业直到结束; 作业超时被取消时返回终态, 不再等待。 */
  async function waitProbeJob(
    jobId: string,
    onProgress?: (job: AccountProbeJob) => void,
  ): Promise<AccountProbeJob> {
    for (;;) {
      const job = await api.getProxyAccountProbeJob(jobId);
      onProgress?.(job);
      if (job.state !== "running") return job;
      await new Promise((resolve) => setTimeout(resolve, PROBE_POLL_INTERVAL_MS));
    }
  }

  async function run() {
    const inputs = parseInputs();
    if (!inputs) return;
    if (channel.keyed && !keyId) {
      toast.error(zhCN.proxyAccounts.keyedNoKey);
      return;
    }
    setRunning(true);
    try {
      const started = await api.probeProxyAccounts({
        channel_id: channel.id,
        key_id: keyId || undefined,
        ...(channel.keyed ? { accounts: [keyId] } : { count: inputs.count }),
        concurrency: inputs.concurrency,
        model: modelName || undefined,
      });
      const job = await waitProbeJob(started.job_id);
      setReport({
        channel_id: job.channel_id,
        model: job.model,
        results: job.results ?? [],
        summary: job.summary,
      });
      await queryClient.invalidateQueries({ queryKey: ["proxy-accounts"] });
      toast.success(
        zhCN.proxyAccounts.runDone(job.summary.healthy, job.summary.rejected, job.summary.failed),
      );
      if (job.state === "cancelled") {
        toast.warning(job.message || zhCN.proxyAccounts.probeCancelled);
      }
    } catch (error) {
      toast.error(error instanceof Error ? error.message : zhCN.proxyAccounts.requestFailed);
    } finally {
      setRunning(false);
    }
  }

  /** 未勾选时默认只测今日未测试账号。 */
  async function runBulkTest() {
    // 勾选测试与生成数量无关, 只校验并发数。
    const parsedConcurrency = Math.floor(Number(concurrency));
    if (
      !Number.isFinite(parsedConcurrency) ||
      parsedConcurrency < 1 ||
      parsedConcurrency > MAX_CONCURRENCY
    ) {
      toast.error(zhCN.proxyAccounts.concurrencyInvalid(MAX_CONCURRENCY));
      return;
    }
    const testingSelected = selectedAccounts.size > 0;
    setBulk({ done: 0, total: 0 });
    try {
      const scope = await api.listProxyAccounts(
        channel.id,
        testingSelected ? "all" : "untested",
        keyId || undefined,
      );
      const ledgerAccounts = (scope.items ?? []).map((item) => item.account);
      const accounts = testingSelected
        ? ledgerAccounts.filter((account) => selectedAccounts.has(account))
        : ledgerAccounts;
      if (accounts.length === 0) {
        toast.info(
          !testingSelected && scope.total > 0
            ? zhCN.proxyAccounts.emptyUntested
            : zhCN.proxyAccounts.emptyLedger,
        );
        setBulk(null);
        return;
      }
      setBulk({ done: 0, total: accounts.length });
      const started = await api.probeProxyAccounts({
        channel_id: channel.id,
        key_id: keyId || undefined,
        accounts,
        concurrency: parsedConcurrency,
        model: modelName || undefined,
      });
      const job = await waitProbeJob(started.job_id, (current) =>
        setBulk({ done: current.probed, total: current.total }),
      );
      setReport({
        channel_id: job.channel_id,
        model: job.model,
        results: job.results ?? [],
        summary: job.summary,
      });
      await queryClient.invalidateQueries({ queryKey: ["proxy-accounts"] });
      setSelectedAccounts(new Set());
      toast.success(
        zhCN.proxyAccounts.runDone(job.summary.healthy, job.summary.rejected, job.summary.failed),
      );
      if (job.state === "cancelled") {
        toast.warning(job.message || zhCN.proxyAccounts.probeCancelled);
      }
    } catch (error) {
      toast.error(error instanceof Error ? error.message : zhCN.proxyAccounts.requestFailed);
    } finally {
      setBulk(null);
    }
  }

  async function deleteAccounts(accounts: string[]) {
    try {
      const result = await api.deleteProxyAccounts(channel.id, accounts, keyId || undefined);
      await queryClient.invalidateQueries({ queryKey: ["proxy-accounts"] });
      // 已删账号同步移出选择集, 避免一键测试再带上。
      setSelectedAccounts((prev) => {
        if (prev.size === 0) return prev;
        const next = new Set(prev);
        for (const account of accounts) next.delete(account);
        return next;
      });
      toast.success(zhCN.proxyAccounts.deleteDone(result.deleted));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : zhCN.proxyAccounts.deleteFailed);
    }
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle>{channel.name}</CardTitle>
        <CardDescription>
          {report ? zhCN.proxyAccounts.modelLabel(report.model) : channel.base_url}
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className={showKeySelect && showCount ? "grid gap-4 md:grid-cols-4" : "grid gap-4 md:grid-cols-3"}>
          {showKeySelect && (
            <Field label={zhCN.proxyAccounts.channelKey} hint={zhCN.proxyAccounts.channelKeyHint}>
              <select
                className="h-9 w-full rounded-md border bg-transparent px-3 text-sm"
                value={keyId}
                onChange={(event) => changeKey(event.target.value)}
                disabled={running || bulk !== null}
              >
                {channelKeys.map((key, index) => (
                  <option key={key.id || index} value={key.id}>
                    {keyOptionLabel(key, index)}
                  </option>
                ))}
              </select>
            </Field>
          )}
          <Field label={zhCN.proxyAccounts.model}>
            <select
              className="h-9 w-full rounded-md border bg-transparent px-3 text-sm"
              value={modelName}
              onChange={(event) => setModelName(event.target.value)}
            >
              {(channel.models ?? []).map((model) => (
                <option key={model.name} value={model.name}>
                  {model.name}
                </option>
              ))}
            </select>
          </Field>
          {showCount && (
            <Field label={zhCN.proxyAccounts.count} hint={zhCN.proxyAccounts.countHint(MAX_ACCOUNTS)}>
              <Input value={count} onChange={(event) => setCount(event.target.value)} inputMode="numeric" />
            </Field>
          )}
          <Field
            label={zhCN.proxyAccounts.concurrency}
            hint={zhCN.proxyAccounts.concurrencyHint(MAX_CONCURRENCY)}
          >
            <Input
              value={concurrency}
              onChange={(event) => setConcurrency(event.target.value)}
              inputMode="numeric"
            />
          </Field>
        </div>
        <div>
          <Button onClick={() => void run()} disabled={running}>
            {running ? zhCN.proxyAccounts.running : zhCN.proxyAccounts.run}
          </Button>
        </div>

        {report && (
          <div className="space-y-3">
            <div className="flex flex-wrap gap-2">
              <Pill tone="success">{zhCN.proxyAccounts.summaryHealthy} {report.summary.healthy}</Pill>
              <Pill tone="danger">{zhCN.proxyAccounts.summaryRejected} {report.summary.rejected}</Pill>
              <Pill tone="warning">{zhCN.proxyAccounts.summaryFailed} {report.summary.failed}</Pill>
            </div>
            <div className="max-h-[26rem] overflow-auto">
              <table className="w-full text-sm">
                <thead className="sticky top-0 z-10 bg-card/90 backdrop-blur-sm">
                  <tr className="border-b text-left text-muted-foreground">
                    <th className="px-2 py-2">{zhCN.proxyAccounts.columnAccount}</th>
                    <th className="px-2 py-2">{zhCN.proxyAccounts.columnOutcome}</th>
                    <th className="px-2 py-2 tabular-nums">{zhCN.proxyAccounts.columnStatus}</th>
                    <th className="px-2 py-2 tabular-nums">{zhCN.proxyAccounts.columnLatency}</th>
                    <th className="px-2 py-2">{zhCN.proxyAccounts.columnDetail}</th>
                  </tr>
                </thead>
                <tbody>
                  {report.results.map((result) => (
                    <tr
                      key={result.account}
                      className="border-b border-border/60 transition-colors last:border-0 hover:bg-surface-subtle/60"
                    >
                      <td className="px-2 py-2 font-mono">{result.account}</td>
                      <td className="px-2 py-2">
                        <Pill tone={outcomeTone(result.outcome)}>{outcomeLabel(result.outcome)}</Pill>
                      </td>
                      <td className="px-2 py-2 tabular-nums">{result.status > 0 ? result.status : "-"}</td>
                      <td className="px-2 py-2 tabular-nums text-muted-foreground">
                        {zhCN.proxyAccounts.latencyMS(result.latency_ms)}
                      </td>
                      <td
                        className="max-w-80 truncate px-2 py-2 text-muted-foreground"
                        title={`${result.detail}｜${zhCN.proxyAccounts.detailHint}`}
                      >
                        {result.detail}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        )}

        <div className="space-y-3 border-t pt-4">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-sm font-medium">{zhCN.proxyAccounts.ledgerTitle}</span>
            {(
              [
                ["all", zhCN.proxyAccounts.filterAll, ledgerQuery.data?.total ?? 0, "neutral"],
                ["usable", zhCN.proxyAccounts.filterUsable, ledgerQuery.data?.usable ?? 0, "success"],
                ["historic", zhCN.proxyAccounts.filterHistoric, ledgerQuery.data?.historic ?? 0, "success"],
                ["untested", zhCN.proxyAccounts.filterUntested, ledgerQuery.data?.untested ?? 0, "info"],
                ["unusable", zhCN.proxyAccounts.filterUnusable, ledgerQuery.data?.unusable ?? 0, "danger"],
                ["error", zhCN.proxyAccounts.filterError, ledgerQuery.data?.probe_error ?? 0, "warning"],
              ] as const
            ).map(([value, label, count, tone]) => (
                <button
                  key={value}
                  type="button"
                  onClick={() => {
                    setLedgerFilter(value);
                    setPageIndex(1);
                  }}
                  className="cursor-pointer transition-transform focus-visible:outline-none active:scale-95"
                >
                <Pill tone={ledgerFilter === value ? tone : "neutral"} dot={false}>
                  {label} {count}
                </Pill>
              </button>
            ))}
            <Button
              size="sm"
              variant="outline"
              className="ml-auto"
              onClick={() => void runBulkTest()}
              disabled={bulk !== null}
            >
              {bulk
                ? zhCN.proxyAccounts.bulkRunning(bulk.done, bulk.total)
                : selectedAccounts.size > 0
                  ? zhCN.proxyAccounts.bulkTestSelected(selectedAccounts.size)
                  : zhCN.proxyAccounts.bulkTest}
            </Button>
            {selectedAccounts.size > 0 && (
              <ConfirmButton
                tone="destructive"
                label={zhCN.proxyAccounts.deleteSelected(selectedAccounts.size)}
                loadingLabel={zhCN.proxyAccounts.deleteFailed}
                onConfirm={() => void deleteAccounts([...selectedAccounts])}
              />
            )}
          </div>
          {ledgerQuery.isLoading ? (
            <TableSkeleton rows={5} />
          ) : ledgerQuery.isError ? (
            <QueryErrorBanner onRetry={() => ledgerQuery.refetch()} />
          ) : ledgerItems.length === 0 ? (
            <EmptyState
              icon={<UsersRound className="size-8" />}
              title={
                ledgerFilter === "all"
                  ? zhCN.proxyAccounts.emptyLedger
                  : "当前筛选下没有账号"
              }
            />
          ) : (
            <div className="max-h-[32rem] overflow-auto">
              <table className="w-full text-sm">
                <thead className="sticky top-0 z-10 bg-card/90 backdrop-blur-sm">
                  <tr className="border-b text-left text-muted-foreground">
                    <th className="px-2 py-2">
                      <input
                        type="checkbox"
                        aria-label={zhCN.proxyAccounts.selectAllVisible}
                        checked={ledgerPageItems.length > 0 && visibleSelected === ledgerPageItems.length}
                        onChange={(event) => {
                          const next = new Set(selectedAccounts);
                          for (const item of ledgerPageItems) {
                            if (event.target.checked) next.add(item.account);
                            else next.delete(item.account);
                          }
                          setSelectedAccounts(next);
                        }}
                      />
                    </th>
                    <th className="px-2 py-2">{zhCN.proxyAccounts.columnAccount}</th>
                    <th className="px-2 py-2">{zhCN.proxyAccounts.columnOutcome}</th>
                    <th className="px-2 py-2 tabular-nums">{zhCN.proxyAccounts.columnRealSuccess}</th>
                    <th className="px-2 py-2 tabular-nums">{zhCN.proxyAccounts.columnRealFailure}</th>
                    <th className="px-2 py-2 tabular-nums">{zhCN.proxyAccounts.columnProbeSuccess}</th>
                    <th className="px-2 py-2 tabular-nums">{zhCN.proxyAccounts.columnSuccessDays}</th>
                    <th className="px-2 py-2">{zhCN.proxyAccounts.columnLastSuccess}</th>
                    <th className="px-2 py-2" />
                  </tr>
                </thead>
                <tbody>
                  {(ledgerPageItems).map((item) => (
                    <tr
                      key={item.account}
                      className="border-b border-border/60 transition-colors last:border-0 hover:bg-surface-subtle/60"
                    >
                      <td className="px-2 py-2">
                        <input
                          type="checkbox"
                          aria-label={`${zhCN.proxyAccounts.selectAccount} ${item.account}`}
                          checked={selectedAccounts.has(item.account)}
                          onChange={(event) => {
                            const next = new Set(selectedAccounts);
                            if (event.target.checked) next.add(item.account);
                            else next.delete(item.account);
                            setSelectedAccounts(next);
                          }}
                        />
                      </td>
                      <td className="px-2 py-2 font-mono">{item.account}</td>
                      <td className="px-2 py-2">
                        <Pill tone={ledgerStateTone(item.state)}>{ledgerStateLabel(item.state)}</Pill>
                        {item.outcome ? (
                          <span className="ml-1 text-xs text-muted-foreground">
                            {outcomeLabel(item.outcome)}·{item.last_probe_status || "-"}{" "}
                            {fmtTime(item.last_probe_at)}
                          </span>
                        ) : (
                          <span className="ml-1 text-xs text-muted-foreground">
                            {zhCN.proxyAccounts.neverProbed}
                          </span>
                        )}
                        {item.cooldown_until && !item.cooldown_until.startsWith("0001-") && (
                          <span className="ml-1 text-xs text-muted-foreground">
                            {zhCN.proxyAccounts.cooldownUntil(fmtTime(item.cooldown_until))}
                          </span>
                        )}
                      </td>
                      <td className="px-2 py-2 tabular-nums">{item.real_success_count}</td>
                      <td className="px-2 py-2 tabular-nums">{item.real_failure_count}</td>
                      <td className="px-2 py-2 tabular-nums">{item.probe_success_count}</td>
                      <td className="px-2 py-2 tabular-nums">{item.success_days}</td>
                      {/* 未成功过的账号不展示最近成功时间(历史脏数据可能带伪造值) */}
                      <td className="px-2 py-2">
                        {item.success_count > 0 ? fmtTime(item.last_success_at) : "-"}
                      </td>
                      <td className="px-2 py-2 text-right">
                        <ConfirmButton onConfirm={() => void deleteAccounts([item.account])} />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {ledgerItems.length > 0 && (
            <div className="flex flex-wrap items-center justify-between gap-2 text-sm text-muted-foreground">
              <div className="flex items-center gap-2">
                <span>{zhCN.proxyAccounts.pageSizeLabel}</span>
                <select
                  className="h-8 rounded-md border bg-transparent px-2 text-sm"
                  aria-label={zhCN.proxyAccounts.pageSizeLabel}
                  value={pageSize}
                  onChange={(event) => {
                    setPageSize(Number(event.target.value));
                    setPageIndex(1);
                  }}
                >
                  {LEDGER_PAGE_SIZE_OPTIONS.map((size) => (
                    <option key={size} value={size}>
                      {size}
                    </option>
                  ))}
                </select>
              </div>
              <div className="flex items-center gap-2">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={ledgerPage <= 1}
                  onClick={() => setPageIndex(ledgerPage - 1)}
                >
                  {zhCN.proxyAccounts.prevPage}
                </Button>
                <span>{zhCN.proxyAccounts.pageOf(ledgerPage, ledgerTotalPages)}</span>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={ledgerPage >= ledgerTotalPages}
                  onClick={() => setPageIndex(ledgerPage + 1)}
                >
                  {zhCN.proxyAccounts.nextPage}
                </Button>
              </div>
            </div>
          )}
        </div>
      </CardContent>
    </Card>
  );
}

export default function ProxyAccountsPage() {
  const queryClient = useQueryClient();
  const channelsQuery = useQuery({ queryKey: ["channels"], queryFn: () => api.listChannels() });
  const eligible = (channelsQuery.data ?? []).filter(
    (channel) =>
      channel.is_free &&
      channel.enabled &&
      channel.opencode_compat &&
      !!channel.channel_proxy &&
      channel.channel_proxy.includes("{account}") &&
      (!channel.keyed || (Array.isArray(channel.keys) && channel.keys.some((key) => !!key.id))) &&
      (channel.base_url?.includes("/zen") || channel.base_url?.includes("/inference")),
  );
  const [selectedChannelId, setSelectedChannelId] = useState<number | null>(null);
  const selectedChannel =
    eligible.find((channel) => channel.id === selectedChannelId) ?? eligible[0] ?? null;
  const [savingAutoProbe, setSavingAutoProbe] = useState(false);

  async function toggleAutoProbe(channel: Channel, enabled: boolean) {
    if (savingAutoProbe) return;
    setSavingAutoProbe(true);
    try {
      const saved = await api.updateChannel({ id: channel.id, auto_probe: enabled });
      queryClient.setQueryData<Channel[]>(["channels"], (previous) =>
        previous ? previous.map((item) => (item.id === saved.id ? saved : item)) : previous,
      );
      toast.success(zhCN.proxyAccounts.autoProbeSaved(channel.name, enabled));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : zhCN.proxyAccounts.autoProbeFailed);
    } finally {
      setSavingAutoProbe(false);
    }
  }

  return (
    <div className="space-y-4 p-4">
      {channelsQuery.isLoading ? (
        <TableSkeleton rows={4} />
      ) : channelsQuery.isError ? (
        <QueryErrorBanner onRetry={() => channelsQuery.refetch()} />
      ) : eligible.length === 0 ? (
        <Card>
          <CardContent>
            <EmptyState
              icon={<UsersRound className="size-8" />}
              title={zhCN.proxyAccounts.eligibleEmpty}
            />
          </CardContent>
        </Card>
      ) : (
        <>
          <Card>
            <CardHeader>
              <CardTitle>{zhCN.proxyAccounts.channel}</CardTitle>
              <CardDescription>{zhCN.proxyAccounts.channelHint}</CardDescription>
            </CardHeader>
            <CardContent className="flex flex-wrap items-center gap-4">
              <Field label={zhCN.proxyAccounts.channel}>
                <select
                  className="h-9 w-full min-w-56 rounded-md border bg-transparent px-3 text-sm"
                  value={selectedChannel?.id ?? ""}
                  onChange={(event) => setSelectedChannelId(Number(event.target.value))}
                >
                  {eligible.map((channel) => (
                    <option key={channel.id} value={channel.id}>
                      {channel.name}
                    </option>
                  ))}
                </select>
              </Field>
              <div className="flex items-center gap-3">
                <Switch
                  checked={selectedChannel?.auto_probe ?? false}
                  onCheckedChange={(checked) => {
                    if (selectedChannel) void toggleAutoProbe(selectedChannel, checked);
                  }}
                  disabled={!selectedChannel || savingAutoProbe}
                  aria-label={zhCN.proxyAccounts.autoProbeTitle}
                />
                <span className="text-sm">
                  {selectedChannel?.auto_probe
                    ? zhCN.proxyAccounts.autoProbeOn
                    : zhCN.proxyAccounts.autoProbeOff}
                </span>
              </div>
            </CardContent>
          </Card>
          {selectedChannel && <ChannelSection key={selectedChannel.id} channel={selectedChannel} />}
        </>
      )}
    </div>
  );
}
