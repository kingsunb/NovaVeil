/**
 * 与后端 struct json tag 对齐 —— 见 internal/model/ + internal/relay/state.go
 * 字段名一律走下划线；不要用驼峰。
 */

// ============================================================
// 用户
// ============================================================

export interface UserStatus {
  /** 探活/登录成功后回填 Topbar；旧后端可能缺省，调用方需兜底 null。 */
  username?: string;
  must_change_password: boolean;
}

export interface UserLoginRequest {
  username: string;
  password: string;
  /** 勾选「信任此设备」为 true（cookie 持久 24h）；否则为单次会话 cookie。 */
  remember?: boolean;
}

// ============================================================
// 渠道
// ============================================================

export type ChannelProvider =
  | "openai"
  | "openai_responses"
  | "anthropic"
  /** 自定义固定回复：命中即以 fixed_reply 文案合成响应，不对接上游 */
  | "custom";

export type ChannelModelSource = "auto" | "manual";

/**
 * OpenCode 渠道模型行的上游原生协议。
 * 空字符串或字段缺失表示按渠道类型转发，不是错误。
 */
export type ChannelUpstreamProtocol = "" | "chat" | "responses" | "anthropic";

export interface ChannelKey {
  id: string;
  /** 仅前端编辑草稿保存原服务端 ID；不会提交给后端。 */
  original_id?: string;
  /** 明文仅创建/显式导出时返回，列表为空 */
  key?: string;
  /** 展示用掩码，不参与持久化 */
  key_masked?: string;
  /** 备注: 纯展示/管理用途（代理别名由后端按渠道生成，不再占用该字段） */
  remark?: string;
}

export interface ChannelModel {
  id: number;
  channel_id: number;
  name: string;
  source: ChannelModelSource;
  /**
   * 仅 OpenCode 渠道（opencode_compat）使用。
   * 空或缺失表示按渠道类型转发；不要把缺省显示成错误。
   */
  upstream_protocol?: ChannelUpstreamProtocol;
  /** 同步目录窗口(token); 仅展示，不参与路由过滤。 */
  context_window?: number;
  /** 最大输出 token; 0 表示未知。来自 OpenCode 公开目录。 */
  max_output?: number;
  /** 是否支持推理(thinking/reasoning)。来自 OpenCode 公开目录。 */
  reasoning?: boolean;
  /** 是否支持工具调用(function calling)。来自 OpenCode 公开目录。 */
  tool_call?: boolean;
  /** 输入模态, 逗号分隔: text,image,audio,video,pdf; 空表示未知。 */
  input_modalities?: string;
  /** 目录声明的最大思考等级；空表示未声明可选等级。来自 OpenCode 公开目录。 */
  max_reasoning_effort?: string;
}

export interface ChannelModelLimit {
  max_output?: number;
  thinking_level?: string;
  /** 手动上下文窗口；仅 >0 参与路由过滤，0/缺失表示未填。 */
  context_window?: number;
}

export interface CustomHeader {
  header_key: string;
  header_value: string;
}

/**
 * 渠道管理快照（list 返回）：
 *  - key 与 keys[].key 始终为空字符串（明文不外泄）
 *  - key_masked / keys[].key_masked 必填（用于 UI 展示）
 *  - models 是已持久化的渠道模型
 */
export interface Channel {
  id: number;
  name: string;
  type: ChannelProvider;
  enabled: boolean;
  /** 免费渠道分类：内置免费渠道恒为 true，用户/自定义渠道恒为 false。 */
  is_free: boolean;
  /** 是否内置固定渠道：由代码维护，启动时自动补建。 */
  builtin: boolean;
  base_url: string;
  key: string;
  key_masked?: string;
  keys: ChannelKey[];
  models: ChannelModel[];
  /** 固定回复文案；仅 type=custom 渠道生效 */
  fixed_reply: string;
  proxy: boolean;
  auto_sync: boolean;
  /** 是否参与每 24 小时自动体检；按渠道独立开关。 */
  auto_probe: boolean;
  /** 是否注入 opencode 兼容请求头（x-opencode-session，会话级稳定 UUID）。 */
  opencode_compat: boolean;
  /** 密钥型免费渠道：无内置 public Key；配置 {account} 代理后按 Key 分池。 */
  keyed?: boolean;
  custom_header: CustomHeader[];
  param_override?: string;
  channel_proxy?: string;
  match_regex?: string;
  /** key -> limits；后端 JSON 序列化 */
  model_limits: Record<string, ChannelModelLimit>;
  tags: string[];
  sort: number;
  rate_limit_rpm: number;
  max_concurrent: number;
  /** 完全渠道透传: 启用后任意客户端协议均原样透传至上游, 不经协议转换。 */
  pass_through_body_enabled: boolean;
}

