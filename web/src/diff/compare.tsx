// 0.9.4: 选版本比对. A person picks the version, what it is compared with
// (as a whole or module by module), and starts the comparison. The program
// only suggests: for each module, the last 正式版本 that shipped it.

import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import { errorMessage, getJSON, isAuthError, postJSON } from "../lib/api";
import { fmtWhen } from "../lib/format";
import { Icon } from "../lib/icons";
import type {
  DiffBase,
  DiffCompareItem,
  DiffJob,
  DiffJobsResp,
  DiffPlan,
  DiffPlanPart,
  DiffPlanRelease,
  DiffPlanResp,
  DiffSnapshot,
} from "./types";

const SUGGESTED = "suggested";
const OUTSIDE = "outside";

/** Versions that can be compared with one another. */
export function subKeyOf(s: DiffSnapshot): string {
  return [s.project || "", s.region || "", s.app || "", s.sub_version || ""].join("|");
}

function releaseNote(r: DiffPlanRelease): string {
  const notes = [];
  if (r.no_parts_left) notes.push("记录已清理");
  else notes.push(`有本次的 ${r.has_modules} 个模块`);
  if (r.recycled && !r.no_parts_left) notes.push("明细已清理");
  if (r.later) notes.push("比本次晚");
  if (r.folder_gone) notes.push("本地已删");
  return notes.join("，");
}

/** What one module is compared with, and why, under the choices made. */
function baseFor(plan: DiffPlan, p: DiffPlanPart, pick: string, own: string): { name: string; why: string; hot?: boolean } {
  const releases = plan.releases || [];
  const id = own || (pick !== SUGGESTED && pick !== OUTSIDE ? pick : "");
  if (id) {
    const r = releases.find((x) => x.id === id);
    if (!r) return { name: "", why: "" };
    if (r.no_parts_left) return { name: r.version_name, why: "更早的记录已清理，无法比对" };
    if (!(p.in || []).includes(id)) return { name: "不比", why: "所选版本没出这个模块" };
    if (r.later) return { name: r.version_name, why: "这个版本比本次晚", hot: true };
    const order = releases.map((x) => x.id); // the newest first
    const between = (p.in || []).filter(
      (x) => order.indexOf(x) < order.indexOf(id) && !releases.find((q) => q.id === x)?.later,
    );
    if (between.length) {
      const names = between.map((x) => releases.find((q) => q.id === x)?.version_name || "").join("、");
      return { name: r.version_name, why: "中间还出过 " + names, hot: true };
    }
    return { name: r.version_name, why: "上一次出过它的版本" };
  }
  const b: DiffBase | undefined = pick === OUTSIDE ? p.outside : p.last;
  if (!b) {
    if (p.unknown) return { name: "不比", why: "更早的记录已清理，无法确认" };
    return { name: "不比", why: p.last ? "本批次之前没有出过" : "首次出现" };
  }
  let why = b.recycled
    ? "明细已清理，只能说内容是否相同"
    : b.unsure
      ? "同月，先后请核对"
      : b.same_batch
        ? "本批次上一次"
        : "上一次出过它的版本";
  const lost = pick === SUGGESTED ? p.lost || [] : [];
  if (lost.length) why += `；中间的 ${lost.join("、")} 记录已清理，可能也出过`;
  return { name: b.version_name, why, hot: Boolean(b.recycled || b.unsure || lost.length) };
}

