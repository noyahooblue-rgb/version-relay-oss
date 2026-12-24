// TypeScript types for 空间管理 (/settings/space).

export type SpaceConfig = {
  csrf: string;
  isAdmin: boolean;
};

export type Blocker = {
  code?: string;
  text: string;
};

export type SpaceLayer = {
  rel: string;
  name: string;
  seal_state?: string;
  unseal_mode?: string;
  jfrog_summary?: string;
};

export type SpaceBatch = {
  rel: string;
  project: string;
  batch: string;
  size: number;
  updated?: string;
  layers?: SpaceLayer[];
};

export type SpaceArchive = {
  rel: string;
  kind: "batch" | "project" | "layer" | string;
  size: number;
  deleted_at?: string;
  trash_session: string;
  deleted_by?: { name?: string; login?: string; ip?: string };
};

export type SpaceStatus = {
  used: number;
  reserved: number;
  trash_size: number;
  disk_free: number;
  disk_unknown?: boolean;
  low_space?: boolean;
  safety_margin?: number;
  limit: number;
  limit_set?: boolean;
  alert?: "warn" | "over" | "";
  trash_same_volume?: boolean;
  trash_retention_days?: number;
  batches?: SpaceBatch[];
  archives?: SpaceArchive[];
};

export type DeletePreviewRow = {
  rel: string;
  name?: string;
  size_bytes?: number;
  sealed_layers?: number;
  trash_retention_days?: number;
  restore_note?: string;
  blocker?: string;
  blockers?: Blocker[];
};

export type DeletePreviewResp = {
  total_bytes: number;
  used_bytes: number;
  used_after_bytes: number;
  quota_bytes: number;
  quota_set?: boolean;
  batches?: DeletePreviewRow[];
};

export type TrashItem = {
  session: string;
  rel: string;
  is_dir?: boolean;
  size: number;
  deleted_at?: string;
  deleted_by?: string;
  note?: string;
};

export type TrashListResp = {
  items?: TrashItem[];
};

export type BatchBlockedItem = {
  path: string;
  reason: string;
};

export type OutcomeState =
  | { kind: "none" }
  | { kind: "notice"; title: string; rows: Array<{ name: string; why: string }> }
  | { kind: "results"; anyFail: boolean; rows: Array<{ rel: string; name: string; ok: boolean; why: string }> }
  | { kind: "batch_blocked"; blocked: BatchBlockedItem[]; rest: string[] }
  | { kind: "layer_blocked"; name: string; blockers: Blocker[] }
  | { kind: "restored"; title: string }
  | { kind: "error"; title: string; text: string };