export interface ChannelUpdateRequest {
  id: number;
  name?: string;
  type?: ChannelProvider;
  enabled?: boolean;
  base_url?: string;
  key?: string;
  keys?: ChannelKey[];
  models?: ChannelModel[];
  /** 打开编辑器时的模型快照 */
  models_baseline?: ChannelModel[];
  fixed_reply?: string;
  proxy?: boolean;
  auto_sync?: boolean;
  auto_probe?: boolean;
  custom_header?: CustomHeader[];
  channel_proxy?: string;
  param_override?: string;
  match_regex?: string;
  model_limits?: Record<string, ChannelModelLimit>;
  tags?: string[];
  sort?: number;
  rate_limit_rpm?: number;
  max_concurrent?: number;
  /** 完全渠道透传开关; nil 表示不修改。 */
  pass_through_body_enabled?: boolean;
}

/** 前端统一的单模型测试结果；后端原始字段 elapsed_ms 会在 api 层归一化为 latency_ms。 */
/**
 * 单模型测试结果（与后端 relay.ChannelTestResult 严格对齐）。
 * 失败不走 200+ok:false，而是 HTTP 5xx + 信封 message，由调用方 catch 处理；
 * latency_ms 由后端 elapsed_ms 归一化而来。
 */
export interface ChannelTestResult {
  model: string;
  content: string;
  latency_ms: number;
  prompt_tokens: number;
  completion_tokens: number;
  /** 分组测试时标识分组成员来源（渠道名），单渠道测试为空。 */
  channel_name?: string;
  /** 分组测试时标识分组成员的模型名（可能与 model 不同），单渠道测试为空。 */
  target_model?: string;
  /** 分组测试时的中继方式：passthrough 透传 / converted 转换。 */
  relay_mode?: "passthrough" | "converted";
}

/** 分组测试结果条目（与后端 relay.GroupTestResult 对齐）。 */
export interface GroupTestResult {
  /** 分组成员引用的渠道名。 */
  channel_name: string;
  /** 分组成员引用的上游模型名。 */
  model: string;
  /** 测试状态：pending/ok/fail。 */
  status: "ok" | "fail";
  /** 模型回复文本（成功时）。 */
  content?: string;
  /** 端到端耗时毫秒。 */
  latency_ms: number;
  /** 失败原因。 */
  error?: string;
  /** 中继方式。 */
  relay_mode?: "passthrough" | "converted";
}

/** 渠道导入结果（与后端 channelImportResult 对齐）。 */
export interface ChannelImportResult {
  /** 成功创建的渠道数。 */
  success: number;
  /** 失败的渠道数。 */
  failed: number;
  /** 逐条失败原因（渠道名 + 错误描述）。 */
  errors: string[];
}

/** 逐密钥测试的单 Key 结果（与后端 relay.ChannelKeyTestResult 对齐）。 */
export interface ChannelKeyTestResult {
  /** 密钥稳定标识；旧式单 Key 渠道为空串。 */
  key_id: string;
  /** 面板展示标签："#序号(备注/ID)"。 */
  label: string;
  /** 上游是否成功返回回复。 */
  ok: boolean;
  /** 成功时的回复摘要。 */
  content?: string;
  /** 失败原因（上游错误原文/超时等）。 */
  error?: string;
  /** 端到端耗时毫秒。 */
  elapsed_ms: number;
}

export interface FetchedModel {
  name: string;
  capabilities?: string[];
}

// ============================================================
// 分组
// ============================================================

export type GroupMode = "manual" | "failover";