/** The choices for one version. */
function PlanBox({ resp, busy, onItem }: { resp: DiffPlanResp; busy: boolean; onItem: (item: DiffCompareItem) => void }) {
  const { plan, card } = resp;
  const [pick, setPick] = useState(SUGGESTED);
  const [own, setOwn] = useState<Record<string, string>>({});
  const id = plan.target.id;
  const releases = plan.releases || [];
  const modules = (plan.parts || []).filter((p) => p.kind === "module");
  const configs = (plan.parts || []).filter((p) => p.kind === "config").length;
  const scripts = (plan.parts || []).some((p) => p.kind === "sql");
  const reissue = (plan.parts || []).some((p) => p.last?.same_batch);

  useEffect(() => {
    const whole = pick === SUGGESTED || pick === OUTSIDE;
    onItem({
      new_id: id,
      pick: whole ? pick : "release",
      ...(whole ? {} : { base_id: pick }),
      ...(Object.keys(own).length ? { parts: own } : {}),
    });
  }, [id, pick, own, onItem]);

  const stale = !card?.report_id
    ? ""
    : !(card.rules && card.rules >= 2)
      ? "旧规则的结果，建议重新比"
      : card.later
        ? `后来多了 ${card.later}，可以重新比`
        : card.rules_changed
          ? "比对名单改过，可以重新比"
          : "";

  return (
    <div class="df-plan" data-target={plan.target.version_rel}>
      <div class="df-plan-head">
        <h3>{plan.target.version_name}</h3>
        {card?.report_id ? (
          <p class="muted t13">
            上次结果：<a href={"/diff/" + encodeURIComponent(card.report_id)}>{card.summary_text || "打开报告"}</a>
            {card.compared_at ? `（${card.compared_by ? card.compared_by + "，" : ""}${fmtWhen(card.compared_at)}）` : ""}
            {card.job === "running" ? (
              <span class="df-hot"> 正在重新比</span>
            ) : card.job ? (
              <span class="df-hot"> 最近一次比对没有完成{card.job_error ? `：${card.job_error}` : ""}，这是以前的结果，请重新比</span>
            ) : (
              stale && <span class="df-hot"> {stale}</span>
            )}
          </p>
        ) : (
          <p class="muted t13">还没有比对过{card?.job_error ? `，上次没有完成：${card.job_error}` : ""}</p>
        )}
      </div>
      <label class="lf df-plan-pick">
        跟谁比
        <span class="field df-select-field">
          <select
            data-pick="all"
            value={pick}
            disabled={busy}
            onChange={(e) => {
              setPick(e.currentTarget.value);
              setOwn({});
            }}
          >
            <option value={SUGGESTED}>按建议：每个模块各找上一次出过它的版本</option>
            {reissue && <option value={OUTSIDE}>本批次之前：跳过本批次出过的版本</option>}
            {releases.length > 0 && (
              <optgroup label="整个换成一个版本">
                {releases.map((r) => (
                  <option value={r.id} key={r.id}>
                    {r.version_name}（批次 {r.batch}，{releaseNote(r)}）
                  </option>
                ))}
              </optgroup>
            )}
          </select>
        </span>
      </label>
      {modules.length > 0 ? (
        <div class="df-table-wrap">
          <table class="df-table df-plan-table">
            <thead>
              <tr>
                <th>本次出的模块（{modules.length}）</th>
                <th>跟哪个版本比</th>
                <th>说明</th>
              </tr>
            </thead>
            <tbody>
              {modules.map((p) => {
                const b = baseFor(plan, p, pick, own[p.key] || "");
                const from = releases.filter((r) => (p.in || []).includes(r.id));
                return (
                  <tr key={p.key}>
                    <td class="mono df-wrap">{p.name}</td>
                    <td>
                      {from.length > 0 ? (
                        <span class="field df-select-field">
                          <select
                            data-pick={p.key}
                            aria-label={p.name + " 跟哪个版本比"}
                            value={own[p.key] || ""}
                            disabled={busy}
                            onChange={(e) => {
                              const next = { ...own };
                              if (e.currentTarget.value) next[p.key] = e.currentTarget.value;
                              else delete next[p.key];
                              setOwn(next);
                            }}
                          >
                            <option value="">{baseFor(plan, p, pick, "").name}</option>
                            <optgroup label="只换这个模块">
                              {from.map((r) => (
                                <option value={r.id} key={r.id}>
                                  {r.version_name}
                                  {r.later ? "（比本次晚）" : ""}
                                </option>
                              ))}
                            </optgroup>
                          </select>
                        </span>
                      ) : (
                        b.name
                      )}
                    </td>
                    <td class={b.hot ? "df-hot" : "muted"}>{b.why}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : (
        <p class="muted t13">没有认出部署模块（执行码包里每个模块一个文件夹，里面是它的 jar）。</p>
      )}
      <div class="df-plan-notes muted t13">
        {configs > 0 && <p>配置文件 {configs} 个，按上面选的版本各自比对。</p>}
        {scripts && <p>数据库脚本不逐行比，只查以前的正式版本里有没有出过。</p>}
        {(plan.absent || []).length > 0 && (
          <details>
            <summary>本次没有出的模块 {(plan.absent || []).length} 个</summary>
            <ul>
              {(plan.absent || []).map((a) => (
                <li key={a.name}>
                  <span class="mono">{a.name}</span>，最近一次在 {a.last.version_name}
                </li>
              ))}
            </ul>
          </details>
        )}
      </div>
    </div>
  );
}

type Props = {
  snapshots: DiffSnapshot[];
  loading: boolean;
  target: string;
  csrf: string;
  canCompare: boolean;
  loginHref: string;
  onReport: (id: string) => void;
  onAuthExpired: () => void;
};

export function ComparePanel(props: Props) {
  const { csrf, onReport, onAuthExpired } = props;
  const [targetId, setTargetId] = useState("");
  const [also, setAlso] = useState<string[]>([]);
  const [plans, setPlans] = useState<Record<string, DiffPlanResp>>({});
  const [err, setErr] = useState("");
  const [jobs, setJobs] = useState<Record<string, DiffJob>>({});
  const [running, setRunning] = useState<string[]>([]);
  const [starting, setStarting] = useState(false);
  const startingRef = useRef(false);
  const items = useRef<Record<string, DiffCompareItem>>({});

  // Only its list of parts is left of a recycled one: a baseline at best.
  const usable = props.snapshots.filter((s) => s.layer_type === "正式版本" && s.retain_state !== "recycled");

  useEffect(() => {
    if (targetId && usable.some((s) => s.id === targetId)) return;
    const hit = usable.find((s) => s.version_rel === props.target || s.version_name === props.target);
    setTargetId((hit || usable[0])?.id || "");
  }, [props.snapshots, props.target]);

  const target = usable.find((s) => s.id === targetId);
  const siblings: DiffSnapshot[] = [];
  if (target) {
    // The other sub-versions of the batch: one each, the newest.
    for (const s of usable) {
      if (s.batch !== target.batch || s.project !== target.project || !s.sub_version || subKeyOf(s) === subKeyOf(target)) continue;
      if (!siblings.some((o) => subKeyOf(o) === subKeyOf(s))) siblings.push(s);
    }
  }
  const chosen = targetId ? [targetId, ...also.filter((id) => siblings.some((s) => s.id === id))] : [];
  const chosenKey = chosen.join(",");

  const loadPlan = useCallback(
    async (id: string) => {
      try {
        const d = await getJSON<DiffPlanResp>("/api/diff/plan?id=" + encodeURIComponent(id));
        setPlans((o) => ({ ...o, [id]: d }));
        if (d.card?.job === "running") setRunning((o) => (o.includes(id) ? o : [...o, id]));
      } catch (e) {
        if (isAuthError(e)) onAuthExpired();
        else setErr(errorMessage(e) || "读取版本信息失败");
      }
    },
    [onAuthExpired],
  );

  useEffect(() => {
    setErr("");
    for (const id of chosenKey.split(",")) if (id && !plans[id]) void loadPlan(id);
  }, [chosenKey, loadPlan]);

  const onItem = useCallback((it: DiffCompareItem) => {
    items.current[it.new_id] = it;
  }, []);

  // Follow the comparisons that run.
  const runningKey = running.join(",");
  useEffect(() => {
    if (!runningKey) return;
    let stop = false;
    let timer = 0;
    const ids = runningKey.split(",");
    const look = async () => {
      let wait = 1500;
      try {
        const d = await getJSON<DiffJobsResp>("/api/diff/jobs?ids=" + encodeURIComponent(runningKey));
        if (stop) return;
        // Unknown to the server: it was restarted meanwhile.
        const now: Record<string, DiffJob> = {};
        for (const id of ids) now[id] = d.jobs[id] || { state: "failed", version: "", error: "比对中断，请重新比" };
        setJobs((o) => ({ ...o, ...now }));
        if (ids.every((id) => now[id]?.state !== "running")) {
          setRunning([]);
          ids.forEach((id) => void loadPlan(id));
          const only = ids.length === 1 && ids[0] ? now[ids[0]] : undefined;
          if (only?.state === "done" && only.report_id) onReport(only.report_id);
          return;
        }
      } catch (e) {
        if (stop) return;
        if (isAuthError(e)) {
          onAuthExpired();
          return;
        }
        wait = 5000; // the server cannot be reached for a moment
      }
      timer = window.setTimeout(() => void look(), wait);
    };
    void look();
    return () => {
      stop = true;
      window.clearTimeout(timer);
    };
  }, [runningKey, loadPlan, onReport, onAuthExpired]);

  const start = async () => {
    const list = chosen.map((id) => items.current[id]).filter((x): x is DiffCompareItem => Boolean(x));
    if (!list.length || startingRef.current) return;
    startingRef.current = true;
    setStarting(true);
    setErr("");
    setJobs({});
    try {
      await postJSON("/api/diff/compare", csrf, { items: list });
      setRunning(list.map((x) => x.new_id));
    } catch (e) {
      if (isAuthError(e)) onAuthExpired();
      else setErr(errorMessage(e) || "没有开始比对");
    } finally {
      startingRef.current = false;
      setStarting(false);
    }
  };

  if (props.loading && !usable.length) return <div class="df-empty muted t13">正在加载版本列表…</div>;
  if (!usable.length) {
    return (
      <div class="df-empty">
        <h3>还没有可以比对的正式版本</h3>
        <p class="muted t13">正式版本封版后会自动留下比对数据，也可以在下方上传旧包。</p>
      </div>
    );
  }
  const busy = starting || running.length > 0;
  const ready = chosen.every((id) => plans[id]);
  const groups = new Map<string, DiffSnapshot[]>();
  for (const s of usable) {
    const k = (s.project ? s.project + " / " : "") + (s.batch || "未分批次");
    groups.set(k, [...(groups.get(k) || []), s]);
  }
  const results = Object.entries(jobs).filter(([, j]) => j.state !== "running");

  return (
    <div class="df-compare-bar" id="diff-manual-box">
      <label class="lf">
        要比的版本
        <span class="field df-select-field">
          <select
            id="sel-new-snap"
            value={targetId}
            disabled={busy}
            onChange={(e) => {
              setTargetId(e.currentTarget.value);
              setAlso([]);
              setJobs({});
            }}
          >
            {Array.from(groups.entries()).map(([k, list]) => (
              <optgroup label={k} key={k}>
                {list.map((s) => (
                  <option value={s.id} key={s.id}>
                    {s.version_name}
                    {s.unrecognized ? "（未识别版本）" : ""}
                  </option>
                ))}
              </optgroup>
            ))}
          </select>
        </span>
      </label>
      {siblings.length > 0 && (
        <div class="df-also">
          <span class="t13 muted">同批次一起比：</span>
          {siblings.map((s) => (
            <label class="check-label" key={s.id}>
              <span class="check">
                <input
                  type="checkbox"
                  value={s.id}
                  checked={also.includes(s.id)}
                  disabled={busy}
                  onChange={(e) =>
                    setAlso(e.currentTarget.checked ? [...also, s.id] : also.filter((x) => x !== s.id))
                  }
                />
                <svg class="ck" viewBox="0 0 22 22" aria-hidden="true">
                  <rect class="ck-bg" width="22" height="22" rx="7" />
                  <path class="ck-mark" d="M6 11.5l3.4 3.4L16 8" />
                </svg>
              </span>
              {s.version_name}
            </label>
          ))}
        </div>
      )}
      {chosen.map((id) => {
        const p = plans[id];
        return p ? (
          <PlanBox key={id} resp={p} busy={busy} onItem={onItem} />
        ) : (
          <p class="muted t13" key={id}>
            正在读取版本信息…
          </p>
        );
      })}
      <div class="df-compare-foot">
        {props.canCompare ? (
          <button type="button" class="btn btn-primary" id="btn-run-compare" disabled={busy || !ready} onClick={() => void start()}>
            <Icon name="diff" />
            {busy ? "比对中…" : chosen.length > 1 ? `开始比对 ${chosen.length} 个版本` : "开始比对"}
          </button>
        ) : (
          <a class="btn btn-primary" href={props.loginHref}>
            登录后比对
          </a>
        )}
        <span id="diff-manual-msg" class={"msg " + (err ? "err" : "info")} aria-live="polite">
          {err || (busy ? "在后台进行，可以离开这个页面，结果会写在版本卡片上。" : "")}
        </span>
      </div>
      {results.length > 0 && (
        <ul class="df-results" id="diff-job-results">
          {results.map(([id, j]) => {
            const name = usable.find((s) => s.id === id)?.version_name || j.version;
            return (
              <li key={id}>
                <span class={"df-badge " + (j.state === "done" ? "is-add" : "is-del")}>{j.state === "done" ? "已比完" : "没有比成"}</span>
                <span class="df-wrap">{name}</span>
                {j.report_id ? <a href={"/diff/" + encodeURIComponent(j.report_id)}>看结果</a> : <span class="msg err">{j.error}</span>}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
