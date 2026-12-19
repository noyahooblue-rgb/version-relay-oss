export type DiffSpace = {
  used_bytes: number;
  max_bytes: number;
  snapshot_count: number;
  production_count: number;
  keep_count?: number;
  recyclable_count?: number;
  retention_alert?: boolean;
  retention_alert_msg?: string;
};

export type DiffLine = {
  op: "@" | "+" | "-" | " " | string;
  text: string;
  old_line?: number;
  new_line?: number;
};

export type DiffFileEntry = {
  path: string;
  is_container?: boolean;
  decompiled?: boolean;
  line_diff_note?: string;
  line_diff?: DiffLine[];
};

export type DiffJarEntry = {
  change_type?: string;
  artifact?: string;
  name?: string;
  old_version?: string;
  new_version?: string;
  project?: string;
  path?: string;
};

export type DiffSqlChange = {
  change_type?: string;
  key?: string;
  location?: string;
  dup_id?: boolean;
  stmt_type?: string;
  modules?: string[];
  before?: string;
  after?: string;
};

export type DiffSqlGroup = {
  project: string;
  added?: number;
  modified?: number;
  deleted?: number;
  changes?: DiffSqlChange[];
};

export type DiffReport = {
  kind?: string;
  old_snapshot: { version_name: string };
  new_snapshot: { version_name: string };
  summary_text?: string;
  added?: DiffFileEntry[];
  modified?: DiffFileEntry[];
  deleted?: DiffFileEntry[];
  third_party_jars?: DiffJarEntry[];
  sql_changes?: DiffSqlChange[];
  sql_groups?: DiffSqlGroup[];
  sql_ddl_changes?: DiffSqlChange[];
  sql_modules?: { name: string; count: number }[];
  sql_unscanned?: { location: string; reason: string }[];
  sql_unparsable?: string[];
  sql_legacy?: boolean;
  sql_partial?: boolean;
};

export type DiffLineSwitch = {
  report_id: string;
  label: string;
};

export type DiffReportResp = {
  report: DiffReport;
  can_sql?: boolean;
  space?: DiffSpace;
  snapshot_recycled?: boolean;
  lines?: DiffLineSwitch[];
};

export type DiffSnapshot = {
  id: string;
  version_name: string;
  version_rel?: string;
  batch?: string;
  layer_type?: string;
  project?: string;
  region?: string;
  app?: string;
  sub_version?: string;
  chain_key?: string;
  file_count: number;
  source?: string;
  created_at?: number;
  unrecognized?: boolean;
  production?: boolean;
  source_deleted_at?: number;
  retain_state?: string;
  retain_reason?: string;
  default_baseline_id?: string;
};

export type DiffSnapshotsResp = {
  snapshots?: DiffSnapshot[];
  space?: DiffSpace;
};

export type DiffCompareResp = {
  report_id: string;
  report: DiffReport;
};

export type DiffConfig = {
  version_pattern?: string;
  own_jar_prefixes?: string[];
  max_space_bytes?: number;
  grace_days?: number;
  sql_exclude_packages?: string[];
};

export type DiffConfigResp = {
  config?: DiffConfig;
  space?: DiffSpace;
};