export interface GroupRelayConfig {
  member_max_attempts: number;
  member_infra_max_retries: number;
  /** 成员重试间隔秒数，支持非负小数；0 表示不等待直接重试。 */
  member_retry_interval_seconds: number;
  member_non_stream_response_timeout_seconds: number;
  member_stream_first_event_timeout_seconds: number;
  member_stream_idle_timeout_seconds: number;
  member_stream_max_bytes: number;
  member_stream_max_events: number;
  member_cooldown_seconds: number;
  member_affinity_seconds: number;
  max_request_rounds: number;
  max_request_seconds: number;
  session_sticky_enabled: boolean;
  session_sticky_seconds: number;
  cooldown_backoff_multiplier: number;
  cooldown_max_seconds: number;
  all_cooldown_retry_base_seconds: number;
  all_cooldown_retry_max_seconds: number;
  background_probe_enabled: boolean;
  background_probe_interval_seconds: number;
  /** 是否启用请求触发的半开探测，默认 false；关闭时由真实业务请求直接恢复。 */
  request_probe_enabled: boolean;
  emergency_item_id: number;
  prefer_passthrough: boolean;
  /** 是否对本分组启用请求脱敏，默认 false；须同时全局 enabled=true 才生效。 */
  mask_enabled?: boolean;
  /** 是否启用自动匹配：以分组名称为关键词，自动将名称包含该关键词的渠道模型加入分组成员。 */
  auto_match_models: boolean;
  /** 是否把响应里的模型名改写回客户端请求的分组名，避免聚合分组透传真实上游模型名，默认 false。 */
  echo_response_model: boolean;
  /** 是否按手动窗口跳过装不下的成员，默认 false；同步窗口仅展示，未填手动窗口时照常尝试。 */
  context_fit_enabled: boolean;
  /** 是否拒绝标题类轻请求（无工具、含标题提示词；系统指令不限条数），默认 false。 */
  reject_title_requests: boolean;
}

/**
 * 新分组的 Relay 默认配置，与后端 internal/model/group.go 的
 * DefaultGroupRelayConfig 保持一致（failover-first 调优版：
 * member_retry_interval_seconds=2、member_stream_first_event_timeout_seconds=60）。
 * 后端调整默认值时需同步这里，否则新建分组与后端预期漂移。
 */
export const DEFAULT_GROUP_RELAY_CONFIG: GroupRelayConfig = {
  member_max_attempts: 3,
  member_infra_max_retries: 3,
  member_retry_interval_seconds: 2,
  member_non_stream_response_timeout_seconds: 1200,
  member_stream_first_event_timeout_seconds: 60,
  member_stream_idle_timeout_seconds: 120,
  member_stream_max_bytes: 0,
  member_stream_max_events: 0,
  member_cooldown_seconds: 60,
  member_affinity_seconds: 300,
  max_request_rounds: 600,
  max_request_seconds: 3600,
  session_sticky_enabled: true,
  session_sticky_seconds: 300,
  cooldown_backoff_multiplier: 2,
  cooldown_max_seconds: 1800,
  all_cooldown_retry_base_seconds: 3,
  all_cooldown_retry_max_seconds: 60,
  background_probe_enabled: false,
  background_probe_interval_seconds: 60,
  request_probe_enabled: false,
  emergency_item_id: 0,
  prefer_passthrough: false,
  auto_match_models: false,
  echo_response_model: false,
  context_fit_enabled: false,
  reject_title_requests: false,
};

export interface GroupItem {
  id: number;
  /** 仅前端编辑草稿使用，不发送给后端。 */
  client_uid?: string;
  group_id: number;
  channel_model_id: number;
  ref_group_name: string;
  channel_model?: ChannelModel;
  priority: number;
}

export interface Group {
  id: number;
  name: string;
  mode: GroupMode;
  active_item_id: number;
  /** 管理台自定义展示顺序；0/缺省表示未自定义，列表回退按名称排序。 */
  display_order?: number;
  relay_config: GroupRelayConfig;
  /** 后端可省略空集合；API 层会归一化为 []。 */
  items?: GroupItem[];
}

export type GroupItemTarget = Pick<GroupItem, "channel_model_id" | "ref_group_name">;

export interface GroupItemAddRequest extends GroupItemTarget {
  priority: number;
}

export type GroupCreateRequest = Omit<Group, "id"> & {
  active_item?: GroupItemTarget;
};

