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
  /** 0.9.4: path inside the module, our own jar it is in, modules that have this very change. */
  rel?: string;
  jar?: string;
  modules?: string[];
  kind?: string;
};

export type DiffJarEntry = {
  change_type?: string;
  artifact?: string;
  name?: string;
  old_version?: string;
  new_version?: string;
  project?: string;
  path?: string;
  modules?: string[];
};

/** The release a part is, or would be, compared with. */
export type DiffBase = {
  id: string;
  version_name: string;
  version_rel: string;
  batch: string;
  recycled?: boolean;
  same_batch?: boolean;
  unsure?: boolean;
};

export type DiffAbsent = { name: string; last: DiffBase };

export type DiffReportPart = {
  key: string;
  kind: string;
  name: string;
  status: string;
  base?: DiffBase;
  files: number;
  added: number;
  modified: number;
  deleted: number;
  jars: number;
  sql: number;
  unsure?: number;
  sql_note?: string;
  build_info?: number;
  same?: boolean;
  between?: string[];
  note?: string;
};

export type DiffReverted = {
  modules: string[];
  rel: string;
  jar?: string;
  what: string;
  last: string;
  before: string;
};

export type DiffJarSplit = { jar: string; groups?: string[][]; behind?: string[] };

export type DiffScript = { name: string; status: string; versions?: string[] };

export type DiffPlanPart = {
  key: string;
  kind: string;
  name: string;
  last?: DiffBase;
  before?: DiffBase;
  outside?: DiffBase;
  unknown?: boolean;
  lost?: string[];
  in?: string[];
};

export type DiffPlanRelease = DiffBase & {
  later?: boolean;
  folder_gone?: boolean;
  modules: number;
  has_modules: number;
  no_parts_left?: boolean;
};

export type DiffPlan = {
  target: DiffSnapshot;
  releases?: DiffPlanRelease[];
  parts?: DiffPlanPart[];
  absent?: DiffAbsent[];
};

export type DiffCard = {
  state: string;
  report_id?: string;
  summary_text?: string;
  rules?: number;
  compared_by?: string;
  compared_at?: number;
  later?: string;
  rules_changed?: boolean;
  job?: string;
  job_error?: string;
};

export type DiffPlanResp = { plan: DiffPlan; card?: DiffCard };

export type DiffCompareItem = {
  new_id: string;
  pick: string;
  base_id?: string;
  parts?: Record<string, string>;
};

export type DiffJob = { state: string; version: string; report_id?: string; error?: string };

export type DiffJobsResp = { jobs: Record<string, DiffJob> };

export type OwnCandidate = {
  name: string;
  modules: number;
  versions: string[];
  suggest: boolean;
  why?: string;
};

export type OwnCandidatesResp = { jars?: OwnCandidate[]; saved: boolean };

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
  new_snapshot: { version_name: string; version_rel?: string };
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
  created_at?: number;
  rules?: number;
  by?: string;
  parts?: DiffReportPart[];
  absent?: DiffAbsent[];
  reverted?: DiffReverted[];
  jar_splits?: DiffJarSplit[];
  scripts?: DiffScript[];
  unopened?: string[];
  unsure?: string[];
};

export type DiffLineSwitch = {
  report_id: string;
  label: string;
  by?: string;
  at?: number;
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
};

export type DiffSnapshotsResp = {
  snapshots?: DiffSnapshot[];
  space?: DiffSpace;
};

export type DiffConfig = {
  own_modules?: string[] | null;
  max_space_bytes?: number;
  grace_days?: number;
  sql_exclude_packages?: string[];
};

export type DiffConfigResp = {
  config?: DiffConfig;
  space?: DiffSpace;
};
