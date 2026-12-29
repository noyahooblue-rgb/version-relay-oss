// 0.9.4: 概览 of a comparison made module by module: what needs a look
// first, then what every part was compared with.

import type { ComponentChildren } from "preact";
import { placeOf } from "../lib/format";
import type { DiffReport, DiffReportPart, DiffReverted } from "./types";

const REVERTED_WORDS: Record<string, (r: DiffReverted) => string> = {
  content: (r) => `内容和 ${r.before} 一样，${r.last} 的改动不见了`,
  gone: (r) => `${r.last} 新加的，这次没有`,
  back: (r) => `${r.last} 去掉的，这次又有了`,
};

const SCRIPT_WORDS: Record<string, readonly [string, string]> = {
  repeated: ["is-del", "以前出过，内容相同"],
  changed: ["is-del", "以前出过同名的，内容不同"],
  missing: ["is-del", "本批次上一次有，这次没有"],
  reissued: ["is-src", "本批次上一次就有"],
  new: ["is-add", "第一次出"],
};

function Box({ title, hot, id, children }: { title: string; hot?: boolean; id: string; children: ComponentChildren }) {
  return (
    <section class={"df-group" + (hot ? " is-hot" : "")} id={id}>
      <div class="df-group-head">
        <h3>{title}</h3>
      </div>
      {children}
    </section>
  );
}

function partResult(p: DiffReportPart, canSql: boolean): string {
  switch (p.status) {
    case "first":
      return p.note || "首次出现";
    case "not_in_base":
      return "所选版本没出，没比";
    case "recycled":
      return "明细已清理" + (p.same === undefined ? "，无法比对" : p.same ? "，内容相同" : "，内容不同");
    case "unknown":
      return "更早的记录已清理，无法确认";
    case "listed":
      return `${p.files} 个文件，不逐个比`;
  }
  const n = [];
  if (p.added) n.push(`新增 ${p.added}`);
  if (p.modified) n.push(`修改 ${p.modified}`);
  if (p.deleted) n.push(`删除 ${p.deleted}`);
  if (p.jars) n.push(`第三方 JAR ${p.jars}`);
  if (canSql && p.sql) n.push(`SQL ${p.sql}`);
  if (p.unsure) n.push(`无法确认 ${p.unsure}`);
  return n.join("，") || "没有变化";
}