export interface GroupUpdateRequest {
  id: number;
  active_item?: GroupItemTarget;
  name?: string;
  mode?: GroupMode;
  /** 自定义展示顺序；仅顺序调整时发送。 */
  display_order?: number;
  relay_config?: GroupRelayConfig;
  items_to_add?: GroupItemAddRequest[];
  items_to_update?: { id: number; priority: number }[];
  items_to_delete?: number[];
}

/**
 * 分组路由运行时快照 —— /api/v1/group/runtime/stream（event: "runtime"），
 * 与后端 relay.RouteState 对齐。时间戳一律 Unix 毫秒；冷却条目到期后由
 * 前端按当前时间忽略（后端不保证推送过期事件）。
 */
export interface GroupRouteState {
  group_id: number;
  /** 当前承载请求的成员 ID，0 = 尚未建立路由 */
  current_item_id: number;
  /** 处于半开探测的候选成员 ID，0 = 无 */
  probe_item_id: number;
  /** 当前路由的亲和截止 Unix 毫秒，0 = 无亲和 */
  affinity_until: number;
  /** 成员 ID → 冷却截止 Unix 毫秒 */
  cooldowns: Record<string, number>;
  /** 成员冷却等级（半开失败逐级退避） */
  levels: Record<string, number>;
  /** 处于 HALF_OPEN 探测的成员 ID → 进入半开的 Unix 毫秒 */
  half_opens: Record<string, number>;
  /** 成员提交后失败的连击计数 */
  post_commit_strikes: Record<string, number>;
  /** 紧急兜底当前承载的成员 ID，0 = 未进入 */
  emergency_item_id: number;
  /** 紧急兜底模式下进行中的请求数 */
  emergency_active: number;
}

// ============================================================
// API 密钥
// ============================================================

/**
 * 列表摘要：APIKey 字段会被后端替换为掩码后写入 api_key_masked
 *  - 列表 / 更新返回 api_key_masked
 *  - 创建返回明文 api_key
 */
export interface APIKeySummary {
  id: number;
  name: string;
  api_key_masked: string;
  enabled: boolean;
  /** unix seconds；0 = 永久。后端 omitempty：永久时字段缺省，消费方必须真值判断 */
  expire_at?: number;
  /** 模型名逗号分隔；空 = 全部。后端 omitempty：全部模型时字段缺省 */
  supported_models?: string;
  /** 密钥级最大并发；0 = 不限。超限 fail-fast 429 + Retry-After */
  max_concurrent: number;
  /** 密钥级每分钟请求数上限；0 = 不限 */
  rate_limit_rpm: number;
  /** 创建时间 unix 秒；后端 omitempty */
  created_at?: number;
  /** 最后使用时间 unix 秒；0/缺省 = 从未使用 */
  last_used_at?: number;
}

export interface APIKeyCreated {
  id: number;
  name: string;
  /** 创建时一次性返回的明文 */
  api_key: string;
  enabled: boolean;
  expire_at?: number;
  supported_models?: string;
  api_key_masked?: string;
  max_concurrent?: number;
  rate_limit_rpm?: number;
}

export interface APIKeyRequest {
  id?: number;
  name: string;
  /** 创建时可空，后端自动生成；更新时若空则保留原值 */
  api_key: string;
  enabled: boolean;
  expire_at: number;
  supported_models: string;
  /** 0 = 不限；负值后端 400 */
  max_concurrent: number;
  rate_limit_rpm: number;
}

// ============================================================
// 仪表盘 / 版本
// ============================================================

export interface ModelTokenUsage {
  name: string;
  input: number;
  output: number;
}

export interface NowVersion {
  version: string;
  commit: string;
  build_time: string;
  client_ip_count: number;
  total_requests: number;
  /** 选中时间窗口内的错误数（forever 为进程累计全量）。 */
  error_count: number;
  total_tokens_input: number;
  total_tokens_output: number;
  tokens_by_model: ModelTokenUsage[];
  /** 统计聚合状态；旧响应缺字段时视为可用。 */
  stats_available: boolean;
  /** 推理 token 总量（reasoning/thinking tokens）。 */
  reasoning_tokens?: number;
  /** 缓存命中 token 总量。 */
  cached_tokens?: number;
  /** 预计消耗（USD）。 */
  total_cost?: number;
  /** 使用时长（毫秒）。 */
  total_duration_ms?: number;
}

