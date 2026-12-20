export type UserRole = "admin" | "manager";

export type AdminUser = {
  user_id?: string;
  login: string;
  display_name: string;
  role: UserRole;
  role_label?: string;
  status?: string;
  locked_until?: string;
  last_login_at?: string;
  last_login_ip?: string;
  created_at?: string;
  self?: boolean;
};

export type AdminUsersListResp = {
  users?: AdminUser[];
};

export type ApiTokenRecord = {
  id: string;
  name: string;
  prefix?: string;
  scopes?: string[];
  allowed_ips?: string[];
  created_by?: string;
  created_at?: string;
  expires_at?: string;
  revoked?: boolean;
  revoked_at?: string;
  last_used_at?: string;
};

export type AdminTokensListResp = {
  ok?: boolean;
  tokens?: ApiTokenRecord[];
};

export type AdminTokenCreateResp = {
  ok?: boolean;
  token?: ApiTokenRecord;
  plaintext?: string;
};