function PartsTable({ parts, canSql, onModule }: { parts: DiffReportPart[]; canSql: boolean; onModule: (name: string) => void }) {
  return (
    <div class="df-table-wrap">
      <table class="df-table">
        <thead>
          <tr>
            <th>名称</th>
            <th>跟哪个版本比</th>
            <th>结果</th>
          </tr>
        </thead>
        <tbody>
          {parts.map((p) => {
            const files = p.added + p.modified + p.deleted > 0;
            const notes = [];
            if (p.between?.length) notes.push(`中间还出过 ${p.between.join("、")}`);
            if (p.note && p.status !== "first") notes.push(p.note);
            if (canSql && p.sql_note) notes.push(p.sql_note);
            return (
              <tr key={p.key}>
                <td class="mono df-wrap">{p.name}</td>
                <td class="df-wrap">{p.base?.version_name || ""}</td>
                <td>
                  {files && p.kind === "module" ? (
                    <button type="button" class="df-link" onClick={() => onModule(p.name)}>
                      {partResult(p, canSql)}
                    </button>
                  ) : (
                    partResult(p, canSql)
                  )}
                  {notes.length > 0 && <div class="t12 df-hot">{notes.join("；")}</div>}
                  {Boolean(p.build_info) && <div class="t12 muted">另有 {p.build_info} 个构建信息文件变了，每次构建都会变，不计数</div>}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

export function Overview({ report, canSql, onModule }: { report: DiffReport; canSql: boolean; onModule: (name: string) => void }) {
  const parts = report.parts || [];
  const modules = parts.filter((p) => p.kind === "module");
  const configs = parts.filter((p) => p.kind === "config");
  const others = parts.filter((p) => (p.kind === "sql" && !(report.scripts || []).length) || p.kind === "other");
  const reverted = report.reverted || [];
  const apart = (report.jar_splits || []).filter((s) => (s.groups || []).length > 0);
  const behind = (report.jar_splits || []).filter((s) => (s.behind || []).length > 0);
  const scripts = report.scripts || [];
  const same = (report.third_party_jars || []).filter((j) => j.change_type === "modified");
  const absent = report.absent || [];
  return (
    <div class="df-groups" id="diff-overview-body">
      {reverted.length > 0 && (
        <Box title={`可能退回了 ${reverted.length} 处`} hot id="df-reverted">
          <p class="muted t13">这些内容和上一次之前的一样，上一次的改动可能漏带了。不管跟哪个版本比，都按每个模块最近两次来查。</p>
          <ul class="df-list">
            {reverted.map((r, i) => (
              <li key={i}>
                <span class="mono df-wrap">{placeOf(r.jar, r.rel)}</span>
                <span>{REVERTED_WORDS[r.what]?.(r) || r.what}</span>
                <span class="muted t12">模块：{r.modules.join("、")}</span>
              </li>
            ))}
          </ul>
        </Box>
      )}
      {apart.length > 0 && (
        <Box title="同一个公共 JAR，各模块带的内容不一样" hot id="df-jar-splits">
          <ul class="df-list">
            {apart.map((s) => (
              <li key={s.jar}>
                <span class="mono">{s.jar}</span>
                <span>{(s.groups || []).map((g) => g.join("、")).join(" 和 ")} 不一样</span>
              </li>
            ))}
          </ul>
        </Box>
      )}
      {same.length > 0 && (
        <Box title="名字和版本没变，内容变了的 JAR" hot id="df-same-name">
          <ul class="df-list">
            {same.map((j, i) => (
              <li key={i}>
                <span class="mono">{j.name}</span>
                <span class="muted t12">如果是自己的，请系统管理员把它加进比对名单</span>
              </li>
            ))}
          </ul>
        </Box>
      )}
      {modules.length > 0 && (
        <Box title={`部署模块（${modules.length}）`} id="df-modules">
          <PartsTable parts={modules} canSql={canSql} onModule={onModule} />
        </Box>
      )}
      {configs.length > 0 && (
        <Box title={`配置文件（${configs.length}）`} id="df-configs">
          <PartsTable parts={configs} canSql={canSql} onModule={onModule} />
        </Box>
      )}
      {scripts.length > 0 && (
        <Box title={`数据库脚本（${scripts.length}）`} id="df-scripts">
          <div class="df-table-wrap">
            <table class="df-table">
              <thead>
                <tr>
                  <th>脚本</th>
                  <th>查重结果</th>
                  <th>出过它的版本</th>
                </tr>
              </thead>
              <tbody>
                {scripts.map((s) => {
                  const [tone, words] = SCRIPT_WORDS[s.status] || ["is-src", s.status];
                  return (
                    <tr key={s.name}>
                      <td class="mono df-wrap">{s.name}</td>
                      <td>
                        <span class={"df-badge " + tone}>{words}</span>
                      </td>
                      <td class="df-wrap">{(s.versions || []).join("、")}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </Box>
      )}
      {(absent.length > 0 || behind.length > 0 || others.length > 0 || (report.unopened || []).length > 0 || (report.unsure || []).length > 0) && (
        <Box title="其他说明" id="df-notes">
          <ul class="df-list">
            {absent.length > 0 && (
              <li>
                <b>本次没有出的模块</b>
                {absent.map((a) => (
                  <span key={a.name}>
                    <span class="mono">{a.name}</span>，最近一次在 {a.last.version_name}
                  </span>
                ))}
              </li>
            )}
            {behind.map((s) => (
              <li key={s.jar}>
                <span class="mono">{s.jar}</span>
                <span>本次更新了，没出的模块里还是旧的：{(s.behind || []).join("、")}</span>
              </li>
            ))}
            {others.map((p) => (
              <li key={p.key}>
                {p.kind === "sql" ? "数据库脚本" : "文档和其他文件"} {p.files} 个，没有逐个比
              </li>
            ))}
            {(report.unopened || []).map((u) => (
              <li key={u}>
                <span class="mono df-wrap">{u}</span>
                <span>没有打开，只比了整个包</span>
              </li>
            ))}
            {(report.unsure || []).map((u) => (
              <li key={u}>
                <span class="mono df-wrap">{u}</span>
                <span>大小没变，旧版本没有留下内容，无法确认变没变</span>
              </li>
            ))}
          </ul>
        </Box>
      )}
    </div>
  );
}