/** 后端构建元信息（轻量端点 /update/build-info，不含统计聚合）。 */
export interface BuildInfo {
  version: string;
  commit: string;
  build_time: string;
}

/** Token 趋势档位：与后端 op.ValidUsageRange 对齐（前端不暴露 forever 全量档）。 */
export type TokenTrendRange = "24h" | "7d" | "30d" | "1y" | "3y";

/**
 * Token 用量趋势单点 —— /api/v1/update/token-trends?range=
 * t 为采样区间起点（Unix 毫秒），in/out 为该区间全部模型的 token 合计。
 */
export interface TokenTrendPoint {
  t: number;
  in: number;
  out: number;
}

/** 详细指标 —— /api/v1/stats/usage-detail?range= */
export interface UsageDetail {
  input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  cached_tokens: number;
  cost: number;
  duration_ms: number;
  request_count: number;
}

/** 热力图单点 —— /api/v1/stats/usage-heatmap?days= */
export interface UsageHeatmapPoint {
  /** UTC 日期 YYYY-MM-DD */
  date: string;
  /** 该日 input+output token 合计 */
  tokens: number;
  /** 该日预计消耗（USD） */
  cost: number;
  /** 该日请求数 */
  count: number;
}

export interface LastSyncTime {
  last_sync_at: string;
}

// ============================================================
// 日志
// ============================================================

export type RequestStatus =
  | "running"
  | "committed"
  | "success"
  | "failed"
  | "canceled";

export type AttemptOutcome = "success" | "failed" | "canceled";

export type ErrClass =
  | "zero_output"
  | "no_answer"
  | "empty_completion"
  | "early_eof"
  | "stream_idle"
  | "stream_budget"
  | "timeout"
  | "client_cancel"
  | "admin_abort"
  | "upstream_4xx"
  | "upstream_5xx"
  | "upstream_network"
  | "upstream_error"
  | "channel_busy"
  | "client_rejected"
  | "rounds_exhausted";

export interface StreamUsageDiagnostics {
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
}

export interface StreamDiagnostics {
  event_types?: string[];
  event_types_truncated?: boolean;
  output_item_types?: string[];
  output_item_types_truncated?: boolean;
  output_count: number;
  usage?: StreamUsageDiagnostics;
}

export interface AttemptRecord {
  seq: number;
  channel_id: number;
  channel_name: string;
  member_id: number;
  model: string;
  key_label?: string;
  proxy_addr?: string;
  /** 本轮首字耗时毫秒(TTFT)，首字未到为 0 或 undefined。 */
  first_token_ms?: number;
  latency_ms: number;
  outcome: AttemptOutcome;
  err_class?: ErrClass;
  err_brief?: string;
  /** 本轮按该成员密度估算的请求 token。 */
  estimated_tokens?: number;
  /** 本轮该成员生效的上下文窗口，0/缺省表示未配置。 */
  effective_window?: number;
  /** 本轮生效的 token 密度。 */
  density?: number;
  /** 本轮拟合的固定提示开销 token。 */
  fixed_tokens?: number;
  /** 密度来源：default=未观测（默认 4/7.1），learned=真实流量校准。 */
  density_source?: "default" | "learned";
  /** 密度已观测样本数，default 时为 0/缺省。 */
  density_samples?: number;
  /** 流式窗口失败时保留的脱敏结构摘要。 */
  stream_diagnostics?: StreamDiagnostics;
}

