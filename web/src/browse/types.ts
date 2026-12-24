import type { SealInfo } from "../lib/vr";
// Shared TypeScript definitions for the browse page (web/src/browse).

export type BrowseConfig = {
  csrf?: string;
  isAdmin?: boolean;
  dir?: string;
  depth?: number;
  layer?: string;
  layerName?: string;
  typeValid?: boolean;
  layerState?: string;
  sealed?: boolean;
  frozen?: boolean;
};

export type BlockerItem = {
  code?: string;
  text: string;
};

export type DeletePreviewRow = {
  rel?: string;
  type?: string;
  name?: string;
  file_count?: number;
  total_size?: number;
  size_bytes?: number;
  sealed_layers?: number;
  trash_retention_days?: number;
  restore_note?: string;
  remote_note?: string;
  blocker?: string;
  blockers?: unknown;
};

export type DeletePrepareResp = {
  token?: string;
  name?: string;
  file_count?: number;
  blockers?: unknown;
  preview?: {
    blockers?: unknown;
    file_count?: number;
    trash_retention_days?: number;
    reseal_note?: string;
    remote_note?: string;
  };
};

export type SpaceLayerStatus = {
  rel: string;
  name: string;
  seal_state?: string;
  unseal_mode?: string;
  legacy_seal_count?: number;
  jfrog_summary?: string;
};

export type SpaceBatchStatus = {
  project: string;
  rel: string;
  size?: number;
  layers?: SpaceLayerStatus[];
};

export type SpaceStatusResp = {
  batches?: SpaceBatchStatus[];
};

export type LayerStatusResp = {
  state?: string;
  unseal_mode?: string;
  frozen?: boolean;
  folders?: unknown[];
  total_size?: number;
};

export type JFrogFolderStatus = {
  name: string;
  status_key?: string;
  status_text?: string;
  active_phase?: string;
  last_result?: string;
};

export type JFrogLatestResp = {
  layer_summary_key?: string;
  layer_summary?: string;
  folder_status?: JFrogFolderStatus[];
};

export type BatchBlockedItem = {
  path: string;
  code?: string;
  reason?: string;
  blockers?: unknown;
};

export type VRCHelpers = {
  sealInfo: (state: string, mode?: string) => SealInfo;
  esc: (s: unknown) => string;
  fmtSize: (n: number) => string;
  icon: (name: string, cls?: string) => string;
  cap: (tone: string, text: string, opts?: Record<string, unknown>) => string;
  browseHref: (rel: string) => string;
  toast: (text: string, opts?: Record<string, unknown>) => (() => void) | undefined;
  confirm: (opts: Record<string, unknown>) => Promise<unknown>;
  popconfirm: (anchor: Element, opts: Record<string, unknown>) => Promise<unknown>;
  blockerItems: (list: unknown) => BlockerItem[];
  isDeleteRefusal: (e: unknown) => boolean;
  code: (e: unknown) => string;
  outcomeCard: (opts: Record<string, unknown>) => string;
  waitSealTask: (id: string) => Promise<unknown>;
  fetchPageDoc: () => Promise<Document>;
  retime: (scope?: ParentNode) => void;
  fixUnits: (scope?: ParentNode) => void;
  fillUploaders: () => void;
  refreshSpaceCap: (doc: Document) => void;
  refreshChrome: () => void;
  recount: () => void;
  hasPendingReload: () => boolean;
  flushPendingReload: () => boolean;
  autoReload: (reason: string, notice: () => void, delay?: number) => boolean;
  refreshListing?: () => Promise<string>;
  refreshLayerPage?: () => void;
};
