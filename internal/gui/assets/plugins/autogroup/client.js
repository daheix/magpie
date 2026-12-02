// 动态路由组 (plugins/autogroup)：把多个已有路由组编排成一个父组
// group/magpie-auto-group-loop（magpie 的“组中组”，routing=order），
// 一个组的成员全部失败时自动切到下一个组；并画出实时路由 DAG。
//
// 这是内置插件的 window 部分：作为 "page" 槽的一个 part（kernel.js 注入），
// 直接使用 window 的全局 api()/el()/$() 调 /api/groups 与 /api/gateway/trace，
// 因此不需要给社区 page 插件开放任何内核权限。
(() => {
  const PARENT = "magpie-auto-group-loop";
  const PARENT_REF = "group/" + PARENT;
  const state = { groups: [], selected: [], parent: null, live: null };

  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => (
      { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]
    ));
  }
  const refOf = (g) => "group/" + g.id;

  async function loadGroups() {
    const st = await api("groups");
    const all = (st && st.groups) || [];
    state.groups = all.filter((g) => g && g.id && g.id !== PARENT);
    state.parent = all.find((g) => g && g.id === PARENT) || null;
    // 先用已保存的父组顺序作为初始选择
    if (state.parent && Array.isArray(state.parent.members)) {
      const saved = state.parent.members.filter((m) => String(m).startsWith("group/"));
      if (saved.length) state.selected = saved.slice();
    }
    const ids = new Set(state.groups.map(refOf));
    state.selected = state.selected.filter((r) => ids.has(r));
  }

  const groupByRef = (ref) => state.groups.find((g) => refOf(g) === ref);

  function status(msg, bad) {
    const elx = $("#ag-status");
    if (!elx) return;
    elx.textContent = msg || "";
    elx.className = "ag-status" + (bad ? " bad" : "");
  }

  function renderGroups() {
    const wrap = $("#ag-groups");
    if (!wrap) return;
    wrap.textContent = "";
    $("#ag-empty").hidden = state.groups.length > 0;
    for (const g of state.groups) {
      const ref = refOf(g);
      const members = Array.isArray(g.members) ? g.members : [];
      const row = el("div", "ag-grow" + (state.selected.includes(ref) ? " checked" : ""));
      const lab = el("label");
      const cb = el("input");
      cb.type = "checkbox";
      cb.checked = state.selected.includes(ref);
      cb.addEventListener("change", (e) => toggle(ref, e.target.checked));
      lab.append(cb, el("span", "ag-gname", g.name || g.id), el("span", "ag-gref", ref));
      const meta = el("span", "ag-gmeta");
      meta.append(el("span", "ag-badge", g.routing || "smart"), el("span", "ag-badge", members.length + " 模型"));
      row.append(lab, meta);
      if (members.length) {
        const mm = el("div", "ag-gmembers");
        mm.textContent = members.join(" · ");
        row.append(mm);
      }
      wrap.append(row);
    }
  }

  function toggle(ref, on) {
    if (on) {
      if (!state.selected.includes(ref)) state.selected.push(ref);
    } else {
      state.selected = state.selected.filter((r) => r !== ref);
    }
    renderAll();
  }

  function move(ref, dir) {
    const i = state.selected.indexOf(ref);
    const j = i + dir;
    if (i < 0 || j < 0 || j >= state.selected.length) return;
    const t = state.selected[i];
    state.selected[i] = state.selected[j];
    state.selected[j] = t;
    renderAll();
  }

  function renderOrder() {
    const ol = $("#ag-order");
    if (!ol) return;
    ol.textContent = "";
    $("#ag-orderempty").hidden = state.selected.length > 0;
    state.selected.forEach((ref, i) => {
      const g = groupByRef(ref);
      const li = el("li");
      const idx = el("span", "ag-idx", String(i + 1));
      const nm = el("span", "ag-oname");
      nm.append(el("b", "", g ? (g.name || g.id) : ref), el("span", "ag-gref", ref));
      const ops = el("span", "ag-om");
      const up = el("button", "", "↑"); up.type = "button"; up.onclick = () => move(ref, -1);
      const dn = el("button", "", "↓"); dn.type = "button"; dn.onclick = () => move(ref, 1);
      const rm = el("button", "", "移除"); rm.type = "button"; rm.onclick = () => toggle(ref, false);
      ops.append(up, dn, rm);
      li.append(idx, nm, ops);
      ol.append(li);
    });
  }

  function renderSummary() {
    const sg = $("#ag-sumgroups");
    const sm = $("#ag-summodels");
    if (!sg || !sm) return;
    sg.textContent = String(state.selected.length);
    const models = new Set();
    for (const ref of state.selected) {
      const g = groupByRef(ref);
      if (g && Array.isArray(g.members)) for (const m of g.members) models.add(m);
    }
    sm.textContent = String(models.size);
    const pill = $("#ag-parent");
    if (pill) {
      const n = state.parent && Array.isArray(state.parent.members)
        ? state.parent.members.filter((m) => String(m).startsWith("group/")).length : 0;
      pill.textContent = state.parent ? ("父组已存在 · " + n + " 个子组") : "父组未生成";
    }
  }

  async function save() {
    const btn = $("#ag-save");
    if (btn) btn.disabled = true;
    status("正在保存…");
    try {
      await api("groups/save", { id: PARENT, name: "动态路由组", members: state.selected.slice(), routing: "order" });
      await loadGroups();
      renderAll();
      status("已保存并生成父组：" + PARENT_REF + "（" + state.selected.length + " 个组按序切换）");
    } catch (e) {
      status("保存失败：" + (e && e.message ? e.message : e), true);
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  function renderDag(t) {
    const root = $("#ag-dag");
    const meta = $("#ag-dagmeta");
    if (!root) return;
    const routes = (t && t.routes) || [];
    let r = null;
    for (let i = routes.length - 1; i >= 0; i--) {
      const x = routes[i];
      const ref = (x.group && x.group.ref) || "";
      if (x.model === PARENT_REF || ref === PARENT_REF || String(x.model || "").replace(/^group\//, "") === PARENT) { r = x; break; }
    }
    if (!r) {
      root.innerHTML = '<p class="ag-empty">等待对 <code>' + esc(PARENT_REF) + "</code> 的请求…</p>";
      if (meta) meta.textContent = "";
      return;
    }
    const members = (r.group && Array.isArray(r.group.members)) ? r.group.members : [];
    const order = Array.isArray(r.order) ? r.order : [];
    const tries = Array.isArray(r.tries) ? r.tries : [];
    const tried = new Map();
    for (const x of tries) tried.set(String(x.model), x);
    const served = String(r.served || (tries.length ? tries[tries.length - 1].model : ""));

    const subs = [];
    const push = (ref) => { let s = subs.find((x) => x.ref === ref); if (!s) { s = { ref, models: [] }; subs.push(s); } return s; };
    for (const m of members) if (String(m).startsWith("group/")) push(String(m));
    for (const o of order) {
      const via = Array.isArray(o.via) ? o.via : [];
      let ref = via.length ? "group/" + via[via.length - 1]
        : (members.length === 1 && String(members[0]).startsWith("group/") ? String(members[0]) : PARENT_REF);
      push(ref).models.push(String(o.model || ""));
    }
    if (!subs.length) push(PARENT_REF);
    for (const s of subs) s.models = [...new Set(s.models.filter(Boolean))];
    const nameOf = (ref) => {
      if (ref === PARENT_REF && r.group && r.group.name) return r.group.name;
      const g = groupByRef(ref);
      return g ? (g.name || g.id) : ref.replace(/^group\//, "");
    };

    let html = '<div class="ag-root">动态路由组<span class="ag-r">' + esc(PARENT_REF) + "</span></div><div class=\"ag-down\"></div><div class=\"ag-cols\">";
    for (const s of subs) {
      const active = s.models.some((m) => tried.has(m));
      html += '<div class="ag-sub"><div class="ag-sg' + (active ? " active" : "") + '">' + esc(nameOf(s.ref)) + '<span class="ag-r">' + esc(s.ref) + "</span></div><div class=\"ag-down\"></div><div class=\"ag-models\">";
      s.models.forEach((m, i) => {
        const t = tried.get(m);
        let cls = "ag-model";
        if (t) {
          const st = Number(t.status || 0);
          if (served === m) cls += " ok";
          else if (st >= 400 || st === 0) cls += " bad";
          else cls += " active";
          if (t.done === false) cls += " pulse";
        }
        if (i > 0) html += '<div class="ag-down"></div>';
        html += '<div class="' + cls + '">' + esc(m) + "</div>";
      });
      html += "</div></div>";
    }
    html += "</div>";
    root.innerHTML = html;
    if (meta) {
      const bits = ["请求 " + r.model];
      if (served) bits.push("最终 " + served);
      bits.push(tries.length + " 次尝试");
      if (r.agent) bits.push("agent " + r.agent);
      if (r.time) bits.push(String(r.time).replace("T", " ").slice(0, 19));
      meta.textContent = bits.join(" · ");
    }
  }

  async function tick() {
    const page = $("#view-autogroup");
    if (page && page.hidden) return;
    try { renderDag(await api("gateway/trace")); } catch {}
  }

  function renderAll() {
    renderGroups();
    renderOrder();
    renderSummary();
  }

  const HTML = `
<style>
#view-autogroup{padding:18px 22px 28px}
#view-autogroup .ag-top{display:flex;gap:16px;justify-content:space-between;align-items:flex-start}
#view-autogroup h1{font-size:19px;margin:0 0 4px}
#view-autogroup .ag-subtitle{color:var(--magpie-muted,#8b8b8b);margin:0;max-width:720px}
#view-autogroup code{font-family:var(--magpie-code,ui-monospace,Menlo,monospace);font-size:12px}
#view-autogroup .ag-btn{font:inherit;color:inherit;background:var(--magpie-card,rgba(128,128,128,.1));border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:8px;padding:6px 12px;cursor:pointer}
#view-autogroup .ag-btn.primary{background:var(--magpie-accent,#3b82f6);border-color:transparent;color:#fff;font-weight:600}
#view-autogroup .ag-status{margin:12px 0 6px;color:var(--magpie-muted,#8b8b8b)}
#view-autogroup .ag-status.bad{color:#dc2626}
#view-autogroup .ag-pill{margin-left:auto;font-size:12px;color:var(--magpie-muted,#8b8b8b);border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:999px;padding:2px 10px}
#view-autogroup .ag-statusbar{display:flex;align-items:center;gap:10px}
#view-autogroup .ag-grid{display:grid;grid-template-columns:1fr 1fr;gap:14px;margin-top:10px}
@media(max-width:860px){#view-autogroup .ag-grid{grid-template-columns:1fr}}
#view-autogroup .ag-card{background:var(--magpie-card,rgba(128,128,128,.1));border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:12px;padding:14px 16px}
#view-autogroup .ag-head{display:flex;align-items:baseline;gap:10px;margin-bottom:10px}
#view-autogroup .ag-head h2{font-size:14px;margin:0;font-weight:600}
#view-autogroup .ag-hint{color:var(--magpie-muted,#8b8b8b);font-size:12px}
#view-autogroup .ag-groups{display:flex;flex-direction:column;gap:6px;max-height:46vh;overflow:auto}
#view-autogroup .ag-grow{display:flex;flex-wrap:wrap;align-items:flex-start;gap:10px;padding:8px 10px;border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:9px}
#view-autogroup .ag-grow.checked{border-color:var(--magpie-accent,#3b82f6);background:var(--magpie-accent-soft,rgba(59,130,246,.14))}
#view-autogroup .ag-grow label{display:flex;align-items:center;gap:8px;cursor:pointer;flex:1;min-width:0}
#view-autogroup .ag-gname{font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
#view-autogroup .ag-gref{color:var(--magpie-muted,#8b8b8b);font-family:var(--magpie-code,monospace);font-size:11px}
#view-autogroup .ag-gmeta{margin-left:auto;display:flex;gap:6px;align-items:center}
#view-autogroup .ag-badge{font-size:11px;color:var(--magpie-muted,#8b8b8b);border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:999px;padding:1px 7px}
#view-autogroup .ag-gmembers{flex-basis:100%;margin-left:23px;color:var(--magpie-muted,#8b8b8b);font-size:11.5px;line-height:1.5;font-family:var(--magpie-code,monospace)}
#view-autogroup .ag-empty{color:var(--magpie-muted,#8b8b8b);margin:8px 0}
#view-autogroup .ag-order{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:6px;max-height:46vh;overflow:auto}
#view-autogroup .ag-order li{display:flex;align-items:center;gap:10px;padding:8px 10px;border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:9px}
#view-autogroup .ag-idx{width:22px;height:22px;border-radius:50%;background:var(--magpie-accent,#3b82f6);color:#fff;display:grid;place-items:center;font-size:12px;font-weight:700;flex:0 0 auto}
#view-autogroup .ag-oname{flex:1;min-width:0}
#view-autogroup .ag-om{display:flex;gap:4px}
#view-autogroup .ag-om button{padding:2px 7px;font-size:12px;background:var(--magpie-card,rgba(128,128,128,.1));border:1px solid var(--magpie-line,rgba(128,128,128,.3));border-radius:6px;color:inherit;cursor:pointer}
#view-autogroup .ag-summary{display:flex;gap:18px;margin-top:12px;padding-top:10px;border-top:1px solid var(--magpie-line,rgba(128,128,128,.3))}
#view-autogroup .ag-summary .k{color:var(--magpie-muted,#8b8b8b);font-size:12px;margin-right:6px}
#view-autogroup .ag-summary .v{font-weight:700;font-size:15px}
#view-autogroup .ag-dag{margin-top:14px}
#view-autogroup .ag-dagcanvas{min-height:150px;display:flex;flex-direction:column;align-items:center;padding:8px 0}
#view-autogroup .ag-root{font-weight:700;padding:8px 16px;border-radius:10px;border:1px solid var(--magpie-accent,#3b82f6);background:var(--magpie-accent-soft,rgba(59,130,246,.14));text-align:center}
#view-autogroup .ag-r{display:block;font-weight:400;color:var(--magpie-muted,#8b8b8b);font-size:11px;font-family:var(--magpie-code,monospace)}
#view-autogroup .ag-down{width:2px;height:16px;background:var(--magpie-line,rgba(128,128,128,.3))}
#view-autogroup .ag-cols{display:flex;flex-wrap:wrap;gap:18px;justify-content:center;align-items:flex-start}
#view-autogroup .ag-sub{display:flex;flex-direction:column;align-items:center;min-width:130px}
#view-autogroup .ag-sg{padding:6px 12px;border-radius:9px;border:1px solid var(--magpie-line,rgba(128,128,128,.3));background:var(--magpie-card,rgba(128,128,128,.1));font-weight:600;text-align:center;transition:all .3s ease}
#view-autogroup .ag-sg.active{border-color:var(--magpie-accent,#3b82f6);background:var(--magpie-accent-soft,rgba(59,130,246,.14))}
#view-autogroup .ag-models{display:flex;flex-direction:column;align-items:center}
#view-autogroup .ag-model{padding:4px 10px;border-radius:8px;border:1px dashed var(--magpie-line,rgba(128,128,128,.3));font-family:var(--magpie-code,monospace);font-size:11.5px;transition:all .3s ease}
#view-autogroup .ag-model.active{border-style:solid;border-color:var(--magpie-accent,#3b82f6);background:var(--magpie-accent-soft,rgba(59,130,246,.14))}
#view-autogroup .ag-model.ok{border-color:#16a34a;color:#16a34a;background:rgba(22,163,74,.12)}
#view-autogroup .ag-model.bad{border-color:#dc2626;color:#dc2626;background:rgba(220,38,38,.1)}
#view-autogroup .ag-model.pulse{animation:agpulse 1.1s ease-in-out infinite}
@keyframes agpulse{0%,100%{box-shadow:0 0 0 0 rgba(59,130,246,.25)}50%{box-shadow:0 0 0 5px transparent}}
#view-autogroup .ag-dagmeta{margin-top:10px;color:var(--magpie-muted,#8b8b8b);font-size:12px;text-align:center}
</style>
<div class="ag-top">
  <div>
    <h1>动态路由组</h1>
    <p class="ag-subtitle">勾选多个已有路由组，串成一个父组 <code>group/magpie-auto-group-loop</code>：一个组的成员全部失败时自动切到下一个组。父组可直接在 Agent 里选择。</p>
  </div>
  <div><button class="ag-btn primary" type="button" id="ag-save">保存并生成父组</button></div>
</div>
<div class="ag-statusbar"><span class="ag-status" id="ag-status" role="status"></span><span class="ag-pill" id="ag-parent"></span></div>
<div class="ag-grid">
  <section class="ag-card">
    <div class="ag-head"><h2>可用的路由组</h2><span class="ag-hint">勾选参与自动切换的组</span></div>
    <div class="ag-groups" id="ag-groups"></div>
    <p class="ag-empty" id="ag-empty" hidden>没有可用的路由组。先在 Routing 页面创建路由组。</p>
  </section>
  <section class="ag-card">
    <div class="ag-head"><h2>切换顺序</h2><span class="ag-hint">组内成员全部失败 → 下一个组</span></div>
    <ol class="ag-order" id="ag-order"></ol>
    <p class="ag-empty" id="ag-orderempty" hidden>还没有勾选任何路由组。</p>
    <div class="ag-summary">
      <div><span class="k">已选组</span><span class="v" id="ag-sumgroups">0</span></div>
      <div><span class="k">覆盖模型</span><span class="v" id="ag-summodels">0</span></div>
      <div><span class="k">每组尝试</span><span class="v">= 组内成员数</span></div>
    </div>
  </section>
</div>
<section class="ag-card ag-dag">
  <div class="ag-head"><h2>实时路由 DAG</h2><span class="ag-hint">父组 → 子组 → 模型</span></div>
  <div class="ag-dagcanvas" id="ag-dag"><p class="ag-empty">等待对 <code>group/magpie-auto-group-loop</code> 的请求…</p></div>
  <div class="ag-dagmeta" id="ag-dagmeta"></div>
</section>
`;

  magpie.plugin("autogroup", (ctx) => {
    ctx.slots.add("page", {
      key: "autogroup",
      title: "动态路由组",
      html: HTML,
      async mount(root) {
        root.querySelector("#ag-save").addEventListener("click", save);
        try {
          await loadGroups();
          renderAll();
          status("已选 " + state.selected.length + " 个组，点“保存并生成父组”。");
        } catch (e) {
          status("读取路由组失败：" + (e && e.message ? e.message : e), true);
        }
        tick();
        setInterval(tick, 1500);
      },
    });
  });
})();