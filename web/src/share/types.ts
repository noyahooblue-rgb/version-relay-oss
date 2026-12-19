// Shapes of the share-area API answers (internal/web/share.go,
// internal/web/share_trash.go).

export type ShareItem = {
  name: string;
  rel: string;
  is_dir: boolean;
  size: number;
  size_str: string;
  mod_time: string;
};

export type ShareList = {
  items: ShareItem[] | null;
  used_bytes: number;
  quota_bytes: number;
};

export type TrashItem = {
  session: string;
  rel: string;
  kind: string;
  is_dir: boolean;
  operator: string;
  expires_at: string;
};

export type TrashList = {
  items: TrashItem[] | null;
  retention_days: number;
};

export type PageConfig = {
  path: string;
  canManage: boolean;
  isAdmin: boolean;
  csrf: string;
};