export interface RequestState {
  id: number;
  status: RequestStatus;
  started_at: string;
  /** 首字时点：首个已交付客户端的事件/整响应提交的时刻，用于展示首字耗时（TTFT）。 */
  first_token_at?: string;
  /** 后端同时提供 legacy duration（纳秒）与 duration_ms（毫秒）；旧服务可能只给 duration。 */
  duration?: number;
  duration_ms?: number;
  /** 累计已转发输出字符数（流式进行中由后端节流累加，近似 payload UTF-8 字符），用于实时折算输出速度 c/s。 */
  output_chars?: number;
  model: string;
  client_ip: string;
  /** 仅为脱敏尾缀（例如 ...ABCD），绝不是完整 API Key。 */
  api_key?: string;
  key_name?: string;
  /** 最新一轮出口代理地址（密码打码）；「系统代理 」前缀表示走全局代理，空为直连 */
  proxy_addr?: string;
  usage: {
    prompt_tokens: number;
    completion_tokens: number;
    total_tokens: number;
    /** 命中上游缓存的输入 token 数（cache read），仅当 > 0 时存在。 */
    cache_tokens?: number;
    /** 上游返回的 prompt token 明细；缓存读 token 嵌套在此字段中。 */
    prompt_tokens_details?: {
      cached_tokens?: number;
    };
  };
  usage_estimated: boolean;
  /** 终态错误文本（后端保留原始错误，用于日志排查）。 */
  error?: string;
  /** 终态错误分类。 */
  class?: ErrClass;
  /** 入口按默认密度估算的请求 token。 */
  estimated_tokens?: number;
  /** 候选集最大生效窗口 token，0/缺省表示全部未配置。 */
  context_window_max?: number;
  /** 本轮扫描中因窗口不足被跳过的成员数。 */
  context_skipped?: number;
  /** 上下文过滤状态：disabled=未开启，unconfigured=窗口未配置，skipped=有成员被跳过，fits=可容纳。 */
  context_fit_state?: "disabled" | "unconfigured" | "skipped" | "fits";
  round: number;
  target_channel: string;
  target_model: string;
  thinking_level?: string;
  client_format: string;
  upstream_type: string;
  relay_mode: "passthrough" | "converted";
  masked?: boolean;
  sending: boolean;
  attempts?: AttemptRecord[];
  /**
 * 本次请求脱敏命中的规则明细（文档 07）：仅在脱敏发生时由状态流下发。
 * 决策变更: 已批准下发并展示命中原文 original（连同 label / placeholder）。
 * 旧版本进程 / 开关关闭时缺省或为空数组，前端按可选处理，无命中时不渲染。
 */
  mask_matches?: MaskMatchSummary[];
  /**
   * true=命中明细因条数/字节上限被裁剪，前端据此在命中区提示「仅展示部分命中」。
   * 仅在 mask_matches 非空且确实被裁剪时下发（omitempty）；旧版本/未裁剪时缺省。
   */
  mask_matches_truncated?: boolean;
}

export interface FailureSummary {
  id: number;
  finished_at: string;
  model: string;
  target_channel: string;
  target_model: string;
  err_class: ErrClass;
  err_brief: string;
}

/**
 * /api/v1/log/failures 实时失败环形缓冲返回的快照，
 * 与 FailureSummary 同结构，命名以利前端语义区分（"实时" vs "持久化"）。
 */
export type FailedRuntime = FailureSummary;

export interface ErrorLog {
  id: number;
  created_at: string;
  model: string;
  channel_name: string;
  target_model: string;
  client_ip: string;
  api_key_name?: string;
  api_key_suffix?: string;
  client_format?: string;
  upstream_type?: string;
  relay_mode?: string;
  proxy_addr?: string;
  channel_key_label?: string;
  err_class: string;
  err_brief: string;
  request_body?: string;
  err_detail?: string;
  /**
   * 持久化错误日志携带的脱敏命中明细（文档 07 §3.2）：
   * 决策变更: 已批准持久化并展示命中原文 original（连同 label / placeholder）。
   * 仅在保留完整请求体的条目上附带，旧记录该字段缺省/空数组，天然兼容。
   */
  mask_matches?: MaskMatchSummary[];
}

export interface ClientStats {
  client_ip: string;
  requests: number;
  /** 后端 ClientStat 无错误数字段；此前声明的 error_count 是幻影字段，恒 0 */
  first_seen?: string;
  last_seen: string;
}

export interface GroupClearCooldownResult {
  group_id: number;
  channels: number;
  member_items: number;
  key_cooldowns: number;
  rate_windows: number;
}

export interface StopAllState {
  /** 后端字段名；表示是否阻止新请求进入转发循环。 */
  is_stopped: boolean;
}

export interface StopAllResult extends StopAllState {
  /** 本次实际请求 Stop 的在途请求数。 */
  stopped: number;
}

// ============================================================
// 设置
// ============================================================

