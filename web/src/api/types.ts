// JSON contracts mirroring the /api/v1 response contracts in
// internal/web/api (dto.go, api.go) and internal/web/views. The field sets are
// checked against the Go structs by internal/web/api/contract_test.go, so a
// rename on either side fails the Go test suite.
// Go omits empty optional fields, so nullable/optional values stay optional.

export interface SeriesMeta {
  series_key: string;
  target_id: string;
  probe_name: string;
  agent_id: string;
  host: string;
  probe_type: string;
  port?: number;
  mode?: string;
  family: string;
  target_title: string;
  group: string;
  retired_at?: string;
  created_at: string;
}

export interface SeriesView {
  series_key: string;
  probe_name: string;
  probe_type: string;
  agent_id?: string;
  host: string;
  port?: number;
  mode?: string;
  has_data: boolean;
  stale: boolean;
  firing: boolean;
  status_class: string;
  status: string;
  error_text?: string;
  last_scheduled_at?: string;
  rtt_median_ms?: number;
  rtt_avg_ms?: number;
  loss_pct?: number;
  sent?: number;
  received?: number;
  error?: string;
}

export interface TargetView {
  id: string;
  title: string;
  group: string;
  host: string;
  agent_id?: string;
  status_class: string;
  status: string;
  firing: boolean;
  stale: boolean;
  series: SeriesView[];
}

export interface TargetsResponse {
  generated_at: string;
  freshness_seconds: number;
  targets: TargetView[];
}

export interface DetailRangeView {
  description: string;
  range_seconds: number;
}

export interface AlertRecord {
  rule: string;
  series_key: string;
  state: string;
  fail_count: number;
  ok_count: number;
  since: string;
  last_notified?: string;
  updated_at: string;
  values: Record<string, number>;
  target_id?: string;
  target_title?: string;
  group?: string;
  probe_name?: string;
  host?: string;
  agent_id?: string;
}

export interface NotificationRecord {
  id: number;
  notifier: string;
  event: string;
  status: string;
  status_class: string;
  status_label: string;
  attempts: number;
  last_error?: string;
  created_at: string;
  next_attempt_at?: string;
  delivered_at?: string;
}

export interface TargetDetailResponse {
  generated_at: string;
  freshness_seconds: number;
  target: TargetView;
  alerts: AlertRecord[];
  detail_ranges: DetailRangeView[];
}

export interface NotificationsResponse {
  generated_at: string;
  notifications: NotificationRecord[];
}

export interface GraphPoint {
  t: number;
  has_data: boolean;
  rtt_median_ms?: number | null;
  rtt_avg_ms?: number | null;
  rtt_min_ms?: number | null;
  rtt_max_ms?: number | null;
  rtt_stddev_ms?: number | null;
  loss_pct?: number | null;
  round_count?: number;
  smoke_us?: (number | null)[];
  uptime_s?: number | null;
}

export interface GraphStats {
  av_md_ms?: number | null;
  av_ls_pct?: number | null;
  av_sd_ms?: number | null;
  total_sent?: number;
  total_received?: number;
  total_loss_pct?: number | null;
  median_sd_ms?: number | null;
  am_as?: number | null;
  samples?: number;
}

export interface GraphSeries {
  series_key: string;
  meta: SeriesMeta;
  points: GraphPoint[];
  probe_desc?: string;
  samples: number;
  interval_seconds: number;
  stats: GraphStats;
  /** Client-side window bounds attached after a batched overview fetch. */
  _from?: string;
  _to?: string;
}

export interface GraphResponse {
  from: string;
  to: string;
  step_seconds: number;
  unit: string;
  series: GraphSeries[];
}

export interface ColorThreshold {
  threshold: number;
  color: string;
  label: string;
}

export interface DetailRangeConfig {
  description: string;
  range_seconds: number;
}

export interface PresentationDetail {
  width: number;
  height: number;
  unison_tolerance: number;
  logarithmic: boolean;
  loss_background: boolean;
  uptime_background: boolean;
  max_rtt_seconds: number | null;
  nodata_color: string | null;
  loss_colors: ColorThreshold[] | null;
  uptime_colors: ColorThreshold[];
  ranges: DetailRangeConfig[];
}

export interface PresentationConfig {
  overview: {
    width: number;
    height: number;
    range_seconds: number;
  };
  detail: PresentationDetail;
  multihost: {
    colors: string[];
  };
}

export interface GraphQuery {
  seriesKeys: string[];
  range?: string;
  from?: string;
  to?: string;
  step?: string;
  uptime?: boolean;
  smoke?: boolean;
  compact?: boolean;
  fields?: "overlay";
}

export type LegendKind = "overview" | "multihost";