export type SettingKey =
  | "error_retention_days"
  | "error_retention_max_count"
  | string;

export interface SettingItem {
  key: SettingKey;
  value: string;
}

/** 渠道模型的上游 token 密度观测值。 */
export interface TokenDensityRecord {
  channel_id: number;
  channel_name: string;
  model: string;
  density: number;
  fixed_tokens?: number;
  sample_count: number;
  updated_at: string;
}

/** 一键填充渠道自定义 Header 的命名模板（对应后端 model.HeaderTemplate）。 */
export interface HeaderTemplate {
  name: string;
  headers: CustomHeader[];
}

/** header_templates 设置项存储的 JSON 数组元素约束（与后端防呆上限一致）。 */
export const HEADER_TEMPLATES_SETTING_KEY = "header_templates";

/** Codex 模板版本检测与自动同步状态（对应后端 op.CodexVersionStatus）。 */
export interface CodexVersionStatus {
  current_version: string;
  builtin_version: string;
  latest_version: string;
  applied_version: string;
  checked_at: number;
  last_error: string;
  auto_sync: boolean;
  update_available: boolean;
}

export interface DBDump {
  version: number;
  exported_at?: string;
  note?: string;
  channels?: unknown[];
  channel_models?: unknown[];
  groups?: unknown[];
  group_items?: unknown[];
  api_keys?: unknown[];
  settings?: unknown[];
  client_stats?: unknown[];
  usage_buckets?: unknown[];
}

export interface DBImportResult {
  rows_affected: Record<string, number>;
}

export interface DBImportPreview {
  summary: {
    new: Record<string, number>;
    skipped: Record<string, number>;
    updated: Record<string, number>;
  };
  conflicts?: Array<{ table: string; id: number; desc: string }>;
  invalid_refs?: Array<{ table: string; id: number; desc: string }>;
  settings_issues?: string[];
  cycles?: string[];
  can_import: boolean;
}

/** 兼容旧设置导入的 KV 形状；完整备份使用 DBDump。 */
export interface Settings {
  [key: string]: string;
}

// ----- 脱敏（Mask）-----

/**
 * 脱敏自定义敏感词配置项，与后端 model.MaskConfigTerm 对齐。
 * Value 为敏感词原文，Category 仅供管理台分组展示，不参与匹配。
 * MatchMode 为空或 "word" 为整词匹配（默认），"substring" 为包含匹配（忽略大小写）。
 */
export interface MaskConfigTerm {
  value: string;
  category: string;
  match_mode?: "word" | "substring";
}

/**
 * 脱敏配置接口的读写快照。
 * 出厂状态恒为全关（enabled=false、builtin_rule_switch 全 false、custom_terms 为空）。
 */
export interface MaskConfig {
  /** 写入时原样带回读取版本 */
  revision: string;
  enabled: boolean;
  builtin_rule_switch: Record<string, boolean>;
  custom_terms: MaskConfigTerm[];
}

/** 内置规则元信息，与后端 mask.RuleMeta 对齐。 */
export interface MaskRuleMeta {
  label: string;
  description: string;
  default_enabled: boolean;
}

/** 脱敏测试命中明细，与后端 handlers.maskTestMatch 对齐（预览接口，含命中原文）。 */
export interface MaskTestMatch {
  label: string;
  original: string;
  placeholder: string;
}

/** 日志命中明细（文档 07）：规则标签 + 命中原文 + 占位符。
 * 决策变更: 已批准在日志命中明细中下发并展示原文 original, 供管理员
 * 在日志详情定位被脱敏的原文; 与预览接口 MaskTestMatch 同含 original。 */
export interface MaskMatchSummary {
  label: string;
  original: string;
  placeholder: string;
}

/** 脱敏测试响应，与后端 handlers.maskTestResult 对齐。 */
export interface MaskTestResult {
  masked: string;
  matches: MaskTestMatch[];
}

// ============================================================
// 代理池
// ============================================================

/** 代理池条目，与后端 model.ProxyEntry 对齐。 */
export interface ProxyEntry {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
}

/** 代理测试结果，与后端 handlers.proxyTestResult 对齐。 */
export interface ProxyTestResult {
  ip: string;
  elapsed: number;
}
